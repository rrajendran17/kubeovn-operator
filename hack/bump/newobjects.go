package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// New upstream objects are added to internal/templates:
//   - of a kind the operator already applies: as a new template var in the
//     file holding that kind's *List var, registered in the list;
//   - of a new built-in Kubernetes kind: in a new file, together with the Go
//     code the operator needs for a new kind (OrderedObjectList entry,
//     render.InitialiseNewObject case, RBAC marker).

// kindInfo describes a built-in Kubernetes kind the operator can apply.
type kindInfo struct {
	Alias, Import, Group, Resource string
	MinKube                        string // first Kubernetes version where the kind is GA, if recent
}

var builtinKinds = map[string]kindInfo{
	"ConfigMap":                        {"corev1", "k8s.io/api/core/v1", "", "configmaps", ""},
	"Secret":                           {"corev1", "k8s.io/api/core/v1", "", "secrets", ""},
	"Service":                          {"corev1", "k8s.io/api/core/v1", "", "services", ""},
	"ServiceAccount":                   {"corev1", "k8s.io/api/core/v1", "", "serviceaccounts", ""},
	"PersistentVolumeClaim":            {"corev1", "k8s.io/api/core/v1", "", "persistentvolumeclaims", ""},
	"Deployment":                       {"appsv1", "k8s.io/api/apps/v1", "apps", "deployments", ""},
	"DaemonSet":                        {"appsv1", "k8s.io/api/apps/v1", "apps", "daemonsets", ""},
	"StatefulSet":                      {"appsv1", "k8s.io/api/apps/v1", "apps", "statefulsets", ""},
	"Job":                              {"batchv1", "k8s.io/api/batch/v1", "batch", "jobs", ""},
	"CronJob":                          {"batchv1", "k8s.io/api/batch/v1", "batch", "cronjobs", ""},
	"Role":                             {"rbacv1", "k8s.io/api/rbac/v1", "rbac.authorization.k8s.io", "roles", ""},
	"RoleBinding":                      {"rbacv1", "k8s.io/api/rbac/v1", "rbac.authorization.k8s.io", "rolebindings", ""},
	"ClusterRole":                      {"rbacv1", "k8s.io/api/rbac/v1", "rbac.authorization.k8s.io", "clusterroles", ""},
	"ClusterRoleBinding":               {"rbacv1", "k8s.io/api/rbac/v1", "rbac.authorization.k8s.io", "clusterrolebindings", ""},
	"NetworkPolicy":                    {"networkingv1", "k8s.io/api/networking/v1", "networking.k8s.io", "networkpolicies", ""},
	"PodDisruptionBudget":              {"policyv1", "k8s.io/api/policy/v1", "policy", "poddisruptionbudgets", ""},
	"PriorityClass":                    {"schedulingv1", "k8s.io/api/scheduling/v1", "scheduling.k8s.io", "priorityclasses", ""},
	"ValidatingWebhookConfiguration":   {"admissionregistrationv1", "k8s.io/api/admissionregistration/v1", "admissionregistration.k8s.io", "validatingwebhookconfigurations", ""},
	"MutatingWebhookConfiguration":     {"admissionregistrationv1", "k8s.io/api/admissionregistration/v1", "admissionregistration.k8s.io", "mutatingwebhookconfigurations", ""},
	"ValidatingAdmissionPolicy":        {"admissionregistrationv1", "k8s.io/api/admissionregistration/v1", "admissionregistration.k8s.io", "validatingadmissionpolicies", "1.30"},
	"ValidatingAdmissionPolicyBinding": {"admissionregistrationv1", "k8s.io/api/admissionregistration/v1", "admissionregistration.k8s.io", "validatingadmissionpolicybindings", "1.30"},
	"CustomResourceDefinition":         {"apiextensionsv1", "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1", "apiextensions.k8s.io", "customresourcedefinitions", ""},
}

// newObject is an upstream object that did not exist at --from.
type newObject struct {
	Doc     Doc
	Var     string // template var name
	File    string // repo relative file
	List    string // *List var the object is registered in
	Text    string // translated template
	NewKind bool
	Result  string
	ok      bool
}

