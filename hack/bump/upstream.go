package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

const upstreamRepo = "https://github.com/kubeovn/kube-ovn"

var tagRe = regexp.MustCompile(`^v\d+\.\d+\.\d+([-.][0-9A-Za-z.-]+)?$`)

// fetchRepo returns a sparse checkout of the upstream repository at tag that
// contains the given chart paths, cloning or extending it in cacheDir if needed.
func fetchRepo(cacheDir, tag string, chartPaths []string) (string, error) {
	if !tagRe.MatchString(tag) {
		return "", fmt.Errorf("invalid tag %q", tag)
	}
	dir := filepath.Join(cacheDir, tag)
	run := func(args ...string) error {
		cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // developer tool: validated release tags only
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(args, " "), err)
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return "", err
		}
		if err := run("git", "-c", "advice.detachedHead=false", "clone", "-q", "--depth", "1", "--branch", tag,
			"--filter=blob:none", "--sparse", upstreamRepo, dir); err != nil {
			return "", err
		}
	}
	// make sure every chart path is part of the sparse checkout
	missing := false
	for _, p := range chartPaths {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			missing = true
		}
	}
	if missing {
		args := append([]string{"git", "-C", dir, "sparse-checkout", "add"}, chartPaths...)
		if err := run(args...); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// Doc is a single YAML document from an upstream template file.
type Doc struct {
	Source string // source name from config.yaml, e.g. kube-ovn
	File   string // path relative to the chart, e.g. templates/ovsovn-ds.yaml
	Kind   string
	Name   string
	Text   string // trimmed document text, always ends with "\n"
	// Guards are the template blocks enclosing the document in its file,
	// e.g. `{{- if include "kubeovn.renderDataPlane" . }}`.
	Guards []string
}

func (d Doc) Key() string { return d.Kind + "/" + d.Name }

var (
	kindRe     = regexp.MustCompile(`^kind:\s*(.+?)\s*$`)
	nameRe     = regexp.MustCompile(`^  name:\s*(.+?)\s*$`)
	sepRe      = regexp.MustCompile(`^---\s*$`)
	directRe   = regexp.MustCompile(`^\s*\{\{-?\s*(if|range|with|define|block|else|end)\b.*\}\}\s*$`)
	openDirect = map[string]bool{"if": true, "range": true, "with": true, "define": true, "block": true}
)

// loadDocs splits every template file below the given chart directories into
// documents.
func loadDocs(source, chart string, dirs []string) (map[string]Doc, []string, error) {
	docs := map[string]Doc{}
	var dups []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(chart, dir), func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // developer tool: files of the upstream checkout
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(chart, p)
			for _, d := range splitDocs(rel, normalizeNL(string(b))) {
				d.Source = source
				if _, ok := docs[d.Key()]; ok {
					dups = append(dups, d.Key())
					continue
				}
				docs[d.Key()] = d
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return docs, dups, nil
}

func splitDocs(file, content string) []Doc {
	lines := strings.Split(content, "\n")
	// guardsAt[i] is the stack of open template blocks in effect before line i
	guardsAt := make([][]string, len(lines)+1)
	var stack []string
	for i, l := range lines {
		guardsAt[i] = append([]string(nil), stack...)
		if m := directRe.FindStringSubmatch(l); m != nil {
			switch {
			case openDirect[m[1]]:
				stack = append(stack, strings.TrimSpace(l))
			case m[1] == "end" && len(stack) > 0:
				stack = stack[:len(stack)-1]
			}
		}
	}
	var docs []Doc
	chunkStart := 0
	flush := func(end int) {
		text, first := trimDoc(lines[chunkStart:end])
		start := chunkStart
		chunkStart = end + 1
		kind, name := docIdentity(text)
		if kind == "" {
			return
		}
		docs = append(docs, Doc{File: file, Kind: kind, Name: name, Text: text, Guards: guardsAt[start+first]})
	}
	for i, l := range lines {
		if sepRe.MatchString(l) {
			flush(i)
		}
	}
	flush(len(lines))
	return docs
}

// docIdentity returns the top-level kind and metadata.name of a document.
func docIdentity(text string) (kind, name string) {
	inMeta := false
	for _, l := range strings.Split(text, "\n") {
		if m := kindRe.FindStringSubmatch(l); m != nil && kind == "" {
			kind = m[1]
			if strings.Contains(kind, "{{") {
				kind = "*" // templated kind, e.g. ternary "StatefulSet" "Deployment"
			}
		}
		if l == "metadata:" {
			inMeta = true
			continue
		}
		if inMeta {
			if m := nameRe.FindStringSubmatch(l); m != nil && name == "" {
				name = strings.Trim(m[1], `"'`)
			}
			if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "{{") {
				inMeta = false
			}
		}
	}
	return kind, name
}

// trimDoc removes blank lines and template directives at the start and end of
// a document that are unbalanced within it. Those belong to wrappers that span
// several documents (e.g. `{{- if include "kubeovn.renderDataPlane" . }}`)
// and are not part of the per-object templates kept by the operator.
// It also returns the index of the first kept line.
func trimDoc(lines []string) (string, int) {
	unmatched := map[int]bool{}
	var stack []int
	for i, l := range lines {
		m := directRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		switch {
		case openDirect[m[1]]:
			stack = append(stack, i)
		case m[1] == "end":
			if len(stack) == 0 {
				unmatched[i] = true
			} else {
				stack = stack[:len(stack)-1]
			}
		}
	}
	for _, i := range stack {
		unmatched[i] = true
	}
	// template comment blocks ({{- /* ... */}}) at the start are file headers
	comment := map[int]bool{}
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || unmatched[i] {
			continue
		}
		if !strings.HasPrefix(t, "{{/*") && !strings.HasPrefix(t, "{{- /*") {
			break
		}
		for ; i < len(lines); i++ {
			comment[i] = true
			if strings.Contains(lines[i], "*/") {
				break
			}
		}
	}
	removable := func(i int) bool {
		return strings.TrimSpace(lines[i]) == "" || unmatched[i] || comment[i]
	}
	start, end := 0, len(lines)
	for start < end && removable(start) {
		start++
	}
	for end > start && removable(end-1) {
		end--
	}
	if start >= end {
		return "", 0
	}
	return strings.Join(lines[start:end], "\n") + "\n", start
}

