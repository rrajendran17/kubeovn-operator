package main

import (
	"fmt"
	"strings"
)

func (r *report) conflicts() int {
	n := 0
	for _, c := range r.Changed {
		n += c.Conflicts
	}
	return n
}

func (r *report) stepFailures() int {
	n := 0
	for _, s := range r.Steps {
		if !s.OK {
			n++
		}
	}
	return n
}

func (r *report) reviewValues() int {
	n := 0
	for _, v := range r.Values {
		if !strings.HasPrefix(v.Action, "updated") && !strings.HasPrefix(v.Action, "added") &&
			!strings.HasPrefix(v.Action, "info:") && !strings.HasPrefix(v.Action, "removed upstream:") &&
			v.Action != "already up to date" && v.Action != "would update default" {
			n++
		}
	}
	return n
}

func (r *report) needsAttention() bool {
	for _, c := range r.Changed {
		if len(c.GuardsRemoved) > 0 || len(c.Unknown) > 0 {
			return true
		}
	}
	return r.conflicts() > 0 || r.stepFailures() > 0 || len(r.Problems) > 0 ||
		r.objectsToReview() > 0 || len(r.Removed) > 0 || len(r.UnmappedChanged) > 0 ||
		len(r.OtherFiles) > 0 || r.reviewValues() > 0 || len(r.Warnings) > 0 ||
		len(r.NotScaffolded) > 0 || failedResults(r.SampleResults)+failedResults(r.ChartResults) > 0 ||
		r.keptRemovals() > 0
}

func (r *report) keptRemovals() int {
	n := 0
	for _, rm := range r.Removals {
		if strings.HasPrefix(rm.Action, "kept") {
			n++
		}
	}
	return n
}

func failedResults(rs []fileResult) int {
	n := 0
	for _, r := range rs {
		if strings.HasPrefix(r.Action, "FAILED") {
			n++
		}
	}
	return n
}

func (r *report) scaffoldedCount() int {
	n := len(r.Scaffolded)
	for _, t := range r.NewTypes {
		n += len(t.Fields)
	}
	return n
}

func (r *report) summary() string {
	status := "CLEAN: no manual action needed, review the diff"
	if r.needsAttention() {
		status = "NEEDS ATTENTION: see the report"
	}
	s := fmt.Sprintf("templates merged: %d (conflicts: %d) | API fields added: %d (manual: %d) | value changes: %d (to review: %d) | new objects: %d (to review: %d) | removed objects: %d | new unresolved refs: %d | failed steps: %d\n%s",
		len(r.Changed), r.conflicts(), r.scaffoldedCount(), len(r.NotScaffolded), len(r.Values), r.reviewValues(),
		len(r.NewObjects), r.objectsToReview(), len(r.Removed), len(r.Problems), r.stepFailures(), status)
	if len(r.PreExisting) > 0 {
		s += fmt.Sprintf("\nnote: %d unresolved template reference(s) already existed before this bump (see report)", len(r.PreExisting))
	}
	return s
}

