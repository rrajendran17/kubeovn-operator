package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/harvester/kubeovn-operator/api/v1"
)

const templatesDir = "internal/templates"

// TemplateVar is a raw-string template variable in internal/templates/*.go.
type TemplateVar struct {
	File string // repo relative path
	Name string
	Text string // content of the raw string
	Kind string
	Obj  string // metadata.name
}

func (v TemplateVar) Key() string { return v.Kind + "/" + v.Obj }

// loadTemplateVars parses every template file and returns its raw-string vars.
func loadTemplateVars(repo string) ([]*TemplateVar, error) {
	files, err := filepath.Glob(filepath.Join(repo, templatesDir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []*TemplateVar
	for _, f := range files {
		vars, err := rawStringVars(f)
		if err != nil {
			return nil, err
		}
		rel, _ := filepath.Rel(repo, f)
		for name, lit := range vars {
			text := lit.text
			kind, obj := docIdentity(text)
			out = append(out, &TemplateVar{File: rel, Name: name, Text: text, Kind: kind, Obj: obj})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File+out[i].Name < out[j].File+out[j].Name })
	return out, nil
}

type rawLit struct {
	start, end int // byte offsets of the literal including backticks
	text       string
}

func rawStringVars(path string) (map[string]rawLit, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]rawLit{}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, v := range vs.Values {
			lit, ok := v.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || !strings.HasPrefix(lit.Value, "`") || i >= len(vs.Names) {
				continue
			}
			out[vs.Names[i].Name] = rawLit{
				start: fset.Position(lit.Pos()).Offset,
				end:   fset.Position(lit.End()).Offset,
				text:  lit.Value[1 : len(lit.Value)-1],
			}
		}
		return false
	})
	return out, nil
}

// writeTemplateVars replaces the raw strings of the given vars in their files.
func writeTemplateVars(repo string, updated []*TemplateVar) error {
	byFile := map[string][]*TemplateVar{}
	for _, v := range updated {
		byFile[v.File] = append(byFile[v.File], v)
	}
	for rel, vars := range byFile {
		path := filepath.Join(repo, rel)
		lits, err := rawStringVars(path)
		if err != nil {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// apply from the end of the file so offsets stay valid
		sort.Slice(vars, func(i, j int) bool { return lits[vars[i].Name].start > lits[vars[j].Name].start })
		for _, v := range vars {
			if strings.Contains(v.Text, "`") {
				return fmt.Errorf("%s: %s: template contains a backtick, cannot be a Go raw string", rel, v.Name)
			}
			l, ok := lits[v.Name]
			if !ok {
				return fmt.Errorf("%s: var %s not found", rel, v.Name)
			}
			src = append(src[:l.start:l.start], append([]byte("`"+v.Text+"`"), src[l.end:]...)...)
		}
		if err := os.WriteFile(path, src, 0o644); err != nil { //nolint:gosec // developer tool: local repo paths and validated release tags only
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Known .Values paths (from ConfigurationSpec) and include keys
// ---------------------------------------------------------------------------

// fieldInfo locates the Go struct field backing an operator .Values path.
type fieldInfo struct {
	StructName string // Go struct the field is declared in
	FieldName  string
	TypeName   string // Go struct type of the field itself (struct fields only)
	Leaf       bool
}

type operatorPaths struct {
	paths  map[string]fieldInfo
	opaque []string // prefixes below which anything is accepted (maps, quantities, ...)
	// struct type name -> json names of its fields, and how many fields use it
	types   map[string][]string
	typeUse map[string]int
}

// add registers a path that does not exist in the compiled API yet (scaffolded
// fields), so templates referencing it validate.
func (op *operatorPaths) add(path string, leaf bool) {
	if _, ok := op.paths[path]; !ok {
		op.paths[path] = fieldInfo{Leaf: leaf}
	}
}

// typeOf returns the Go struct type backing an operator path ("" = root).
func (op *operatorPaths) typeOf(path string) string {
	if path == "" {
		return "ConfigurationSpec"
	}
	return op.paths[path].TypeName
}

var opaqueTypes = map[reflect.Type]bool{
	reflect.TypeOf(resource.Quantity{}): true,
	reflect.TypeOf(metav1.Time{}):       true,
	reflect.TypeOf(metav1.Duration{}):   true,
}

func loadOperatorPaths() *operatorPaths {
	op := &operatorPaths{paths: map[string]fieldInfo{}, types: map[string][]string{}, typeUse: map[string]int{}}
	// values set directly by internal/render.GenerateObjects
	for _, p := range []string{"namespace", "caCert", "MASTER_NODES"} {
		op.paths[p] = fieldInfo{Leaf: true}
	}
	op.walk("", reflect.TypeOf(kubeovnv1.ConfigurationSpec{}))
	return op
}

func jsonFieldNames(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		if n := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]; n != "" && n != "-" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (op *operatorPaths) walk(prefix string, t reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if name == "" { // embedded/inline
			if ft.Kind() == reflect.Struct {
				op.walk(prefix, ft)
			}
			continue
		}
		info := fieldInfo{StructName: t.Name(), FieldName: f.Name}
		switch {
		case ft.Kind() == reflect.Struct && !opaqueTypes[ft]:
			info.TypeName = ft.Name()
			op.paths[path] = info
			op.typeUse[ft.Name()]++
			if _, seen := op.types[ft.Name()]; !seen {
				op.types[ft.Name()] = jsonFieldNames(ft)
			}
			op.walk(path, ft)
		case ft.Kind() == reflect.Map || ft.Kind() == reflect.Interface || ft.Kind() == reflect.Slice || opaqueTypes[ft]:
			info.Leaf = true
			op.paths[path] = info
			op.opaque = append(op.opaque, path+".")
		default:
			info.Leaf = true
			op.paths[path] = info
		}
	}
}

// Has reports whether p is a valid .Values path for the operator.
func (op *operatorPaths) Has(p string) bool {
	if _, ok := op.paths[p]; ok {
		return true
	}
	for _, o := range op.opaque {
		if strings.HasPrefix(p, o) {
			return true
		}
	}
	return false
}

// includeKeys returns the top-level keys of the map returned by
// generateIncludeValues in internal/render/render.go, plus keys the renderer
// sets on that map directly.
func includeKeys(repo string) (map[string]bool, error) {
	path := filepath.Join(repo, "internal/render/render.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{"masterNodeAffinity": true}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "generateIncludeValues" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 {
				return true
			}
			cl, ok := ret.Results[0].(*ast.CompositeLit)
			if !ok {
				return true
			}
			for _, e := range cl.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if bl, ok := kv.Key.(*ast.BasicLit); ok {
						if s, err := strconv.Unquote(bl.Value); err == nil {
							keys[s] = true
						}
					}
				}
			}
			return false
		})
	}
	if len(keys) == 1 {
		return nil, fmt.Errorf("could not find generateIncludeValues map in %s", path)
	}
	return keys, nil
}

