package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const upstreamFile = `{{- if include "kubeovn.renderDataPlane" . }}
kind: ClusterRole
apiVersion: rbac.authorization.k8s.io/v1
metadata:
  name: system:ovn
rules:
  - verbs: [get]
{{- if .Values.func.ENABLE_OVN_IPSEC }}
---
kind: Role
apiVersion: rbac.authorization.k8s.io/v1
metadata:
  name: ipsec
{{- end }}
{{- end }}
---
kind: {{ ternary "StatefulSet" "Deployment" (index .Values "ovn-central" "hcp" "enabled") }}
metadata:
  name: ovn-central
`

func TestSplitDocs(t *testing.T) {
	docs := splitDocs("ovn-CR.yaml", upstreamFile)
	if len(docs) != 3 {
		t.Fatalf("expected 3 docs, got %d", len(docs))
	}
	want := []struct {
		key    string
		guards []string
		first  string
	}{
		{"ClusterRole/system:ovn", nil, "kind: ClusterRole"},
		{"Role/ipsec", []string{`{{- if include "kubeovn.renderDataPlane" . }}`, `{{- if .Values.func.ENABLE_OVN_IPSEC }}`}, "kind: Role"},
		{"*/ovn-central", nil, "kind: {{ ternary"},
	}
	for i, w := range want {
		d := docs[i]
		if d.Key() != w.key {
			t.Errorf("doc %d: key %q, want %q", i, d.Key(), w.key)
		}
		if !strings.HasPrefix(d.Text, w.first) {
			t.Errorf("doc %d: text starts with %q", i, firstLine(d.Text))
		}
		if strings.Contains(d.Text, "{{- end }}") {
			t.Errorf("doc %d: unbalanced end not trimmed:\n%s", i, d.Text)
		}
	}
	// the first doc's wrapper starts on its first line, so it is in effect for the doc
	if g := docs[0].Guards; len(g) != 1 || !strings.Contains(g[0], "renderDataPlane") {
		t.Errorf("doc 0 guards = %v", g)
	}
	if !reflect.DeepEqual(docs[1].Guards, want[1].guards) {
		t.Errorf("doc 1 guards = %v", docs[1].Guards)
	}
}

func testTranslator() *Translator {
	op := &operatorPaths{paths: map[string]fieldInfo{}}
	for _, p := range []string{"components", "components.enableOVNIPSec", "components.lsCtSkipOstLportIPS",
		"components.hardwareOffload", "ovnCentral", "ovnCentral.hcp", "ovnCentral.hcp.enabled",
		"ovnCentral.hcp.replicas", "kubeOvnMonitor", "kubeOvnMonitor.requests", "dpdkImageTag", "namespace"} {
		op.paths[p] = fieldInfo{}
	}
	return newTranslator(map[string]string{"image.pullPolicy": "imagePullPolicy"}, op)
}

func TestTranslatorLearnAndTranslate(t *testing.T) {
	tr := testTranslator()
	v := votes{}
	upstream := "a: 1\n  - --ls-ct={{ .Values.func.LS_CT_SKIP_DST_LPORT_IPS }}\n  - --hw={{ .Values.func.HW_OFFLOAD }}\nz: 1\n"
	// the operator reorders the args; learning must still pair them
	operator := "a: 1\n  - --hw={{ .Values.components.hardwareOffload }}\n  - --ls-ct={{ .Values.components.lsCtSkipOstLportIPS }}\nz: 1\n"
	tr.learn(v, upstream, operator)
	tr.finishLearning(v)

	cases := map[string]string{
		"func.LS_CT_SKIP_DST_LPORT_IPS": "components.lsCtSkipOstLportIPS", // learned
		"func.ENABLE_OVN_IPSEC":         "components.enableOVNIPSec",      // section learned func->components
		"DPDK_IMAGE_TAG":                "dpdkImageTag",                   // top-level convention
		"ovn-central.hcp.enabled":       "ovnCentral.hcp.enabled",         // per segment
		"image.pullPolicy":              "imagePullPolicy",                // override
		"namespace":                     "namespace",
	}
	for up, want := range cases {
		if got, _, ok := tr.Path(up); !ok || got != want {
			t.Errorf("Path(%q) = %q, %v; want %q", up, got, ok, want)
		}
	}
	// new upstream values must stay unknown instead of matching an unrelated field
	for _, up := range []string{"kube-ovn-monitor.replicas", "func.ENABLE_SOMETHING_NEW"} {
		if got, _, ok := tr.Path(up); ok {
			t.Errorf("Path(%q) = %q, want no match", up, got)
		}
	}

	out, unknown := tr.Text(`{{ if .Values.func.ENABLE_OVN_IPSEC }}{{ index .Values "ovn-central" "hcp" "enabled" }}{{ .Values.func.NEW_FLAG }}`)
	want := `{{ if .Values.components.enableOVNIPSec }}{{ index .Values "ovnCentral" "hcp" "enabled" }}{{ .Values.func.NEW_FLAG }}`
	if out != want {
		t.Errorf("Text() = %s\nwant      %s", out, want)
	}
	if !reflect.DeepEqual(unknown, []string{"func.NEW_FLAG"}) {
		t.Errorf("unknown = %v", unknown)
	}
}

