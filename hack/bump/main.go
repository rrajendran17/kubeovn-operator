// Command bump updates kubeovn-operator to a new upstream kube-ovn release.
//
//	go run ./hack/bump --to v1.17.1            # bump from the version in cmd/main.go
//	go run ./hack/bump --from v1.17.0 --to v1.17.1 --dry-run
//	go run ./hack/bump validate                # only check template value references
//
// See hack/bump/README.md.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

type config struct {
	Sources []source `json:"sources"`
}

// source is an upstream chart (or part of it) the operator templates follow.
type source struct {
	Name      string   `json:"name"`
	Chart     string   `json:"chart"`     // path in the kube-ovn repository
	Templates []string `json:"templates"` // template dirs relative to the chart
	// Values controls how values.yaml changes are handled:
	// "defaults"   - update operator +kubebuilder defaults (primary chart)
	// "referenced" - only report changes of values used by the included templates
	Values         string            `json:"values"`
	ValueOverrides map[string]string `json:"valueOverrides"`
	TrackUpstream  []string          `json:"trackUpstream"`
	IgnoreValues   []string          `json:"ignoreValues"`
	IgnoreFiles    []string          `json:"ignoreFiles"`
}

func loadConfig(path string) (config, error) {
	var cfg config
	b, err := os.ReadFile(path) //nolint:gosec // developer tool: local config file
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	if len(cfg.Sources) == 0 {
		return cfg, fmt.Errorf("%s: no sources configured", path)
	}
	for i, s := range cfg.Sources {
		if s.Name == "" || s.Chart == "" || len(s.Templates) == 0 {
			return cfg, fmt.Errorf("%s: source %d needs name, chart and templates", path, i)
		}
		switch s.Values {
		case "", "defaults", "referenced":
		default:
			return cfg, fmt.Errorf("%s: source %s: unknown values mode %q", path, s.Name, s.Values)
		}
	}
	return cfg, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		os.Exit(runValidate(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "charts" {
		os.Exit(runCharts(os.Args[2:]))
	}
	os.Exit(runBump(os.Args[1:]))
}

func runValidate(args []string) int {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	repo := fs.String("repo", ".", "path to the kubeovn-operator repository")
	_ = fs.Parse(args)
	incl, err := includeKeys(*repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	probs, err := validate(*repo, loadOperatorPaths(), incl)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	for _, p := range probs {
		fmt.Printf("%s: %s: %s: %s\n", p.File, p.Var, p.Ref, p.Hint)
	}
	if len(probs) > 0 {
		fmt.Printf("%d unresolved template reference(s)\n", len(probs))
		return 1
	}
	fmt.Println("all template references resolve")
	return 0
}

// bump state collected for the report
type templateChange struct {
	Var       *TemplateVar
	DocFile   string
	Upstream  string // translated upstream diff
	Operator  string // resulting operator diff
	Conflicts int
	Unknown   []string
	// enclosing upstream template blocks added/removed around the object
	GuardsAdded, GuardsRemoved []string
	Note                       string // how the merge was done, when not plain git merge-file

	New  *TemplateVar // merged template written to the repository
	Orig string       // operator template before the bump
}

type valueChange struct {
	Source   string
	Up, Op   string
	From, To interface{}
	Current  string
	Action   string
}

type report struct {
	From, To        string
	Changed         []templateChange
	UnmappedChanged []Doc // changed upstream docs without operator template
	IgnoredChanged  []Doc
	Added, Removed  []Doc
	Values          []valueChange
	OtherFiles      map[string]string            // chart file -> diff
	Learned         map[string]map[string]string // source -> upstream -> operator
	Sources         []string
	Warnings        []string
	Problems        []Problem // introduced by the bump
	PreExisting     []Problem // already present before the bump
	Steps           []step
	DryRun          bool

	Scaffold       bool           // add API fields for new upstream values
	Scaffolded     []*newField    // fields added to existing structs
	NewTypes       []*newType     // struct types added
	NotScaffolded  []skippedValue // values that need a manual API change
	Similar        []similarValue // values mapped to an existing field by a similar name
	KeepRemoved    bool
	NewObjects     []*newObject
	removalCands   []removal
	Removals       []removal
	scaffoldMapped map[string]string // upstream -> operator path of scaffolded values
	ChartChanges   []chartChange
	SampleResults  []fileResult
	ChartResults   []fileResult
	ChartsDir      string
	op             *operatorPaths // operator API including scaffolded fields
}

type step struct {
	Name, Result string
	OK           bool
}

func runBump(args []string) int {
	fs := flag.NewFlagSet("bump", flag.ExitOnError)
	repo := fs.String("repo", ".", "path to the kubeovn-operator repository")
	from := fs.String("from", "", "current upstream kube-ovn tag (default: DefaultVersion in cmd/main.go)")
	to := fs.String("to", "", "target upstream kube-ovn tag, e.g. v1.17.1 (required)")
	cache := fs.String("cache", filepath.Join(os.TempDir(), "kubeovn-bump-cache"), "directory for upstream chart checkouts")
	cfgPath := fs.String("config", "hack/bump/config.yaml", "tool configuration (relative to --repo)")
	reportPath := fs.String("report", "", "report file (default hack/bump/reports/<from>-<to>.md)")
	dryRun := fs.Bool("dry-run", false, "only write the report, do not modify the repository")
	noRegen := fs.Bool("skip-regen", false, "skip make generate manifests / build / tests")
	chartsDir := fs.String("charts", "", "path to a harvester/charts checkout to update (CRD, values.yaml, configmap.yaml, configuration.yaml)")
	noScaffold := fs.Bool("no-scaffold", false, "do not add API fields for new upstream values, only report them")
	keepRemoved := fs.Bool("keep-removed", false, "do not remove API fields whose upstream value was removed, only report them")
	only := fs.String("sources", "", "comma separated source names from the config to process (default: all). "+
		"With a subset, cmd/main.go is not changed, e.g. to port webhook changes of an older range")
	_ = fs.Parse(args)

	die := func(err error) int { fmt.Fprintln(os.Stderr, "error:", err); return 2 }
	if *to == "" {
		fs.Usage()
		return 2
	}
	if *from == "" {
		v, err := currentVersion(*repo)
		if err != nil {
			return die(err)
		}
		*from = v
	}
	if *from == *to {
		return die(fmt.Errorf("--from and --to are both %s", *to))
	}

	cfg, err := loadConfig(filepath.Join(*repo, *cfgPath))
	if err != nil {
		return die(err)
	}
	partial := false
	if *only != "" {
		want := map[string]bool{}
		for _, n := range strings.Split(*only, ",") {
			want[strings.TrimSpace(n)] = true
		}
		var sel []source
		for _, s := range cfg.Sources {
			if want[s.Name] {
				sel = append(sel, s)
				delete(want, s.Name)
			}
		}
		if len(want) > 0 {
			return die(fmt.Errorf("unknown sources: %v", sortedKeys(want)))
		}
		partial = len(sel) < len(cfg.Sources)
		cfg.Sources = sel
	}
	var charts []string
	for _, s := range cfg.Sources {
		charts = append(charts, s.Chart)
	}

	fmt.Printf("bump kube-ovn %s -> %s\n", *from, *to)
	fromRepo, err := fetchRepo(*cache, *from, charts)
	if err != nil {
		return die(err)
	}
	toRepo, err := fetchRepo(*cache, *to, charts)
	if err != nil {
		return die(err)
	}

	rep := &report{From: *from, To: *to, OtherFiles: map[string]string{}, DryRun: *dryRun,
		Learned: map[string]map[string]string{}, Scaffold: !*noScaffold, scaffoldMapped: map[string]string{},
		ChartsDir: *chartsDir, KeepRemoved: *keepRemoved}
	incl, err := includeKeys(*repo)
	if err != nil {
		return die(err)
	}
	baseline, err := validate(*repo, loadOperatorPaths(), incl)
	if err != nil {
		return die(err)
	}
	if err := planAndApply(*repo, cfg, fromRepo, toRepo, rep); err != nil {
		return die(err)
	}
	for _, w := range rep.Warnings {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	if err := handleRemovals(*repo, rep); err != nil {
		return die(err)
	}

	if !*dryRun {
		if partial {
			rep.Steps = append(rep.Steps, step{"set version in cmd/main.go", "skipped (--sources subset)", true})
		} else if err := setVersion(*repo, *to); err != nil {
			return die(err)
		} else {
			rep.Steps = append(rep.Steps, step{"set version in cmd/main.go", *to, true})
		}
		if !*noRegen {
			regen(*repo, rep)
		}
	}
	if rep.SampleResults, err = applyChanges(*repo, []chartFile{sampleFile}, rep.ChartChanges, *dryRun); err != nil {
		return die(err)
	}
	cs := changeSet{From: *from, To: *to, Changes: rep.ChartChanges}
	if *chartsDir != "" {
		if rep.ChartResults, err = syncCharts(*repo, *chartsDir, cs, *dryRun); err != nil {
			return die(err)
		}
	}

	if incl, err = includeKeys(*repo); err != nil {
		return die(err)
	}
	after, err := validate(*repo, rep.op, incl)
	if err != nil {
		return die(err)
	}
	before := map[string]bool{}
	for _, p := range baseline {
		before[p.Var+p.Ref] = true
	}
	for _, p := range after {
		if before[p.Var+p.Ref] {
			rep.PreExisting = append(rep.PreExisting, p)
		} else {
			rep.Problems = append(rep.Problems, p)
		}
	}

	out := *reportPath
	if out == "" {
		name := *from + "-" + *to
		if partial {
			name += "-" + strings.ReplaceAll(*only, ",", "+")
		}
		out = filepath.Join(*repo, "hack/bump/reports", name+".md")
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return die(err)
	}
	if err := os.WriteFile(out, []byte(rep.markdown()), 0o644); err != nil {
		return die(err)
	}
	if err := writeChangeSet(strings.TrimSuffix(out, ".md")+".json", cs); err != nil {
		return die(err)
	}
	fmt.Println(rep.summary())
	fmt.Println("report:", out)
	if rep.needsAttention() {
		return 1
	}
	return 0
}

func planAndApply(repo string, cfg config, fromRepo, toRepo string, rep *report) error {
	vars, err := loadTemplateVars(repo)
	if err != nil {
		return err
	}
	byKey := map[string]*TemplateVar{}
	for _, v := range vars {
		if v.Kind != "" {
			byKey[v.Key()] = v
		}
	}
	op := loadOperatorPaths()
	rep.op = op
	claimed := map[string]string{} // object key -> source that owns it
	var updated []*TemplateVar
	for _, src := range cfg.Sources {
		fromChart := filepath.Join(fromRepo, src.Chart)
		toChart := filepath.Join(toRepo, src.Chart)
		if !dirExists(fromChart) || !dirExists(toChart) {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("source %s: %s does not exist in both %s and %s, skipped",
				src.Name, src.Chart, rep.From, rep.To))
			continue
		}
		rep.Sources = append(rep.Sources, src.Name+" ("+src.Chart+": "+strings.Join(src.Templates, ", ")+")")
		u, err := planSource(repo, src, op, vars, byKey, claimed, fromChart, toChart, rep)
		if err != nil {
			return fmt.Errorf("source %s: %w", src.Name, err)
		}
		updated = append(updated, u...)
	}
	if !rep.DryRun && len(updated) > 0 {
		if err := writeTemplateVars(repo, updated); err != nil {
			return err
		}
	}
	if !rep.DryRun {
		if err := applyNewObjects(repo, rep.NewObjects); err != nil {
			return err
		}
	}
	return nil
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func planSource(repo string, src source, op *operatorPaths, vars []*TemplateVar, byKey map[string]*TemplateVar, claimed map[string]string,
	fromChart, toChart string, rep *report) ([]*TemplateVar, error) {
	fromDocs, dups, err := loadDocs(src.Name, fromChart, src.Templates)
	if err != nil {
		return nil, err
	}
	if len(dups) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("source %s: duplicate upstream docs ignored: %v", src.Name, dups))
	}
	toDocs, _, err := loadDocs(src.Name, toChart, src.Templates)
	if err != nil {
		return nil, err
	}
	// an object is owned by the first source that ships it
	for _, docs := range []map[string]Doc{fromDocs, toDocs} {
		for k := range docs {
			if owner, ok := claimed[k]; ok && owner != src.Name {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is in both %s and %s, using %s", k, owner, src.Name, owner))
				delete(fromDocs, k)
				delete(toDocs, k)
			}
		}
	}
	for k := range fromDocs {
		claimed[k] = src.Name
	}
	for k := range toDocs {
		claimed[k] = src.Name
	}

	tr := newTranslator(src.ValueOverrides, op)
	vt := votes{}
	for k, d := range fromDocs {
		if v, ok := byKey[k]; ok {
			tr.learn(vt, d.Text, v.Text)
		}
	}
	tr.finishLearning(vt)
	rep.Learned[src.Name] = tr.learned

	ignored := map[string]bool{}
	for _, f := range src.IgnoreFiles {
		ignored[f] = true
	}
	isIgnored := func(d Doc) bool { return ignored[d.File] || ignored[filepath.Base(d.File)] }

	var updated []*TemplateVar
	var added []Doc
	firstChange := len(rep.Changed)
	for _, k := range sortedKeys(toDocs) {
		td := toDocs[k]
		fd, existed := fromDocs[k]
		if !existed {
			if !isIgnored(td) {
				rep.Added = append(rep.Added, td)
				added = append(added, td)
			}
			continue
		}
		fromGuards, _ := tr.Text(strings.Join(fd.Guards, "\n"))
		toGuards, _ := tr.Text(strings.Join(td.Guards, "\n"))
		added, removed := diffSets(splitLines(fromGuards), splitLines(toGuards))
		if fd.Text == td.Text && len(added) == 0 && len(removed) == 0 {
			continue
		}
		v, mapped := byKey[k]
		if !mapped {
			if isIgnored(td) {
				rep.IgnoredChanged = append(rep.IgnoredChanged, td)
			} else {
				rep.UnmappedChanged = append(rep.UnmappedChanged, td)
			}
			continue
		}
		// the templates are Go raw strings: drop upstream's emphasis backticks
		fromText, toText := fd.Text, td.Text
		if t, ok := stripBackticks(fromText); ok {
			fromText = t
		}
		if t, ok := stripBackticks(toText); ok {
			toText = t
		}
		base, _ := tr.Text(fromText)
		theirs, unk := tr.Text(toText)
		merged, conflicts, note := v.Text, 0, ""
		if fd.Text != td.Text {
			if merged, conflicts, note, err = merge3(v.Text, base, theirs); err != nil {
				return nil, err
			}
		}
		var guardsAdded []string
		for _, g := range added {
			if !hasGuard(merged, g) {
				merged = wrapGuard(merged, g)
				guardsAdded = append(guardsAdded, g)
			}
		}
		var guardsRemoved []string
		for _, g := range removed {
			if hasGuard(merged, g) {
				guardsRemoved = append(guardsRemoved, g)
			}
		}
		present := map[string]bool{}
		for _, r := range refsIn(merged) {
			present[r] = true
		}
		var unknown []string
		for _, u := range uniq(unk) {
			if present[u] {
				unknown = append(unknown, u)
			}
		}
		nv := *v
		nv.Text = merged
		updated = append(updated, &nv)
		rep.Changed = append(rep.Changed, templateChange{
			Var: v, DocFile: src.Name + "/" + td.File, Upstream: unifiedDiff(base, theirs),
			Operator: unifiedDiff(v.Text, merged), Conflicts: conflicts, Unknown: unknown,
			GuardsAdded: guardsAdded, GuardsRemoved: guardsRemoved, Note: note, New: &nv, Orig: v.Text,
		})
	}
	objs, err := planNewObjects(repo, tr, added, vars)
	if err != nil {
		return nil, err
	}
	rep.NewObjects = append(rep.NewObjects, objs...)
	if src.Values != "referenced" && rep.Scaffold {
		if err := scaffoldSource(repo, tr, op, toChart, rep.Changed[firstChange:], objs, rep); err != nil {
			return nil, err
		}
	}
	for _, k := range sortedKeys(fromDocs) {
		if _, ok := toDocs[k]; !ok && !isIgnored(fromDocs[k]) {
			rep.Removed = append(rep.Removed, fromDocs[k])
		}
	}

	// helper templates (_helpers.tpl): changes of the defines used by the
	// templates above must be ported by hand to generateIncludeValues
	files, err := changedFiles(fromChart, toChart)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		a, _ := os.ReadFile(filepath.Join(fromChart, f)) //nolint:gosec // upstream checkout
		b, _ := os.ReadFile(filepath.Join(toChart, f))   //nolint:gosec // upstream checkout
		if d := helperDiff(string(a), string(b), fromDocs, toDocs); d != "" {
			rep.OtherFiles[src.Name+"/"+f] = d
		}
	}

	switch src.Values {
	case "referenced":
		return updated, reportReferencedValues(src, fromDocs, toDocs, fromChart, toChart, rep)
	default:
		return updated, applyValues(repo, src, tr, op, fromChart, toChart, rep)
	}
}

// reportReferencedValues lists values.yaml changes of a secondary chart that
// are used by its included templates. Operator defaults are not touched.
func reportReferencedValues(src source, fromDocs, toDocs map[string]Doc, fromChart, toChart string, rep *report) error {
	refs := map[string]bool{}
	for _, docs := range []map[string]Doc{fromDocs, toDocs} {
		for _, d := range docs {
			for _, m := range valuesRefRe.FindAllStringSubmatch(d.Text, -1) {
				refs[m[1]] = true
			}
		}
	}
	used := func(k string) bool {
		for r := range refs {
			if k == r || strings.HasPrefix(k, r+".") || strings.HasPrefix(r, k+".") {
				return true
			}
		}
		return false
	}
	fromVals, err := loadValues(fromChart)
	if err != nil {
		return err
	}
	toVals, err := loadValues(toChart)
	if err != nil {
		return err
	}
	ignore := map[string]bool{}
	for _, k := range src.IgnoreValues {
		ignore[k] = true
	}
	for _, k := range sortedKeys(unionKeys(fromVals, toVals)) {
		fv, inFrom := fromVals[k]
		tv, inTo := toVals[k]
		if ignore[k] || !used(k) || (inFrom && inTo && formatValue(fv) == formatValue(tv)) {
			continue
		}
		rep.Values = append(rep.Values, valueChange{Source: src.Name, Up: k, From: fv, To: tv,
			Action: "review: used by the " + src.Name + " templates the operator follows (operator defaults not changed)"})
	}
	return nil
}

func unionKeys(a, b map[string]interface{}) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// scaffoldSource adds API fields for the upstream values the merged templates
// of a source still reference by their upstream name, and rewrites those
// references to the new operator names.
func scaffoldSource(repo string, tr *Translator, op *operatorPaths, toChart string, changes []templateChange,
	objs []*newObject, rep *report) error {
	var refs []string
	for _, c := range changes {
		refs = append(refs, c.Unknown...)
	}
	for _, o := range objs {
		if !o.ok {
			continue
		}
		for _, r := range refsIn(o.Text) {
			if !op.Has(r) {
				refs = append(refs, r)
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	values, err := loadRawValues(toChart)
	if err != nil {
		return err
	}
	plan := planScaffold(tr, op, values, refs)
	if tr.overrides == nil {
		tr.overrides = map[string]string{}
	}
	for up, opPath := range plan.mapped {
		tr.overrides[up] = opPath
		rep.scaffoldMapped[up] = opPath
	}
	for i := range changes {
		c := &changes[i]
		c.New.Text = rewriteRefs(c.New.Text, plan.mapped)
		c.Upstream = rewriteRefs(c.Upstream, plan.mapped)
		c.Operator = unifiedDiff(c.Orig, c.New.Text)
		var still []string
		for _, u := range c.Unknown {
			if _, ok := plan.mapped[u]; !ok {
				still = append(still, u)
			}
		}
		c.Unknown = still
	}
	for _, o := range objs {
		o.Text = rewriteRefs(o.Text, plan.mapped)
	}
	rep.Scaffolded = append(rep.Scaffolded, plan.Fields...)
	rep.NewTypes = append(rep.NewTypes, plan.Types...)
	rep.NotScaffolded = append(rep.NotScaffolded, plan.Skipped...)
	rep.Similar = append(rep.Similar, plan.Similar...)
	for _, f := range plan.Fields {
		rep.ChartChanges = append(rep.ChartChanges, chartChange{Kind: "add", Path: f.OpPath, Value: f.Value})
	}
	if rep.DryRun {
		return nil
	}
	return applyScaffoldGo(repo, plan)
}

func applyValues(repo string, src source, tr *Translator, op *operatorPaths, fromChart, toChart string, rep *report) error {
	fromVals, err := loadValues(fromChart)
	if err != nil {
		return err
	}
	toVals, err := loadValues(toChart)
	if err != nil {
		return err
	}
	ignore := map[string]bool{}
	for _, k := range src.IgnoreValues {
		ignore[k] = true
	}
	track := map[string]bool{}
	for _, k := range src.TrackUpstream {
		track[k] = true
	}
	for _, k := range sortedKeys(unionKeys(fromVals, toVals)) {
		if ignore[k] {
			continue
		}
		fv, inFrom := fromVals[k]
		tv, inTo := toVals[k]
		if inFrom && inTo && formatValue(fv) == formatValue(tv) {
			continue
		}
		vc := valueChange{Source: src.Name, Up: k, From: fv, To: tv}
		opPath, how, ok := tr.Path(k)
		if ok {
			vc.Op = opPath
		}
		switch {
		case rep.scaffoldMapped[k] != "":
			vc.Action = "added as API field (scaffolded, see above)"
		case !inFrom && rep.Scaffold && !ok:
			vc.Action = "info: new upstream value not used by the operator templates, not added"
		case !inFrom:
			vc.Action = "NEW upstream value: add an API field (api/v1), CRD default and charts values if Harvester needs it"
			if ok {
				vc.Action = "new upstream value, operator already has ." + opPath + ": check its default"
			}
		case !inTo && ok && !rep.KeepRemoved:
			vc.Action = "removed upstream: see \"Removed upstream values\" below"
			rm := removal{UpPath: k, OpPath: opPath, Field: op.paths[opPath]}
			if how == "convention" {
				rm.Action = "kept: matched to the operator field by name convention only, verify and remove manually"
			}
			rep.removalCands = append(rep.removalCands, rm)
		case !inTo:
			vc.Action = "REMOVED upstream: consider removing the operator field and charts values"
		case !ok:
			vc.Action = "changed upstream, no operator field found: review"
		default:
			fi := op.paths[opPath]
			d, err := findKBDefault(repo, fi)
			if err != nil {
				return err
			}
			if d == nil {
				vc.Action = "changed upstream, operator field has no +kubebuilder:default: review"
				break
			}
			vc.Current = d.Raw
			switch {
			case d.Value() == formatValue(tv):
				vc.Action = "already up to date"
			case d.Value() == formatValue(fv) || track[k]:
				rep.ChartChanges = append(rep.ChartChanges, chartChange{Kind: "default", Path: opPath,
					Old: d.Value(), New: tv, Force: track[k]})
				if rep.DryRun {
					vc.Action = "would update default"
					break
				}
				raw, err := setKBDefault(repo, d, tv)
				if err != nil {
					return err
				}
				vc.Action = fmt.Sprintf("updated default %s -> %s in %s", d.Raw, raw, d.File)
			default:
				vc.Action = "KEPT Harvester default (differs from upstream old default): review"
			}
		}
		rep.Values = append(rep.Values, vc)
	}
	return nil
}

func regen(repo string, rep *report) {
	run := func(name string, args ...string) bool {
		cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // developer tool: local repo paths and validated release tags only
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		res := "ok"
		if err != nil {
			res = fmt.Sprintf("FAILED: %v\n%s", err, tail(string(out), 30))
		}
		rep.Steps = append(rep.Steps, step{name, res, err == nil})
		fmt.Printf("  %-40s %s\n", name, firstLine(res))
		return err == nil
	}
	if !run("make generate manifests", "make", "generate", "manifests") {
		return
	}
	src := filepath.Join(repo, "config/crd/bases/kubeovn.io_configurations.yaml")
	dst := filepath.Join(repo, "deploy/kubeovn-operator/crds/crd.yaml")
	b, err := os.ReadFile(src)
	if err == nil {
		err = os.WriteFile(dst, b, 0o644) //nolint:gosec // developer tool: local repo paths and validated release tags only
	}
	rep.Steps = append(rep.Steps, step{"copy CRD to deploy/kubeovn-operator/crds/crd.yaml", errString(err), err == nil})
	run("go build ./...", "go", "build", "./...")
	run("go vet ./...", "go", "vet", "./...")
	run("go test ./internal/render/... ./hack/...", "go", "test", "./internal/render/...", "./hack/...")
}

func errString(err error) string {
	if err != nil {
		return "FAILED: " + err.Error()
	}
	return "ok"
}

func tail(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

func firstLine(s string) string { return strings.SplitN(s, "\n", 2)[0] }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func uniq(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

func diffSets(a, b []string) (added, removed []string) {
	inA, inB := map[string]bool{}, map[string]bool{}
	for _, x := range a {
		inA[x] = true
	}
	for _, x := range b {
		inB[x] = true
		if !inA[x] {
			added = append(added, x)
		}
	}
	for _, x := range a {
		if !inB[x] {
			removed = append(removed, x)
		}
	}
	return added, removed
}

// hasGuard reports whether the template already starts with the given block.
func hasGuard(text, guard string) bool {
	for _, l := range splitLines(text) {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if strings.TrimSpace(l) == guard {
			return true
		}
		if !directRe.MatchString(l) {
			return false
		}
	}
	return false
}

// wrapGuard encloses an operator template in an upstream guard block, in the
// same layout used elsewhere in internal/templates.
func wrapGuard(text, guard string) string {
	body := strings.TrimLeft(text, "\n")
	trail := strings.HasSuffix(body, "\n")
	body = strings.TrimSuffix(body, "\n")
	out := "\n" + guard + "\n" + body + "\n{{- end }}"
	if trail {
		out += "\n"
	}
	return out
}

// handleRemovals drops operator fields whose upstream value was removed when
// nothing uses them anymore, and records the matching charts/samples changes.
func handleRemovals(repo string, rep *report) error {
	if len(rep.removalCands) == 0 {
		return nil
	}
	rs, err := planRemovals(repo, rep.removalCands)
	if err != nil {
		return err
	}
	var drop []removal
	for i := range rs {
		if rs[i].Action != "" {
			continue
		}
		if rep.DryRun {
			rs[i].Action = "would remove"
		} else {
			rs[i].Action = fmt.Sprintf("removed %s.%s from api/v1", rs[i].Field.StructName, rs[i].Field.FieldName)
		}
		drop = append(drop, rs[i])
		rep.ChartChanges = append(rep.ChartChanges, chartChange{Kind: "remove", Path: rs[i].OpPath})
	}
	rep.Removals = rs
	if rep.DryRun || len(drop) == 0 {
		return nil
	}
	return removeGoFields(repo, drop)
}
