package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// lineDoc edits YAML and YAML-shaped Helm templates line by line, so that the
// formatting, comments and template expressions of the files are preserved.
// Keys are located by their indentation path, e.g. spec > components.
type lineDoc struct {
	lines []string
}

type keyLine struct {
	idx, indent int
	key, rest   string
	path        []string
}

var keyLineRe = regexp.MustCompile(`^( *)([A-Za-z0-9_.\-]+):(\s.*)?$`)

func newLineDoc(content string) *lineDoc {
	return &lineDoc{lines: strings.Split(content, "\n")}
}

func (d *lineDoc) String() string { return strings.Join(d.lines, "\n") }

func (d *lineDoc) keys() []keyLine {
	var out, stack []keyLine
	for i, l := range d.lines {
		m := keyLineRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		ind := len(m[1])
		for len(stack) > 0 && stack[len(stack)-1].indent >= ind {
			stack = stack[:len(stack)-1]
		}
		path := make([]string, 0, len(stack)+1)
		for _, s := range stack {
			path = append(path, s.key)
		}
		kl := keyLine{idx: i, indent: ind, key: m[2], rest: strings.TrimSpace(m[3]), path: append(path, m[2])}
		out = append(out, kl)
		stack = append(stack, kl)
	}
	return out
}

func samePath(a, b []string) bool {
	return strings.Join(a, "\x00") == strings.Join(b, "\x00")
}

func (d *lineDoc) find(path []string) (keyLine, bool) {
	for _, k := range d.keys() {
		if samePath(k.path, path) {
			return k, true
		}
	}
	return keyLine{}, false
}

func (d *lineDoc) children(parent keyLine) []keyLine {
	var out []keyLine
	for _, k := range d.keys() {
		if k.idx > parent.idx && len(k.path) == len(parent.path)+1 && samePath(k.path[:len(parent.path)], parent.path) {
			out = append(out, k)
		}
	}
	return out
}

func indentOfLine(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// blockEnd returns the index after the last line belonging to a key.
func (d *lineDoc) blockEnd(k keyLine) int {
	last := k.idx
	for j := k.idx + 1; j < len(d.lines); j++ {
		if strings.TrimSpace(d.lines[j]) == "" {
			continue
		}
		if indentOfLine(d.lines[j]) <= k.indent {
			break
		}
		last = j
	}
	return last + 1
}

// ensure returns the key line for path, creating empty parent keys as needed.
func (d *lineDoc) ensure(path []string) (keyLine, error) {
	if k, ok := d.find(path); ok {
		return k, nil
	}
	if len(path) <= 1 {
		return keyLine{}, fmt.Errorf("root key %q not found", strings.Join(path, "."))
	}
	if _, err := d.ensure(path[:len(path)-1]); err != nil {
		return keyLine{}, err
	}
	if err := d.insertChild(path[:len(path)-1], path[len(path)-1], func(indent string) []string {
		return []string{indent + path[len(path)-1] + ":"}
	}); err != nil {
		return keyLine{}, err
	}
	k, _ := d.find(path)
	return k, nil
}

// insertChild inserts the lines rendered for key below parent, before the
// first sibling that sorts after it (keeping the comments above that sibling
// with it), or after the last sibling.
func (d *lineDoc) insertChild(parentPath []string, key string, render func(indent string) []string) error {
	parent, ok := d.find(parentPath)
	if !ok {
		return fmt.Errorf("key %q not found", strings.Join(parentPath, "."))
	}
	kids := d.children(parent)
	indent := parent.indent + 2
	if len(kids) > 0 {
		indent = kids[0].indent
	}
	pos := -1
	for _, k := range kids {
		if strings.ToLower(k.key) > strings.ToLower(key) {
			pos = k.idx
			for pos-1 > parent.idx && strings.HasPrefix(strings.TrimSpace(d.lines[pos-1]), "#") &&
				indentOfLine(d.lines[pos-1]) >= indent {
				pos--
			}
			break
		}
	}
	if pos < 0 {
		if len(kids) > 0 {
			pos = d.blockEnd(kids[len(kids)-1])
		} else {
			pos = parent.idx + 1
		}
	}
	lines := render(strings.Repeat(" ", indent))
	d.lines = append(d.lines[:pos:pos], append(lines, d.lines[pos:]...)...)
	return nil
}

// ---------------------------------------------------------------------------
// rendering
// ---------------------------------------------------------------------------

var yamlPlainRe = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./:=+@-]*$`)

func yamlScalar(v interface{}) string {
	switch x := v.(type) {
	case string:
		switch strings.ToLower(x) {
		case "", "true", "false", "yes", "no", "on", "off", "null", "~":
			return strconv.Quote(x)
		}
		if _, err := strconv.ParseFloat(x, 64); err == nil || !yamlPlainRe.MatchString(x) || strings.Contains(x, ": ") {
			return strconv.Quote(x)
		}
		return x
	case nil:
		return "null"
	default:
		return formatValue(x)
	}
}

func sortedMapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.ToLower(keys[i]) < strings.ToLower(keys[j]) })
	return keys
}

// renderYAML renders key: value as plain YAML lines.
func renderYAML(indent, key string, v interface{}) []string {
	switch x := v.(type) {
	case map[string]interface{}:
		if len(x) == 0 {
			return []string{indent + key + ": {}"}
		}
		out := []string{indent + key + ":"}
		for _, k := range sortedMapKeys(x) {
			out = append(out, renderYAML(indent+"  ", k, x[k])...)
		}
		return out
	case []interface{}:
		if len(x) == 0 {
			return []string{indent + key + ": []"}
		}
		out := []string{indent + key + ":"}
		for _, e := range x {
			out = append(out, indent+"  - "+yamlScalar(e))
		}
		return out
	default:
		return []string{indent + key + ": " + yamlScalar(x)}
	}
}

// renderTemplate renders key: value for the charts' Configuration templates,
// reading the value from .Values.configurationSpec.<path>.
func renderTemplate(indent, key, path string, v interface{}) []string {
	ref := ".Values.configurationSpec." + path
	switch x := v.(type) {
	case map[string]interface{}:
		if len(x) == 0 {
			return []string{fmt.Sprintf("%s%s: {{ %s | toJson }}", indent, key, ref)}
		}
		out := []string{indent + key + ":"}
		for _, k := range sortedMapKeys(x) {
			out = append(out, renderTemplate(indent+"  ", k, path+"."+k, x[k])...)
		}
		return out
	case []interface{}:
		return []string{fmt.Sprintf("%s%s: {{ %s | toJson }}", indent, key, ref)}
	case bool:
		// no `default`: sprig's default treats false as empty, so `false | default true`
		// would render true. values.yaml always provides the key.
		return []string{fmt.Sprintf("%s%s: {{ %s }}", indent, key, ref)}
	case string:
		return []string{fmt.Sprintf("%s%s: {{ %s | default %s | quote }}", indent, key, ref, strconv.Quote(x))}
	default:
		return []string{fmt.Sprintf("%s%s: {{ %s | default %s }}", indent, key, ref, formatValue(x))}
	}
}

// ---------------------------------------------------------------------------
// value updates
// ---------------------------------------------------------------------------

var (
	defaultExprRe  = regexp.MustCompile(`(\|\s*default\s+)("(?:[^"\\]|\\.)*"|[^\s|}]+)`)
	trailingCommRe = regexp.MustCompile(`\s+#.*$`)
)