func normalizeNL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// loadRawValues returns values.yaml as a nested map.
func loadRawValues(chart string) (map[string]interface{}, error) {
	b, err := os.ReadFile(filepath.Join(chart, "values.yaml")) //nolint:gosec // upstream checkout
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	return m, yaml.Unmarshal(b, &m)
}

// loadValues flattens values.yaml into dotted leaf paths.
func loadValues(chart string) (map[string]interface{}, error) {
	b, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	flatten("", m, out)
	return out, nil
}

func flatten(prefix string, v interface{}, out map[string]interface{}) {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) == 0 {
		out[prefix] = v
		return
	}
	for k, c := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		flatten(p, c, out)
	}
}

// changedFiles returns helper templates (templates/**/*.tpl, relative to the
// chart) that differ between the two chart directories.
func changedFiles(fromChart, toChart string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, root := range []string{fromChart, toChart} {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if seen[rel] || !strings.HasPrefix(rel, "templates/") || !strings.HasSuffix(rel, ".tpl") {
				return nil
			}
			seen[rel] = true
			a, errA := os.ReadFile(filepath.Join(fromChart, rel))
			b, errB := os.ReadFile(filepath.Join(toChart, rel))
			if errA != nil || errB != nil || string(a) != string(b) {
				out = append(out, rel)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

var defineRe = regexp.MustCompile(`\{\{-?\s*define\s+"([^"]+)"`)

// splitDefines returns the text of every {{ define }} in a helper template,
// from its define to the next one.
func splitDefines(content string) map[string]string {
	out := map[string]string{}
	locs := defineRe.FindAllStringSubmatchIndex(content, -1)
	for i, l := range locs {
		end := len(content)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		out[content[l[2]:l[3]]] = content[l[0]:end]
	}
	return out
}

// helperDiff returns the diff of the defines in a helper template that changed
// and are used, directly or through other defines, by the given documents.
func helperDiff(from, to string, docs ...map[string]Doc) string {
	fd, td := splitDefines(normalizeNL(from)), splitDefines(normalizeNL(to))
	used := map[string]bool{}
	var queue []string
	add := func(text string) {
		for _, m := range includeRefRe.FindAllStringSubmatch(text, -1) {
			if !used[m[1]] {
				used[m[1]] = true
				queue = append(queue, m[1])
			}
		}
	}
	for _, ds := range docs {
		for _, d := range ds {
			add(d.Text)
			add(strings.Join(d.Guards, "\n"))
		}
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		add(fd[name])
		add(td[name])
	}
	var b strings.Builder
	for _, name := range sortedKeys(used) {
		if fd[name] != td[name] {
			fmt.Fprintf(&b, "# define %q\n%s", name, unifiedDiff(fd[name], td[name]))
		}
	}
	return b.String()
}