func TestMerge3KeepsOperatorChanges(t *testing.T) {
	base := "kind: DaemonSet\ncaps:\n  - NET_RAW\n  - SYS_ADMIN\nenv:\n  - A\n"
	theirs := "kind: DaemonSet\ncaps:\n  - NET_RAW\nenv:\n  - A\n"
	ours := "kind: DaemonSet\ncaps:\n  - NET_RAW\n  - SYS_ADMIN\nenv:\n  - A\n  - HARVESTER_ONLY" // no trailing newline
	got, conflicts, _, err := merge3(ours, base, theirs)
	if err != nil || conflicts != 0 {
		t.Fatalf("merge3: %v, conflicts %d", err, conflicts)
	}
	want := "kind: DaemonSet\ncaps:\n  - NET_RAW\nenv:\n  - A\n  - HARVESTER_ONLY"
	if got != want {
		t.Errorf("merged:\n%q\nwant\n%q", got, want)
	}

	// both sides changed the same line -> conflict
	_, conflicts, _, err = merge3("x: ours\n", "x: base\n", "x: theirs\n")
	if err != nil || conflicts != 1 {
		t.Errorf("expected 1 conflict, got %d (%v)", conflicts, err)
	}
}

func TestGuards(t *testing.T) {
	g := `{{- if include "kubeovn.renderDataPlane" . }}`
	text := "kind: Deployment\nmetadata:\n  name: x"
	wrapped := wrapGuard(text, g)
	if want := "\n" + g + "\nkind: Deployment\nmetadata:\n  name: x\n{{- end }}"; wrapped != want {
		t.Errorf("wrapGuard = %q", wrapped)
	}
	if hasGuard(text, g) || !hasGuard(wrapped, g) {
		t.Error("hasGuard mismatch")
	}
}

func TestDiffLines(t *testing.T) {
	a := []string{"a", "b", "c", "d"}
	b := []string{"a", "x", "c", "d", "e"}
	ops := make([]int, 0, 4)
	for _, h := range diffLines(a, b) {
		ops = append(ops, h.op)
	}
	if !reflect.DeepEqual(ops, []int{opEqual, opReplace, opEqual, opReplace}) {
		t.Errorf("ops = %v", ops)
	}
}

func TestMergeLooseIndentation(t *testing.T) {
	// operator is indented 2 spaces less than upstream; upstream adds a rule
	base := splitLines("webhooks:\n  - name: a\n    rules:\n      - ops: [CREATE]\n        resources: [pods]\n    clientConfig: {}\n")
	ours := splitLines("webhooks:\n- name: a\n  rules:\n    - ops: [CREATE]\n      resources: [pods]\n  clientConfig: {}\n  caBundle: harvester\n")
	theirs := splitLines("webhooks:\n  - name: a\n    rules:\n      - ops: [CREATE]\n        resources: [pods]\n      - ops: [CREATE]\n        resources: [services]\n    clientConfig: {}\n")
	got, conflicts, _ := mergeLoose(ours, base, theirs)
	want := "webhooks:\n- name: a\n  rules:\n    - ops: [CREATE]\n      resources: [pods]\n    - ops: [CREATE]\n      resources: [services]\n  clientConfig: {}\n  caBundle: harvester"
	if conflicts != 0 || strings.Join(got, "\n") != want {
		t.Errorf("conflicts %d, got:\n%s\nwant:\n%s", conflicts, strings.Join(got, "\n"), want)
	}
}

