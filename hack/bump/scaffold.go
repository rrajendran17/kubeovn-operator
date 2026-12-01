package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Scaffolding adds API fields to api/v1 for upstream values that the merged
// templates reference but the operator does not expose yet, typically values
// introduced by a new upstream minor release.

type newField struct {
	UpPath   string // upstream values.yaml path
	OpPath   string // operator .Values path
	Parent   string // operator parent path ("" = ConfigurationSpec)
	InType   string // Go struct the field is added to
	JSONName string
	GoName   string
	GoType   string
	Default  string      // +kubebuilder:default literal, "" for none
	Value    interface{} // upstream default with operator key names, for samples and charts
	Reused   bool        // GoType is an existing struct type
	TopLevel bool        // parent existed before scaffolding (charts/samples add this node)
}

type newType struct {
	Name   string
	UpPath string
	Fields []*newField
}

type skippedValue struct{ UpPath, Reason string }

// similarValue is an upstream value mapped to an existing operator field whose
// name differs by one character (e.g. OVN_IPSEC_KEY_DIR -> ovnIPSecKeysDir).
type similarValue struct{ UpPath, OpPath string }

type scaffoldPlan struct {
	Fields   []*newField
	Types    []*newType
	Skipped  []skippedValue
	Similar  []similarValue
	mapped   map[string]string // upstream path -> operator path, including subpaths
	types    map[string]*newType
	structOf map[string]string // operator path of a planned struct field -> its new type
}

// builtinCasing is used for tokens the translator has not learned a casing for.
var builtinCasing = map[string]string{
	"ACL": "ACL", "ANP": "ANP", "API": "API", "BFD": "BFD", "BGP": "BGP", "CIDR": "CIDR", "CNI": "CNI",
	"CPU": "CPU", "DNAT": "DNAT", "DNS": "DNS", "DPDK": "DPDK", "EIP": "EIP", "FIP": "FIP", "IC": "IC",
	"ICMP": "ICMP", "ID": "ID", "IP": "IP", "IPS": "IPS", "IPSEC": "IPSec", "IPV4": "IPv4", "IPV6": "IPv6",
	"LB": "LB", "MAC": "MAC", "MTU": "MTU", "NAT": "NAT", "NP": "NP", "OVN": "OVN", "OVS": "OVS",
	"OVSDB": "OVSDB", "QOS": "QoS", "SNAT": "SNAT", "SSL": "SSL", "SVC": "SVC", "TCP": "TCP", "TLS": "TLS",
	"TPROXY": "TProxy", "UDP": "UDP", "URL": "URL", "VIP": "VIP", "VLAN": "VLAN", "VM": "VM", "VPC": "VPC",
}

// learnCasing derives the casing of upstream name tokens (e.g. LB -> LB,
// GW -> Gw) from the renames learned between upstream and operator names.
func (t *Translator) learnCasing() map[string]string {
	v := votes{}
	for up, op := range t.learned {
		upLeaf, opLeaf := lastSeg(up), lastSeg(op)
		if !strings.Contains(upLeaf, "_") && upLeaf != strings.ToUpper(upLeaf) {
			continue
		}
		pos := 0
		for i, tok := range strings.Split(upLeaf, "_") {
			if tok == "" || pos+len(tok) > len(opLeaf) || !strings.EqualFold(opLeaf[pos:pos+len(tok)], tok) {
				break
			}
			if i > 0 {
				v.add(strings.ToUpper(tok), opLeaf[pos:pos+len(tok)])
			}
			pos += len(tok)
		}
	}
	return v.best()
}

var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// nameTokens splits an upstream key (SCREAMING_SNAKE, kebab or camelCase).
func nameTokens(seg string) []string {
	if strings.ContainsAny(seg, "_-") || seg == strings.ToUpper(seg) {
		parts := strings.FieldsFunc(seg, func(r rune) bool { return r == '_' || r == '-' })
		out := make([]string, 0, len(parts))
		for _, t := range parts {
			out = append(out, strings.ToUpper(t))
		}
		return out
	}
	return strings.Fields(camelBoundary.ReplaceAllString(seg, "$1 $2"))
}

func isCamel(seg string) bool {
	return !strings.ContainsAny(seg, "_-") && seg != strings.ToUpper(seg)
}

func tokenCase(tok string, casing map[string]string) string {
	up := strings.ToUpper(tok)
	if c, ok := casing[up]; ok {
		return c
	}
	if c, ok := builtinCasing[up]; ok {
		return c
	}
	if tok != up { // camelCase token: keep, upper-case the first letter
		return strings.ToUpper(tok[:1]) + tok[1:]
	}
	return up[:1] + strings.ToLower(up[1:])
}