// templateLists maps a kind to its *List var, from OrderedObjectList in
// internal/templates/objects.go.
func templateLists(repo string) (map[string]string, error) {
	path := filepath.Join(repo, templatesDir, "objects.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		u, ok1 := kv.Key.(*ast.UnaryExpr)
		id, ok2 := kv.Value.(*ast.Ident)
		if !ok1 || !ok2 {
			return true
		}
		if cl, ok := u.X.(*ast.CompositeLit); ok {
			if sel, ok := cl.Type.(*ast.SelectorExpr); ok {
				out[sel.Sel.Name] = id.Name
			}
		}
		return true
	})
	return out, nil
}

// listVar locates a *List var: file, and offsets of the spec start and of
// the closing brace of its []string literal.
type listVar struct {
	File               string
	SpecStart, Closing int
	Names              []string
}

func findListVar(repo, name string) (*listVar, error) {
	files, err := filepath.Glob(filepath.Join(repo, templatesDir, "*.go"))
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		var found *listVar
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok || found != nil {
				return found == nil
			}
			for i, id := range vs.Names {
				if id.Name != name || i >= len(vs.Values) {
					continue
				}
				cl, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok {
					continue
				}
				rel, _ := filepath.Rel(repo, path)
				lv := &listVar{File: rel, SpecStart: fset.Position(vs.Pos()).Offset, Closing: fset.Position(cl.Rbrace).Offset}
				for _, e := range cl.Elts {
					if eid, ok := e.(*ast.Ident); ok {
						lv.Names = append(lv.Names, eid.Name)
					}
				}
				found = lv
			}
			return false
		})
		if found != nil {
			return found, nil
		}
	}
	return nil, nil
}

var nonIdent = regexp.MustCompile(`[^a-z0-9]+`)

// varName derives a template var name from the object, e.g.
// ServiceAccount/kube-ovn-controller -> kube_ovn_controller_<suffix>.
func varName(d Doc, suffix string, taken map[string]bool) string {
	name := d.Name
	if d.Kind == "CustomResourceDefinition" {
		name = strings.SplitN(name, ".", 2)[0]
	}
	base := strings.Trim(nonIdent.ReplaceAllString(strings.ToLower(templateExprRe.ReplaceAllString(name, "")), "_"), "_")
	if base == "" {
		base = strings.ToLower(d.Kind)
	}
	v := base + "_" + suffix
	for i := 2; taken[v]; i++ {
		v = fmt.Sprintf("%s_%s_%d", base, suffix, i)
	}
	taken[v] = true
	return v
}

var templateExprRe = regexp.MustCompile(`\{\{.*?\}\}`)

// kindSuffix is the most common var name suffix of existing vars of a kind
// (e.g. _deployment, _crd).
func kindSuffix(vars []*TemplateVar, kind string) string {
	v := votes{}
	for _, tv := range vars {
		if tv.Kind == kind {
			v.add(kind, tv.Name[strings.LastIndex(tv.Name, "_")+1:])
		}
	}
	if s := v.best()[kind]; s != "" {
		return s
	}
	return strings.ToLower(kind)
}

// stripBackticks removes backticks from upstream text: the templates are Go
// raw strings, and upstream uses backticks only for emphasis in descriptions
// and messages (the operator templates drop them). A backtick inside a
// template action is a Go template raw string and cannot be removed.
func stripBackticks(text string) (string, bool) {
	for _, m := range templateExprRe.FindAllString(text, -1) {
		if strings.Contains(m, "`") {
			return text, false
		}
	}
	return strings.ReplaceAll(text, "`", ""), true
}