func TestMergeLooseDeleteInsert(t *testing.T) {
	base := splitLines("env:\n  - A\n{{- with .Values.extraEnv }}\n  {{- toYaml . }}\n{{- end }}\nmounts:\n")
	ours := splitLines("env:\n  - A\nmounts:\n") // operator removed the extraEnv block
	theirs := splitLines("env:\n  - A\n  - POD_NAMESPACE\n{{- with .Values.extraEnv }}\n  {{- toYaml . }}\n{{- end }}\nmounts:\n")
	got, conflicts, resolved := mergeLoose(ours, base, theirs)
	if conflicts != 0 || resolved != 1 || strings.Join(got, "\n") != "env:\n  - A\n  - POD_NAMESPACE\nmounts:" {
		t.Errorf("conflicts %d resolved %d, got:\n%s", conflicts, resolved, strings.Join(got, "\n"))
	}

	// insertion inside the block the operator removed stays a conflict
	theirs = splitLines("env:\n  - A\n{{- with .Values.extraEnv }}\n  - NEW\n  {{- toYaml . }}\n{{- end }}\nmounts:\n")
	if _, conflicts, _ := mergeLoose(ours, base, theirs); conflicts != 1 {
		t.Errorf("expected a conflict for an insertion inside a removed block, got %d", conflicts)
	}
}

func TestHelperDiffOnlyUsedDefines(t *testing.T) {
	from := `{{- define "kubeovn.used" -}}a{{ include "kubeovn.nested" . }}{{- end -}}
{{- define "kubeovn.nested" -}}n1{{- end -}}
{{- define "kubeovn.unused" -}}u1{{- end -}}
`
	to := strings.NewReplacer("n1", "n2", "u1", "u2").Replace(from)
	docs := map[string]Doc{"x": {Text: `value: {{ include "kubeovn.used" . }}`}}
	d := helperDiff(from, to, docs)
	if !strings.Contains(d, `"kubeovn.nested"`) || strings.Contains(d, "unused") {
		t.Errorf("helperDiff:\n%s", d)
	}
}

func TestNames(t *testing.T) {
	casing := map[string]string{"GW": "Gw"}
	cases := []struct{ seg, json, gn string }{
		{"ENABLE_RECOMPUTE", "enableRecompute", "EnableRecompute"},
		{"INSTALL_CNI_PLUGINS", "installCNIPlugins", "InstallCNIPlugins"},
		{"ENABLE_GW_NFTABLE_LB_SVC", "enableGwNftableLBSVC", "EnableGwNftableLBSVC"},
		{"certManager", "certManager", "CertManager"},
		{"ipsec", "ipsec", "IPSec"},
		{"kube-ovn-monitor", "kubeOVNMonitor", "KubeOVNMonitor"},
	}
	for _, c := range cases {
		if got := jsonName(c.seg, casing); got != c.json {
			t.Errorf("jsonName(%s) = %s, want %s", c.seg, got, c.json)
		}
		if got := goName(c.seg, casing); got != c.gn {
			t.Errorf("goName(%s) = %s, want %s", c.seg, got, c.gn)
		}
	}
}

func scaffoldOperator() *operatorPaths {
	op := &operatorPaths{paths: map[string]fieldInfo{}, types: map[string][]string{
		"ComponentSpec": {"enableLB"}, "ResourceSpec": {"limits", "requests"},
	}, typeUse: map[string]int{"ComponentSpec": 1, "ResourceSpec": 2}}
	op.paths["components"] = fieldInfo{TypeName: "ComponentSpec"}
	op.paths["components.enableLB"] = fieldInfo{Leaf: true}
	op.paths["kubeOvnMonitor"] = fieldInfo{TypeName: "ResourceSpec"}
	op.paths["ovnIPSecKeysDir"] = fieldInfo{Leaf: true}
	return op
}

