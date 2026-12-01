package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
)

// helmBuiltinRe matches Helm's built-in objects (.Capabilities, .Release, ...),
// which internal/render does not provide.
var helmBuiltinRe = regexp.MustCompile(`(?:^|[^\w.$])\$?\.(Capabilities|Release|Chart|Files|Template)\b`)

// templateFuncs mirrors the functions internal/render registers for templates.
func templateFuncs() template.FuncMap {
	f := sprig.TxtFuncMap()
	f["lookup"] = func(string, string, string, string) (map[string]interface{}, error) { return nil, nil }
	f["include"] = func(string, map[string]interface{}) interface{} { return nil }
	f["toYaml"] = func(interface{}) string { return "" }
	return f
}

// merge3 performs a line based 3-way merge with `git merge-file`.
// ours is the operator template, base/theirs are the translated upstream docs
// of the old and new version. It returns the merged text and the number of
// conflicts (conflict markers are left in the text). When git reports
// conflicts, mergeLoose is tried as well and used if it leaves fewer; note
// then describes what it did.
func merge3(ours, base, theirs string) (merged string, conflicts int, note string, err error) {
	dir, err := os.MkdirTemp("", "kubeovn-bump-merge-")
	if err != nil {
		return "", 0, "", err
	}
	defer os.RemoveAll(dir)

	// keep the leading/trailing newline layout of the operator template
	lead := strings.HasPrefix(ours, "\n")
	trail := strings.HasSuffix(ours, "\n")
	files := map[string]string{
		"ours":   ensureNL(strings.TrimPrefix(ours, "\n")),
		"base":   ensureNL(base),
		"theirs": ensureNL(theirs),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return "", 0, "", err
		}
	}
	cmd := exec.Command("git", "merge-file", "-p", //nolint:gosec // developer tool: local repo paths and validated release tags only
		"-L", "operator (current)", "-L", "upstream (from)", "-L", "upstream (to)",
		filepath.Join(dir, "ours"), filepath.Join(dir, "base"), filepath.Join(dir, "theirs"))
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() < 0 || ee.ExitCode() > 127 {
			return "", 0, "", fmt.Errorf("git merge-file: %w", err)
		}
		conflicts = ee.ExitCode()
	}
	merged = string(out)
	if conflicts > 0 {
		lines, c, resolved := mergeLoose(splitLines(files["ours"]), splitLines(files["base"]), splitLines(files["theirs"]))
		if c < conflicts {
			note = fmt.Sprintf("git merge-file left %d conflict(s); merged ignoring indentation differences "+
				"(upstream lines re-indented to the operator layout)", conflicts)
			if resolved > 0 {
				note += fmt.Sprintf(" and auto-resolved %d place(s) where the operator had removed lines next to "+
					"an upstream insertion", resolved)
			}
			note += ": review carefully"
			merged, conflicts = strings.Join(lines, "\n")+"\n", c
		}
	}
	if !trail {
		merged = strings.TrimSuffix(merged, "\n")
	}
	if lead {
		merged = "\n" + merged
	}
	return merged, conflicts, note, nil
}

func ensureNL(s string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

// Problem is a reference in a template that does not resolve.
type Problem struct {
	File, Var, Ref, Hint string
}

// validate checks that every .Values reference and include in the operator
// templates resolves to a ConfigurationSpec path or a generateIncludeValues key.
func validate(repo string, op *operatorPaths, incl map[string]bool) ([]Problem, error) {
	vars, err := loadTemplateVars(repo)
	if err != nil {
		return nil, err
	}
	var probs []Problem
	seen := map[string]bool{}
	add := func(p Problem) {
		k := p.File + p.Var + p.Ref
		if !seen[k] {
			seen[k] = true
			probs = append(probs, p)
		}
	}
	funcs := templateFuncs()
	for _, v := range vars {
		for _, m := range valuesRefRe.FindAllStringSubmatch(v.Text, -1) {
			if !op.Has(m[1]) {
				add(Problem{File: v.File, Var: v.Name, Ref: ".Values." + m[1], Hint: suggest(op, m[1])})
			}
		}
		for _, m := range indexRefRe.FindAllStringSubmatch(v.Text, -1) {
			var segs []string
			for _, q := range quotedRe.FindAllStringSubmatch(m[2], -1) {
				segs = append(segs, q[1])
			}
			if p := strings.Join(segs, "."); !op.Has(p) {
				add(Problem{File: v.File, Var: v.Name, Ref: strings.TrimSpace(m[0]), Hint: suggest(op, p)})
			}
		}
		for _, m := range helmBuiltinRe.FindAllStringSubmatch(v.Text, -1) {
			add(Problem{File: v.File, Var: v.Name, Ref: "." + m[1],
				Hint: "Helm built-in object, internal/render only provides .Values: remove or replace it " +
					"(e.g. a Kubernetes version gate on .Capabilities)"})
		}
		for _, m := range includeRefRe.FindAllStringSubmatch(v.Text, -1) {
			parts := strings.SplitN(m[1], ".", 3)
			if len(parts) < 2 || parts[0] != "kubeovn" || !incl[parts[1]] {
				add(Problem{File: v.File, Var: v.Name, Ref: `include "` + m[1] + `"`,
					Hint: "not provided by generateIncludeValues in internal/render/render.go"})
			}
		}
		// internal/render uses template.Must: a template that does not parse
		// (e.g. an undefined $variable or function) panics the operator
		if _, err := template.New(v.Name).Funcs(funcs).Parse(v.Text); err != nil {
			add(Problem{File: v.File, Var: v.Name, Ref: "template does not parse", Hint: strings.ReplaceAll(err.Error(), "|", `\|`)})
		}
		if strings.Contains(v.Text, "<<<<<<< ") || strings.Contains(v.Text, ">>>>>>> ") {
			add(Problem{File: v.File, Var: v.Name, Ref: "merge conflict markers", Hint: "resolve the conflict"})
		}
	}
	sort.Slice(probs, func(i, j int) bool {
		return probs[i].File+probs[i].Var+probs[i].Ref < probs[j].File+probs[j].Var+probs[j].Ref
	})
	return probs, nil
}

func suggest(op *operatorPaths, ref string) string {
	parts := strings.Split(ref, ".")
	// longest valid prefix
	valid := ""
	for i := len(parts) - 1; i > 0; i-- {
		if p := strings.Join(parts[:i], "."); op.Has(p) {
			valid = p
			break
		}
	}
	var cands []string
	for p := range op.paths {
		if norm(lastSeg(p)) == norm(lastSeg(ref)) {
			cands = append(cands, p)
		}
	}
	sort.Strings(cands)
	switch {
	case len(cands) > 0:
		return "did you mean ." + strings.Join(cands, " / .") + "?"
	case valid != "":
		return fmt.Sprintf("`%s` exists but has no field `%s`", valid, strings.Join(parts[len(strings.Split(valid, ".")):], "."))
	default:
		return "no such field in ConfigurationSpec (new upstream value? add it to api/v1)"
	}
}