func (r *report) markdown() string {
	var b strings.Builder
	w := func(f string, a ...interface{}) { fmt.Fprintf(&b, f, a...) }
	w("# kube-ovn bump %s -> %s\n\n", r.From, r.To)
	if r.DryRun {
		w("> Dry run: the repository was not modified.\n\n")
	}
	w("```\n%s\n```\n\n", r.summary())
	w("Upstream sources compared:\n\n")
	for _, src := range r.Sources {
		w("- %s\n", src)
	}
	w("\n")
	if len(r.Warnings) > 0 {
		w("**Warnings:**\n\n")
		for _, x := range r.Warnings {
			w("- %s\n", x)
		}
		w("\n")
	}

	w("## Template changes (internal/templates)\n\n")
	if len(r.Changed) == 0 {
		w("No upstream template changes for objects shipped by the operator.\n\n")
	}
	for _, c := range r.Changed {
		state := "merged cleanly"
		if c.Conflicts > 0 {
			state = fmt.Sprintf("**%d CONFLICT(S): resolve the markers in the file**", c.Conflicts)
		}
		w("### `%s` in %s (%s/%s, upstream %s): %s\n\n", c.Var.Name, c.Var.File, c.Var.Kind, c.Var.Obj, c.DocFile, state)
		if c.Note != "" {
			w("**%s.**\n\n", c.Note)
		}
		for _, g := range c.GuardsAdded {
			w("Upstream now encloses this object in `%s`: wrapped the operator template in it.\n\n", g)
		}
		for _, g := range c.GuardsRemoved {
			w("**Upstream no longer encloses this object in `%s`: remove the block from the operator template if appropriate.**\n\n", g)
		}
		if len(c.Unknown) > 0 {
			w("Untranslated upstream values: `%s`\n\n", strings.Join(c.Unknown, "`, `"))
		}
		w("Upstream change (value names translated to operator names):\n\n```diff\n%s```\n\n", c.Upstream)
		w("Applied to operator template:\n\n```diff\n%s```\n\n", c.Operator)
	}

	if len(r.NewObjects) > 0 {
		w("## New upstream objects\n\n")
		w("Objects of a kind the operator already applies are added to the file of that kind and registered in its ")
		w("list. New built-in kinds get a new file plus generated Go code: the OrderedObjectList entry in ")
		w("internal/templates/objects.go, a case in render.InitialiseNewObject and an RBAC marker in ")
		w("internal/controller/configuration_controller.go.\n\n| object | upstream file | result |\n|---|---|---|\n")
		for _, o := range r.NewObjects {
			result := o.Result
			if r.DryRun && o.ok {
				result = "would be " + result
			}
			w("| `%s` | %s | %s |\n", o.Doc.Key(), o.Doc.Source+"/"+o.Doc.File, result)
		}
		w("\n")
	}
	if len(r.Removed) > 0 {
		w("## Objects removed upstream\n\n")
		for _, d := range r.Removed {
			w("- `%s` from %s\n", d.Key(), d.Source+"/"+d.File)
		}
		w("\n")
	}
	if len(r.UnmappedChanged) > 0 {
		w("## Changed upstream objects with no operator template (review)\n\n")
		for _, d := range r.UnmappedChanged {
			w("- `%s` in %s\n", d.Key(), d.Source+"/"+d.File)
		}
		w("\n")
	}
	if len(r.IgnoredChanged) > 0 {
		w("## Changed upstream objects the operator does not ship (ignored)\n\n")
		for _, d := range r.IgnoredChanged {
			w("- `%s` in %s\n", d.Key(), d.Source+"/"+d.File)
		}
		w("\n")
	}

	if r.scaffoldedCount() > 0 || len(r.NotScaffolded) > 0 || len(r.Similar) > 0 {
		w("## API fields added for new upstream values\n\n")
		w("Upstream values used by the merged templates that the operator did not expose. Names and types are derived ")
		w("from upstream: **review them**, they become part of the Configuration API.\n\n")
		if r.scaffoldedCount() > 0 {
			w("| upstream key | operator field | Go field | type | default |\n|---|---|---|---|---|\n")
			row := func(f *newField) {
				w("| `%s` | `%s` | `%s.%s` | `%s` | `%s` |\n", f.UpPath, f.OpPath, f.InType, f.GoName, f.GoType, f.Default)
			}
			for _, f := range r.Scaffolded {
				row(f)
			}
			for _, t := range r.NewTypes {
				for _, f := range t.Fields {
					row(f)
				}
			}
			w("\n")
		}
		if len(r.NewTypes) > 0 {
			w("New struct types: ")
			for i, t := range r.NewTypes {
				if i > 0 {
					w(", ")
				}
				w("`%s`", t.Name)
			}
			w(".\n\n")
		}
		for _, f := range r.Scaffolded {
			if f.Reused && strings.HasSuffix(f.GoType, "ResourceSpec") {
				w("`%s` reuses `%s`: if partial resource specs must be defaulted, add it to "+
					"`ApplyConfigurationDefaults` in internal/webhook/v1/configuration_webhook.go.\n\n", f.OpPath, f.GoType)
			}
		}
		if len(r.Similar) > 0 {
			w("Mapped to an existing field with a similar name instead of adding one (review):\n\n")
			for _, sv := range r.Similar {
				w("- `%s` -> `.%s`\n", sv.UpPath, sv.OpPath)
			}
			w("\n")
		}
		if len(r.NotScaffolded) > 0 {
			w("**Not added, needs a manual API change:**\n\n| upstream key | reason |\n|---|---|\n")
			for _, sv := range r.NotScaffolded {
				w("| `%s` | %s |\n", sv.UpPath, sv.Reason)
			}
			w("\n")
		}
	}

	w("## values.yaml changes\n\n")
	if len(r.Values) == 0 {
		w("None.\n\n")
	} else {
		w("| source | upstream key | operator field | %s | %s | operator default (before) | action |\n|---|---|---|---|---|---|---|\n", r.From, r.To)
		for _, v := range r.Values {
			action := v.Action
			w("| %s | `%s` | `%s` | `%s` | `%s` | `%s` | %s |\n", v.Source, v.Up, v.Op, cell(v.From), cell(v.To), v.Current, action)
		}
		w("\n")
	}

	if len(r.OtherFiles) > 0 {
		w("## Other upstream chart files changed (review)\n\n")
		w("`_helpers.tpl` changes must be ported to `generateIncludeValues` in internal/render/render.go.\n\n")
		for _, f := range sortedKeys(r.OtherFiles) {
			w("### %s\n\n```diff\n%s```\n\n", f, r.OtherFiles[f])
		}
	}

	w("## Template reference validation\n\n")
	w("Every `.Values` reference and `include` in internal/templates must resolve to a ConfigurationSpec field or a generateIncludeValues key.\n\n")
	if len(r.Problems) == 0 {
		w("No new unresolved references introduced by this bump.\n\n")
	} else {
		w("**Introduced by this bump:**\n\n")
		problemTable(w, r.Problems)
	}
	if len(r.PreExisting) > 0 {
		w("Already present before this bump (not caused by it, but worth fixing):\n\n")
		problemTable(w, r.PreExisting)
	}

	if len(r.Steps) > 0 {
		w("## Steps\n\n")
		for _, s := range r.Steps {
			mark := "ok"
			if !s.OK {
				mark = "FAILED"
			}
			if s.OK && s.Result != "ok" {
				mark = s.Result
			}
			w("- %s: %s\n", s.Name, mark)
			if !s.OK {
				w("\n```\n%s\n```\n", s.Result)
			}
		}
		w("\n")
	}

	if len(r.Removals) > 0 {
		w("## Removed upstream values\n\n")
		w("Operator fields of values removed upstream are dropped from api/v1, config/samples and the charts when no ")
		w("template or Go code uses them anymore (disable with `--keep-removed`).\n\n| upstream key | operator field | result |\n|---|---|---|\n")
		for _, rm := range r.Removals {
			w("| `%s` | `%s` | %s |\n", rm.UpPath, rm.OpPath, rm.Action)
		}
		w("\n")
	}
	r.writeResults(w, "config/samples", r.SampleResults)
	if r.ChartsDir != "" {
		r.writeResults(w, "harvester/charts ("+r.ChartsDir+")", r.ChartResults)
	}

	w("## Follow-ups in other repositories\n\n")
	if r.ChartsDir == "" {
		w("- harvester/charts: run the bump with `--charts <checkout>`, or apply the recorded changes later with ")
		w("`go run ./hack/bump charts --changes <this report>.json --charts <checkout>`. ")
		w("It copies the CRD and updates `values.yaml`, `templates/configmap.yaml` and `templates/configuration.yaml`.\n")
	}
	w("- harvester/harvester: bump the kubeovn-operator version in the addon `version_info`.\n\n")

	for _, src := range sortedKeys(r.Learned) {
		l := r.Learned[src]
		w("<details><summary>Learned %s -> operator value names (%d)</summary>\n\n", src, len(l))
		for _, k := range sortedKeys(l) {
			w("- `%s` -> `%s`\n", k, l[k])
		}
		w("\n</details>\n\n")
	}
	return b.String()
}

func cell(v interface{}) string {
	if v == nil {
		return "-"
	}
	return strings.ReplaceAll(formatValue(v), "|", `\|`)
}

func problemTable(w func(string, ...interface{}), probs []Problem) {
	w("| file | var | reference | hint |\n|---|---|---|---|\n")
	for _, p := range probs {
		w("| %s | `%s` | `%s` | %s |\n", p.File, p.Var, p.Ref, p.Hint)
	}
	w("\n")
}

func (r *report) writeResults(w func(string, ...interface{}), title string, results []fileResult) {
	if len(results) == 0 {
		return
	}
	w("## %s\n\n| file | field | result |\n|---|---|---|\n", title)
	for _, res := range results {
		path := res.Path
		if path != "" {
			path = "`" + path + "`"
		}
		w("| %s | %s | %s |\n", res.File, path, res.Action)
	}
	w("\n")
}

// objectsToReview counts new objects that were not added or are of a new kind.
func (r *report) objectsToReview() int {
	n := 0
	for _, o := range r.NewObjects {
		if !o.ok || o.NewKind {
			n++
		}
	}
	return n
}