func TestPlanScaffold(t *testing.T) {
	op := scaffoldOperator()
	tr := newTranslator(nil, op)
	tr.learned = map[string]string{"func.ENABLE_LB": "components.enableLB"}
	tr.sections = map[string]string{"func": "components"}
	values := map[string]interface{}{
		"func":              map[string]interface{}{"ENABLE_RECOMPUTE": false},
		"OVN_IPSEC_KEY_DIR": "/etc/keys",
		"kube-ovn-monitor":  map[string]interface{}{"replicas": float64(1)},
		"ipsec": map[string]interface{}{
			"priority":    float64(-5),
			"certManager": map[string]interface{}{"enabled": false, "issuerName": "kube-ovn"},
			"resources": map[string]interface{}{
				"limits":   map[string]interface{}{"cpu": "1000m"},
				"requests": map[string]interface{}{"cpu": "10m"},
			},
		},
	}
	p := planScaffold(tr, op, values, []string{"func.ENABLE_RECOMPUTE", "ipsec.certManager.enabled",
		"kube-ovn-monitor.replicas", "OVN_IPSEC_KEY_DIR", "missing.VALUE"})

	want := map[string]string{
		"func.ENABLE_RECOMPUTE":      "components.enableRecompute",
		"ipsec.certManager.enabled":  "ipsec.certManager.enabled",
		"ipsec.resources.limits.cpu": "ipsec.resources.limits.cpu",
		"OVN_IPSEC_KEY_DIR":          "ovnIPSecKeysDir", // similar existing field, not a new one
	}
	for up, opPath := range want {
		if p.mapped[up] != opPath {
			t.Errorf("mapped[%s] = %q, want %q", up, p.mapped[up], opPath)
		}
	}
	types := map[string]bool{}
	for _, nt := range p.Types {
		types[nt.Name] = true
	}
	if !types["IPSecSpec"] || !types["IPSecCertManagerSpec"] {
		t.Errorf("types = %v", types)
	}
	for _, nt := range p.Types {
		for _, f := range nt.Fields {
			if f.JSONName == "resources" && (f.GoType != "ResourceSpec" || !f.Reused) {
				t.Errorf("resources should reuse ResourceSpec, got %s", f.GoType)
			}
		}
	}
	skipped := map[string]string{}
	for _, s := range p.Skipped {
		skipped[s.UpPath] = s.Reason
	}
	if !strings.Contains(skipped["kube-ovn-monitor.replicas"], "share") {
		t.Errorf("shared ResourceSpec must not be extended: %v", skipped)
	}
	if _, ok := skipped["missing"]; !ok {
		t.Errorf("value missing from values.yaml must be skipped: %v", skipped)
	}

	src := rewriteRefs(`{{ .Values.func.ENABLE_RECOMPUTE }} {{ index .Values "ipsec" "certManager" "enabled" }}`, p.mapped)
	if src != `{{ .Values.components.enableRecompute }} {{ index .Values "ipsec" "certManager" "enabled" }}` {
		t.Errorf("rewriteRefs = %s", src)
	}
}

const chartValues = `image:
  tag: x
configurationSpec:
  components:
    enableLB: true
    # comment of zeta
    zeta: 1
  networking:
    netStack: ipv4
`