// ---------------------------------------------------------------------------
// Version and defaults
// ---------------------------------------------------------------------------

var (
	versionVarRe     = regexp.MustCompile(`(?m)^(\s*version\s*=\s*")([^"]+)(")`)
	defaultVersionRe = regexp.MustCompile(`(?m)^(\s*DefaultVersion\s*=\s*")([^"]+)(")`)
)

func currentVersion(repo string) (string, error) {
	b, err := os.ReadFile(filepath.Join(repo, "cmd/main.go"))
	if err != nil {
		return "", err
	}
	m := defaultVersionRe.FindSubmatch(b)
	if m == nil {
		return "", fmt.Errorf("DefaultVersion not found in cmd/main.go")
	}
	return string(m[2]), nil
}

func setVersion(repo, version string) error {
	path := filepath.Join(repo, "cmd/main.go")
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, re := range []*regexp.Regexp{versionVarRe, defaultVersionRe} {
		if !re.Match(b) {
			return fmt.Errorf("pattern %s not found in cmd/main.go", re)
		}
		b = re.ReplaceAll(b, []byte("${1}"+version+"${3}"))
	}
	return os.WriteFile(path, b, 0o644) //nolint:gosec // developer tool: local repo paths and validated release tags only
}

var kbDefaultRe = regexp.MustCompile(`^//\s*\+kubebuilder:default:=(.*)$`)

// kbDefault is the +kubebuilder:default marker of a field in api/v1.
type kbDefault struct {
	File  string
	Start int // byte offset of the value
	End   int
	Raw   string // raw marker value, e.g. "v1.17.0-dpdk" including quotes
}

func (d kbDefault) Value() string { return strings.Trim(d.Raw, `"`) }

func findKBDefault(repo string, fi fieldInfo) (*kbDefault, error) {
	files, err := filepath.Glob(filepath.Join(repo, "api/v1/*_types.go"))
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		var found *kbDefault
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || ts.Name.Name != fi.StructName {
				return found == nil
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return false
			}
			for _, fld := range st.Fields.List {
				if len(fld.Names) == 0 || fld.Names[0].Name != fi.FieldName || fld.Doc == nil {
					continue
				}
				for _, c := range fld.Doc.List {
					m := kbDefaultRe.FindStringSubmatchIndex(c.Text)
					if m == nil {
						continue
					}
					off := fset.Position(c.Pos()).Offset
					rel, _ := filepath.Rel(repo, path)
					found = &kbDefault{File: rel, Start: off + m[2], End: off + m[3], Raw: c.Text[m[2]:m[3]]}
				}
			}
			return false
		})
		if found != nil {
			return found, nil
		}
	}
	return nil, nil
}

func setKBDefault(repo string, d *kbDefault, value interface{}) (string, error) {
	path := filepath.Join(repo, d.File)
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var raw string
	switch v := value.(type) {
	case string:
		raw = strconv.Quote(v)
	default:
		raw = formatValue(v)
	}
	b = append(b[:d.Start:d.Start], append([]byte(raw), b[d.End:]...)...)
	return raw, os.WriteFile(path, b, 0o644) //nolint:gosec // developer tool: local repo paths only
}