// jsonName is the operator json name for an upstream key.
func jsonName(seg string, casing map[string]string) string {
	if isCamel(seg) {
		return seg
	}
	toks := nameTokens(seg)
	var b strings.Builder
	for i, tok := range toks {
		if i == 0 {
			b.WriteString(strings.ToLower(tok))
			continue
		}
		b.WriteString(tokenCase(tok, casing))
	}
	return b.String()
}

// goName is the exported Go identifier for an upstream key.
func goName(seg string, casing map[string]string) string {
	var b strings.Builder
	for _, tok := range nameTokens(seg) {
		b.WriteString(tokenCase(tok, casing))
	}
	return b.String()
}

// structPrefix returns the operator struct path for an upstream prefix.
func (t *Translator) structPrefix(up string) (string, bool) {
	if up == "" {
		return "", true
	}
	if p, _, ok := t.Path(up); ok {
		if fi, ok := t.op.paths[p]; ok && !fi.Leaf {
			return p, true
		}
		return "", false
	}
	if !strings.Contains(up, ".") {
		if sec, ok := t.sections[up]; ok {
			if fi, ok := t.op.paths[sec]; ok && !fi.Leaf {
				return sec, true
			}
		}
	}
	return "", false
}

func lookupValue(m map[string]interface{}, path string) (interface{}, bool) {
	var cur interface{} = m
	for _, seg := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]interface{})
		if !ok {
			return nil, false
		}
		if cur, ok = mm[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// planScaffold decides the API fields to add for the given untranslated
// upstream value references.
func planScaffold(tr *Translator, op *operatorPaths, values map[string]interface{}, refs []string) *scaffoldPlan {
	p := &scaffoldPlan{mapped: map[string]string{}, types: map[string]*newType{}, structOf: map[string]string{}}
	casing := tr.learnCasing()
	skipped := map[string]bool{}
	skip := func(up, reason string) {
		if !skipped[up] {
			skipped[up] = true
			p.Skipped = append(p.Skipped, skippedValue{up, reason})
		}
	}

	var ensure func(segs []string) (string, bool)
	// addField creates the field for upstream path up below an operator struct.
	addField := func(parentOp, inType, up string, val interface{}, topLevel bool) (*newField, bool) {
		seg := lastSeg(up)
		f := &newField{UpPath: up, Parent: parentOp, InType: inType, JSONName: jsonName(seg, casing),
			GoName: goName(seg, casing), TopLevel: topLevel}
		f.OpPath = joinPath(parentOp, f.JSONName)
		if _, exists := op.paths[f.OpPath]; exists {
			skip(up, fmt.Sprintf("operator already has .%s with a different upstream name; add a valueOverrides entry", f.OpPath))
			return nil, false
		}
		if !p.fill(f, val, casing, op, skip) {
			return nil, false
		}
		return f, true
	}
	ensure = func(segs []string) (string, bool) {
		up := strings.Join(segs, ".")
		if opPath, ok := p.mapped[up]; ok {
			return opPath, true
		}
		if opPath, ok := tr.structPrefix(up); ok {
			return opPath, true
		}
		if len(segs) == 0 {
			return "", true
		}
		parent, ok := ensure(segs[:len(segs)-1])
		if !ok {
			return "", false
		}
		if _, planned := p.structOf[parent]; planned {
			// new structs get their whole upstream subtree; a missing child was skipped
			return "", false
		}
		val, ok := lookupValue(values, up)
		if !ok {
			skip(up, "not in upstream values.yaml (computed by a helper?): add the field manually")
			return "", false
		}
		inType := op.typeOf(parent)
		if inType == "" {
			skip(up, fmt.Sprintf("operator .%s is not a struct", parent))
			return "", false
		}
		if match := similarSibling(op, parent, lastSeg(up)); match != "" {
			p.Similar = append(p.Similar, similarValue{up, match})
			p.mapped[up] = match
			return match, true
		}
		if n := op.typeUse[inType]; n > 1 {
			skip(up, fmt.Sprintf("would be added to %s, which %d operator fields share: give .%s its own type first "+
				"(as done for kubeOvnMonitor in v1.17.0)", inType, n, parent))
			return "", false
		}
		f, ok := addField(parent, inType, up, val, true)
		if !ok {
			return "", false
		}
		p.Fields = append(p.Fields, f)
		return f.OpPath, true
	}

	for _, up := range uniq(refs) {
		if _, ok := p.mapped[up]; ok {
			continue
		}
		ensure(strings.Split(up, "."))
	}
	sort.Slice(p.Skipped, func(i, j int) bool { return p.Skipped[i].UpPath < p.Skipped[j].UpPath })
	return p
}

func joinPath(parent, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

// fill sets type, default and value of a field from the upstream default and
// registers the new paths. Maps become new or reused struct types.
func (p *scaffoldPlan) fill(f *newField, val interface{}, casing map[string]string, op *operatorPaths,
	skip func(string, string)) bool {
	switch v := val.(type) {
	case bool:
		f.GoType, f.Default, f.Value = "*bool", strconv.FormatBool(v), v
	case float64:
		if v != math.Trunc(v) {
			skip(f.UpPath, fmt.Sprintf("upstream default %v is not an integer: add the field manually", v))
			return false
		}
		f.GoType, f.Default, f.Value = "int", strconv.FormatInt(int64(v), 10), int64(v)
		if v > math.MaxInt32 || v < math.MinInt32 {
			f.GoType = "int64"
		}
	case string:
		f.GoType, f.Default, f.Value = "string", strconv.Quote(v), v
	case nil:
		skip(f.UpPath, "upstream default is null, the type is unknown: add the field manually")
		return false
	case []interface{}:
		for _, e := range v {
			if _, ok := e.(string); !ok {
				skip(f.UpPath, "upstream default is a list of non-strings: add the field manually")
				return false
			}
		}
		f.GoType, f.Value = "[]string", v
	case map[string]interface{}:
		if len(v) == 0 {
			f.GoType, f.Value = "map[string]string", map[string]interface{}{}
			break
		}
		renamed := map[string]interface{}{}
		var keys []string
		for k, c := range v {
			renamed[jsonName(k, casing)] = c
			keys = append(keys, jsonName(k, casing))
		}
		sort.Strings(keys)
		for name, fields := range op.types {
			if strings.Join(fields, ",") == strings.Join(keys, ",") {
				// same field set as an existing type, e.g. ResourceSpec
				lit, ok := kbLiteral(renamed)
				if !ok {
					break
				}
				f.GoType, f.Default, f.Reused = name, lit, true
				f.Value = deepRename(v, casing)
				p.register(f.UpPath, f.OpPath, v, casing, op)
				return true
			}
		}
		stem := strings.TrimSuffix(f.InType, "Spec")
		if f.InType == "ConfigurationSpec" {
			stem = ""
		}
		name := stem + f.GoName + "Spec"
		for i := 2; op.types[name] != nil || p.types[name] != nil; i++ {
			name = fmt.Sprintf("%s%s%dSpec", stem, f.GoName, i)
		}
		nt := &newType{Name: name, UpPath: f.UpPath}
		p.types[name] = nt
		p.Types = append(p.Types, nt)
		f.GoType, f.Default = name, "{}"
		p.mapped[f.UpPath] = f.OpPath
		p.structOf[f.OpPath] = name
		op.add(f.OpPath, false)
		var childKeys []string
		for k := range v {
			childKeys = append(childKeys, k)
		}
		sort.Strings(childKeys)
		value := map[string]interface{}{}
		for _, k := range childKeys {
			cf := &newField{UpPath: f.UpPath + "." + k, Parent: f.OpPath, InType: name,
				JSONName: jsonName(k, casing), GoName: goName(k, casing)}
			cf.OpPath = joinPath(f.OpPath, cf.JSONName)
			if !p.fill(cf, v[k], casing, op, skip) {
				continue
			}
			nt.Fields = append(nt.Fields, cf)
			value[cf.JSONName] = cf.Value
		}
		f.Value = value
		return true
	default:
		skip(f.UpPath, fmt.Sprintf("unsupported upstream default type %T: add the field manually", val))
		return false
	}
	p.mapped[f.UpPath] = f.OpPath
	op.add(f.OpPath, true)
	return true
}

// register maps every upstream subpath of a reused struct to its operator path.
func (p *scaffoldPlan) register(up, opPath string, val interface{}, casing map[string]string, op *operatorPaths) {
	p.mapped[up] = opPath
	m, ok := val.(map[string]interface{})
	op.add(opPath, !ok)
	for k, c := range m {
		p.register(up+"."+k, opPath+"."+jsonName(k, casing), c, casing, op)
	}
}

func deepRename(v interface{}, casing map[string]string) interface{} {
	m, ok := v.(map[string]interface{})
	if !ok {
		return v
	}
	out := map[string]interface{}{}
	for k, c := range m {
		out[jsonName(k, casing)] = deepRename(c, casing)
	}
	return out
}

// kbLiteral renders a value as a +kubebuilder:default literal,
// e.g. {limits:{cpu:"1000m"},requests:{cpu:"10m"}}.
func kbLiteral(v interface{}) (string, bool) {
	switch x := v.(type) {
	case bool:
		return strconv.FormatBool(x), true
	case float64:
		return formatValue(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case string:
		return strconv.Quote(x), true
	case map[string]interface{}:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			s, ok := kbLiteral(x[k])
			if !ok {
				return "", false
			}
			parts = append(parts, k+":"+s)
		}
		return "{" + strings.Join(parts, ",") + "}", true
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Go source
// ---------------------------------------------------------------------------

const typesFile = "api/v1/configuration_types.go"

func fieldSource(f *newField) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\t// %s is upstream kube-ovn values.yaml `%s` (added by hack/bump).\n", f.GoName, f.UpPath)
	if f.Default != "" {
		fmt.Fprintf(&b, "\t// +kubebuilder:default:=%s\n", f.Default)
	}
	fmt.Fprintf(&b, "\t%s %s `json:\"%s,omitempty\"`\n", f.GoName, f.GoType, f.JSONName)
	return b.String()
}

// applyScaffoldGo writes the planned fields and types into api/v1.
func applyScaffoldGo(repo string, p *scaffoldPlan) error {
	if len(p.Fields) == 0 {
		return nil
	}
	path := filepath.Join(repo, typesFile)
	src, err := os.ReadFile(path) //nolint:gosec // developer tool: local repo file
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return err
	}
	type edit struct {
		off  int
		text string
	}
	var edits []edit
	closing := map[string]int{} // struct type -> offset of its closing brace
	declEnd := map[string]int{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, s := range gd.Specs {
			ts := s.(*ast.TypeSpec)
			if st, ok := ts.Type.(*ast.StructType); ok {
				closing[ts.Name.Name] = fset.Position(st.Fields.Closing).Offset
				declEnd[ts.Name.Name] = fset.Position(gd.End()).Offset
			}
		}
	}
	byType := map[string][]*newField{}
	for _, nf := range p.Fields {
		byType[nf.InType] = append(byType[nf.InType], nf)
	}
	for typ, fields := range byType {
		off, ok := closing[typ]
		if !ok {
			return fmt.Errorf("struct %s not found in %s", typ, typesFile)
		}
		var b strings.Builder
		b.WriteString("\n")
		for _, nf := range fields {
			b.WriteString(fieldSource(nf))
		}
		edits = append(edits, edit{off, b.String()})
	}
	// new types go right after ConfigurationSpec, in creation order
	var types strings.Builder
	for _, nt := range p.Types {
		fmt.Fprintf(&types, "\n// %s is upstream kube-ovn values.yaml `%s` (added by hack/bump).\ntype %s struct {\n", nt.Name, nt.UpPath, nt.Name)
		for i, nf := range nt.Fields {
			if i > 0 {
				types.WriteString("\n")
			}
			types.WriteString(fieldSource(nf))
		}
		types.WriteString("}\n")
	}
	if types.Len() > 0 {
		off, ok := declEnd["ConfigurationSpec"]
		if !ok {
			return fmt.Errorf("ConfigurationSpec not found in %s", typesFile)
		}
		edits = append(edits, edit{off, "\n" + types.String()})
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].off > edits[j].off })
	for _, e := range edits {
		src = append(src[:e.off:e.off], append([]byte(e.text), src[e.off:]...)...)
	}
	out, err := format.Source(src)
	if err != nil {
		return fmt.Errorf("formatting %s after adding fields: %w", typesFile, err)
	}
	return os.WriteFile(path, out, 0o644) //nolint:gosec // developer tool: local repo file
}