func TestLineDocChanges(t *testing.T) {
	d := newLineDoc(chartValues)
	root := []string{"configurationSpec"}
	if err := d.insertChild(append(root, "components"), "enableRecompute", func(ind string) []string {
		return renderYAML(ind, "enableRecompute", false)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ensure(append(root, "ipsec")); err != nil {
		t.Fatal(err)
	}
	_ = d.insertChild(append(root, "ipsec"), "certManager", func(ind string) []string {
		return renderYAML(ind, "certManager", map[string]interface{}{"enabled": false, "issuerName": "kube-ovn"})
	})
	if got := d.setYAMLValue(append(root, "networking", "netStack"), "ipv4", "dual_stack", false); !strings.HasPrefix(got, "updated") {
		t.Errorf("setYAMLValue: %s", got)
	}
	if got := d.setYAMLValue(append(root, "components", "enableLB"), "false", false, false); !strings.HasPrefix(got, "kept") {
		t.Errorf("setYAMLValue must keep values that differ from the old default: %s", got)
	}
	d.remove(append(root, "components", "zeta"))
	want := `image:
  tag: x
configurationSpec:
  components:
    enableLB: true
    enableRecompute: false
  ipsec:
    certManager:
      enabled: false
      issuerName: kube-ovn
  networking:
    netStack: dual_stack
`
	if d.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", d.String(), want)
	}
}

func TestTemplateRendering(t *testing.T) {
	d := newLineDoc("spec:\n  dpdkImageTag: {{.Values.configurationSpec.dpdkImageTag | default \"v1.16.0-dpdk\" | quote}}\n")
	if got := d.setTemplateDefault([]string{"spec", "dpdkImageTag"}, "v1.17.0-dpdk", "v1.17.1-dpdk", true); !strings.HasPrefix(got, "updated") {
		t.Errorf("forced default update: %s", got)
	}
	if !strings.Contains(d.String(), `default "v1.17.1-dpdk" | quote`) {
		t.Errorf("got %s", d.String())
	}
	lines := renderTemplate("  ", "ipsec", "ipsec", map[string]interface{}{"priority": int64(-5), "enabled": false, "name": "x"})
	want := []string{
		"  ipsec:",
		"    enabled: {{ .Values.configurationSpec.ipsec.enabled }}",
		`    name: {{ .Values.configurationSpec.ipsec.name | default "x" | quote }}`,
		"    priority: {{ .Values.configurationSpec.ipsec.priority | default -5 }}",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Errorf("renderTemplate:\n%s", strings.Join(lines, "\n"))
	}
}

func TestSplitDocsHeaderComment(t *testing.T) {
	file := `{{- /*
header
*/}}
{{- if include "kubeovn.renderDataPlane" . }}
kind: ServiceAccount
metadata:
  name: a
---
kind: ServiceAccount
metadata:
  name: b
{{- end }}
`
	docs := splitDocs("sa.yaml", file)
	if len(docs) != 2 {
		t.Fatalf("docs = %d", len(docs))
	}
	for _, d := range docs {
		if strings.Contains(d.Text, "{{") || len(d.Guards) != 1 {
			t.Errorf("%s: text %q guards %v", d.Key(), d.Text, d.Guards)
		}
	}
}

func TestStripBackticksAndBuiltins(t *testing.T) {
	if got, ok := stripBackticks("description: merged with `labelSelector`\n"); !ok || got != "description: merged with labelSelector\n" {
		t.Errorf("stripBackticks = %q %v", got, ok)
	}
	if _, ok := stripBackticks("value: {{ `raw` }}\n"); ok {
		t.Error("backtick inside a template action must not be stripped")
	}
	for text, want := range map[string]bool{
		`{{ if semverCompare ">=1.30-0" .Capabilities.KubeVersion.Version }}`: true,
		`chart: {{ .Chart.Name }}`:              true,
		`{{ $.Release.Name }}`:                  true,
		`{{ .Values.Chart.Name }}`:              false,
		`{{ .Values.networking.Capabilities }}`: false,
	} {
		if got := helmBuiltinRe.MatchString(text); got != want {
			t.Errorf("helmBuiltinRe(%s) = %v, want %v", text, got, want)
		}
	}
}

func TestVarName(t *testing.T) {
	taken := map[string]bool{"kube_ovn_controller_rolebinding": true}
	if got := varName(Doc{Kind: "RoleBinding", Name: "kube-ovn-controller"}, "rolebinding", taken); got != "kube_ovn_controller_rolebinding_2" {
		t.Errorf("varName = %s", got)
	}
	if got := varName(Doc{Kind: "CustomResourceDefinition", Name: "router-lb-rules.kubeovn.io"}, "crd", taken); got != "router_lb_rules_crd" {
		t.Errorf("varName = %s", got)
	}
	if got := varName(Doc{Kind: "ClusterRole", Name: "system:kube-ovn-app"}, "clusterrole", taken); got != "system_kube_ovn_app_clusterrole" {
		t.Errorf("varName = %s", got)
	}
}

func TestApplyNewObjects(t *testing.T) {
	repo := t.TempDir()
	files := map[string]string{
		"internal/templates/objects.go": `package templates

import (
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var OrderedObjectList = map[client.Object][]string{
	&rbacv1.Role{}: RoleList,
}
`,
		"internal/templates/roles.go": "package templates\n\nvar (\n\ta_role = `kind: Role\nmetadata:\n  name: a`\n\tRoleList = []string{a_role}\n)\n",
		"internal/render/render.go": `package render

import (
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func InitialiseNewObject(object client.Object) client.Object {
	switch object.(type) {
	case *rbacv1.Role:
		return &rbacv1.Role{}
	}
	return nil
}
`,
		"internal/controller/configuration_controller.go": "package controller\n\n// +kubebuilder:rbac:groups=kubeovn.io,resources='*',verbs=get\n\nfunc x() {}\n",
	}
	for p, c := range files {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(repo, p)), 0o755)
		if err := os.WriteFile(filepath.Join(repo, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	vars, err := loadTemplateVars(repo)
	if err != nil {
		t.Fatal(err)
	}
	tr := newTranslator(nil, &operatorPaths{paths: map[string]fieldInfo{}})
	added := []Doc{
		{Kind: "Role", Name: "b", Text: "kind: Role\nmetadata:\n  name: b\n", Guards: []string{`{{- if include "kubeovn.renderDataPlane" . }}`}},
		{Kind: "NetworkPolicy", Name: "np", Text: "kind: NetworkPolicy\nmetadata:\n  name: np\n"},
		{Kind: "Certificate", Name: "c", Text: "kind: Certificate\nmetadata:\n  name: c\n"},
	}
	objs, err := planNewObjects(repo, tr, added, vars)
	if err != nil {
		t.Fatal(err)
	}
	if !objs[0].ok || objs[0].NewKind || !objs[1].ok || !objs[1].NewKind || objs[2].ok {
		t.Fatalf("unexpected plan: %+v %+v %+v", objs[0], objs[1], objs[2])
	}
	if err := applyNewObjects(repo, objs); err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(repo, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if r := read("internal/templates/roles.go"); !strings.Contains(r, "RoleList = []string{a_role, b_role}") ||
		!strings.Contains(r, "b_role = `\n{{- if include \"kubeovn.renderDataPlane\" . }}\nkind: Role") {
		t.Errorf("roles.go:\n%s", r)
	}
	if r := read("internal/templates/networkpolicies.go"); !strings.Contains(r, "NetworkPolicyList = []string{np_networkpolicies}") {
		t.Errorf("networkpolicies.go:\n%s", r)
	}
	if r := read("internal/templates/objects.go"); !strings.Contains(r, "&networkingv1.NetworkPolicy{}: NetworkPolicyList") ||
		!strings.Contains(r, `networkingv1 "k8s.io/api/networking/v1"`) {
		t.Errorf("objects.go:\n%s", r)
	}
	if r := read("internal/render/render.go"); !strings.Contains(r, "case *networkingv1.NetworkPolicy:\n\t\treturn &networkingv1.NetworkPolicy{}") {
		t.Errorf("render.go:\n%s", r)
	}
	if r := read("internal/controller/configuration_controller.go"); !strings.Contains(r, "groups=networking.k8s.io,resources=networkpolicies,") {
		t.Errorf("controller:\n%s", r)
	}
	// generated Go must parse
	for _, p := range []string{"internal/templates/roles.go", "internal/templates/networkpolicies.go", "internal/templates/objects.go", "internal/render/render.go"} {
		if _, err := parser.ParseFile(token.NewFileSet(), p, read(p), 0); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