// planNewObjects prepares the template vars for new upstream objects.
func planNewObjects(repo string, tr *Translator, added []Doc, vars []*TemplateVar) ([]*newObject, error) {
	lists, err := templateLists(repo)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, v := range vars {
		taken[v.Name] = true
	}
	var out []*newObject
	newKindFiles := map[string]string{}
	for _, d := range added {
		o := &newObject{Doc: d}
		out = append(out, o)
		text, ok := stripBackticks(d.Text)
		if !ok {
			o.Result = "not added: contains a Go template raw string (backtick inside {{ }}), add it manually"
			continue
		}
		// enclose in the upstream guards (innermost first), as the operator
		// templates do for e.g. {{- if include "kubeovn.renderDataPlane" . }}
		text = strings.TrimSuffix(text, "\n")
		for i := len(d.Guards) - 1; i >= 0; i-- {
			text = wrapGuard(text, d.Guards[i])
		}
		o.Text, _ = tr.Text(text)
		if d.Kind == "*" {
			o.Result = "not added: templated kind, add it manually"
			continue
		}
		if list, ok := lists[d.Kind]; ok {
			lv, err := findListVar(repo, list)
			if err != nil {
				return nil, err
			}
			if lv == nil {
				o.Result = fmt.Sprintf("not added: list var %s of kind %s not found", list, d.Kind)
				continue
			}
			o.File, o.List = lv.File, list
			o.Var = varName(d, kindSuffix(vars, d.Kind), taken)
			o.Result = fmt.Sprintf("added as `%s` in %s, registered in %s", o.Var, o.File, o.List)
			o.ok = true
			continue
		}
		ki, ok := builtinKinds[d.Kind]
		if !ok {
			o.Result = fmt.Sprintf("not added: %s is not a built-in kind the tool knows (custom resource?); "+
				"add it manually if Harvester needs it", d.Kind)
			continue
		}
		o.NewKind = true
		o.List = d.Kind + "List"
		if f, ok := newKindFiles[d.Kind]; ok {
			o.File = f
		} else {
			o.File = filepath.Join(templatesDir, ki.Resource+".go")
			newKindFiles[d.Kind] = o.File
		}
		o.Var = varName(d, ki.Resource, taken)
		o.Result = fmt.Sprintf("NEW KIND: added as `%s` in %s with generated Go code (objects.go, "+
			"render.InitialiseNewObject, RBAC marker): review the apply order", o.Var, o.File)
		if ki.MinKube != "" {
			o.Result += fmt.Sprintf(" and that Harvester's Kubernetes is >= %s", ki.MinKube)
		}
		o.ok = true
	}
	return out, nil
}

// applyNewObjects writes the planned objects into internal/templates and
// generates the code for new kinds.
func applyNewObjects(repo string, objs []*newObject) error {
	byList := map[string][]*newObject{}
	var order []string
	for _, o := range objs {
		if !o.ok {
			continue
		}
		if strings.Contains(o.Text, "`") {
			o.ok = false
			o.Result = "not added: contains a backtick"
			continue
		}
		if _, ok := byList[o.List]; !ok {
			order = append(order, o.List)
		}
		byList[o.List] = append(byList[o.List], o)
	}
	for _, list := range order {
		group := byList[list]
		if group[0].NewKind {
			if err := writeNewKindFile(repo, group); err != nil {
				return err
			}
			if err := addKindCode(repo, group[0].Doc.Kind, list); err != nil {
				return err
			}
			continue
		}
		lv, err := findListVar(repo, list)
		if err != nil {
			return err
		}
		path := filepath.Join(repo, lv.File)
		src, err := os.ReadFile(path) //nolint:gosec // local repo
		if err != nil {
			return err
		}
		var decls, names strings.Builder
		for _, o := range group {
			fmt.Fprintf(&decls, "\t%s = `%s`\n\n", o.Var, o.Text)
			fmt.Fprintf(&names, ", %s", o.Var)
		}
		// list first (later offset), then the vars before the list spec
		src = insertAt(src, lv.Closing, names.String())
		src = insertAt(src, lv.SpecStart, strings.TrimPrefix(decls.String(), "\t")+"\t")
		if err := writeGo(path, src); err != nil {
			return err
		}
	}
	return nil
}

func insertAt(src []byte, off int, text string) []byte {
	return append(src[:off:off], append([]byte(text), src[off:]...)...)
}