// rewriteRefs replaces references to scaffolded upstream values in a template.
func rewriteRefs(text string, mapped map[string]string) string {
	text = valuesRefRe.ReplaceAllStringFunc(text, func(m string) string {
		if op, ok := mapped[m[len(".Values."):]]; ok {
			return ".Values." + op
		}
		return m
	})
	return indexRefRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := indexRefRe.FindStringSubmatch(m)
		qs := quotedRe.FindAllStringSubmatch(sub[2], -1)
		segs := make([]string, 0, len(qs))
		for _, q := range qs {
			segs = append(segs, q[1])
		}
		if op, ok := mapped[strings.Join(segs, ".")]; ok {
			return "index " + sub[1] + `.Values "` + strings.ReplaceAll(op, ".", `" "`) + `"`
		}
		return m
	})
}

// refsIn returns the upstream value paths referenced in a template, in both
// the .Values.a.b and index .Values "a" "b" forms.
func refsIn(text string) []string {
	out := make([]string, 0, 8)
	for _, m := range valuesRefRe.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	for _, m := range indexRefRe.FindAllStringSubmatch(text, -1) {
		var segs []string
		for _, q := range quotedRe.FindAllStringSubmatch(m[2], -1) {
			segs = append(segs, q[1])
		}
		out = append(out, strings.Join(segs, "."))
	}
	return out
}

// similarSibling returns the single existing field below parent whose
// normalized name is at most one edit away from the upstream key.
func similarSibling(op *operatorPaths, parent, seg string) string {
	want := norm(seg)
	if len(want) < 6 {
		return ""
	}
	var found []string
	for p := range op.paths {
		par := ""
		if i := strings.LastIndex(p, "."); i >= 0 {
			par = p[:i]
		}
		if par == parent && editDistance(norm(lastSeg(p)), want) <= 1 {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