func unquote(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return strings.Trim(s, `'`)
}

// setYAMLValue updates a scalar in a YAML file when it equals old (or always
// when force). It returns what happened.
func (d *lineDoc) setYAMLValue(path []string, old string, newV interface{}, force bool) string {
	k, ok := d.find(path)
	if !ok {
		return "not present"
	}
	val := trailingCommRe.ReplaceAllString(k.rest, "")
	comment := strings.TrimPrefix(k.rest, val)
	if unquote(val) == formatValue(newV) {
		return "already up to date"
	}
	if unquote(val) != old && !force {
		return fmt.Sprintf("kept %s (differs from the previous default %s)", val, old)
	}
	newText := yamlScalar(newV)
	if s, isStr := newV.(string); isStr && strings.HasPrefix(val, `"`) {
		newText = strconv.Quote(s)
	}
	d.lines[k.idx] = strings.Repeat(" ", k.indent) + k.key + ": " + newText + comment
	return fmt.Sprintf("updated %s -> %s", val, newText)
}

// setTemplateDefault updates the `| default X` of a template line when X
// equals old (or always when force).
func (d *lineDoc) setTemplateDefault(path []string, old string, newV interface{}, force bool) string {
	k, ok := d.find(path)
	if !ok {
		return "not present"
	}
	line := d.lines[k.idx]
	m := defaultExprRe.FindStringSubmatchIndex(line)
	if m == nil {
		return "no `default` in the template line, left unchanged"
	}
	cur := line[m[4]:m[5]]
	if unquote(cur) == formatValue(newV) {
		return "already up to date"
	}
	if unquote(cur) != old && !force {
		return fmt.Sprintf("kept default %s (differs from the previous default %s)", cur, old)
	}
	newText := formatValue(newV)
	if s, isStr := newV.(string); isStr || strings.HasPrefix(cur, `"`) {
		if isStr {
			newText = strconv.Quote(s)
		} else {
			newText = strconv.Quote(newText)
		}
	}
	d.lines[k.idx] = line[:m[4]] + newText + line[m[5]:]
	return fmt.Sprintf("updated default %s -> %s", cur, newText)
}