func writeGo(path string, src []byte) error {
	out, err := format.Source(src)
	if err != nil {
		return fmt.Errorf("formatting %s: %w", path, err)
	}
	return os.WriteFile(path, out, 0o644) //nolint:gosec // local repo
}

func writeNewKindFile(repo string, group []*newObject) error {
	path := filepath.Join(repo, group[0].File)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", group[0].File)
	}
	var b strings.Builder
	b.WriteString("package templates\n\nvar (\n")
	names := make([]string, 0, len(group))
	for _, o := range group {
		fmt.Fprintf(&b, "\t%s = `%s`\n", o.Var, o.Text)
		names = append(names, o.Var)
	}
	fmt.Fprintf(&b, "\t%s = []string{%s}\n)\n", group[0].List, strings.Join(names, ", "))
	return writeGo(path, []byte(b.String()))
}

// addKindCode registers a new built-in kind with the operator.
func addKindCode(repo, kind, list string) error {
	ki := builtinKinds[kind]
	typ := ki.Alias + "." + kind
	// internal/templates/objects.go: OrderedObjectList entry
	if err := editGo(filepath.Join(repo, templatesDir, "objects.go"), ki, func(fset *token.FileSet, f *ast.File) (int, string) {
		off := -1
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if ok && len(vs.Names) == 1 && vs.Names[0].Name == "OrderedObjectList" && len(vs.Values) == 1 {
				if cl, ok := vs.Values[0].(*ast.CompositeLit); ok {
					off = fset.Position(cl.Rbrace).Offset
				}
			}
			return off < 0
		})
		return off, fmt.Sprintf("\t&%s{}: %s,\n", typ, list)
	}); err != nil {
		return err
	}
	// internal/render/render.go: InitialiseNewObject case
	if err := editGo(filepath.Join(repo, "internal/render/render.go"), ki, func(fset *token.FileSet, f *ast.File) (int, string) {
		off := -1
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "InitialiseNewObject" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if ts, ok := n.(*ast.TypeSwitchStmt); ok {
					off = fset.Position(ts.Body.Rbrace).Offset
				}
				return off < 0
			})
		}
		return off, fmt.Sprintf("\tcase *%s:\n\t\treturn &%s{}\n\t", typ, typ)
	}); err != nil {
		return err
	}
	// RBAC marker
	path := filepath.Join(repo, "internal/controller/configuration_controller.go")
	src, err := os.ReadFile(path) //nolint:gosec // local repo
	if err != nil {
		return err
	}
	group := ki.Group
	if group == "" {
		group = `""`
	}
	marker := fmt.Sprintf("// +kubebuilder:rbac:groups=%s,resources=%s,verbs=get;list;watch;create;update;patch;delete", group, ki.Resource)
	if strings.Contains(string(src), "resources="+ki.Resource+",") {
		return nil
	}
	lines := strings.Split(string(src), "\n")
	last := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "// +kubebuilder:rbac:") {
			last = i
		}
	}
	if last < 0 {
		return fmt.Errorf("no RBAC markers found in %s", path)
	}
	lines = append(lines[:last+1], append([]string{marker}, lines[last+1:]...)...)
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644) //nolint:gosec // local repo
}

// editGo inserts text at the offset returned by locate and makes sure the
// kind's package is imported.
func editGo(path string, ki kindInfo, locate func(*token.FileSet, *ast.File) (int, string)) error {
	src, err := os.ReadFile(path) //nolint:gosec // local repo
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return err
	}
	off, text := locate(fset, f)
	if off < 0 {
		return fmt.Errorf("insertion point not found in %s", path)
	}
	imported := false
	for _, im := range f.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == ki.Import {
			imported = true
		}
	}
	src = insertAt(src, off, text)
	if !imported {
		if f.Imports == nil {
			return fmt.Errorf("%s has no imports to extend", path)
		}
		last := f.Imports[len(f.Imports)-1]
		src = insertAt(src, fset.Position(last.End()).Offset, fmt.Sprintf("\n\t%s %q", ki.Alias, ki.Import))
	}
	return writeGo(path, src)
}
