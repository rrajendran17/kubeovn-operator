package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// valuesRefRe matches `.Values.a.b.c` (also as part of `$.Values.a.b`).
var valuesRefRe = regexp.MustCompile(`\.Values\.([A-Za-z0-9_]+(?:\.[A-Za-z0-9_-]+)*)`)

// includeRefRe matches `include "kubeovn.foo"`.
var includeRefRe = regexp.MustCompile(`include\s+"([^"]+)"`)

// Translator rewrites upstream chart value paths to operator value paths.
type Translator struct {
	overrides map[string]string
	learned   map[string]string
	op        *operatorPaths
	sections  map[string]string // upstream first segment -> operator first segment
	byNorm    map[string][]string
}

type votes map[string]map[string]int

func (v votes) add(up, op string) {
	if v[up] == nil {
		v[up] = map[string]int{}
	}
	v[up][op]++
}

func (v votes) best() map[string]string {
	out := map[string]string{}
	for up, ops := range v {
		bestOp, bestN := "", 0
		for op, n := range ops {
			if n > bestN || (n == bestN && op < bestOp) {
				bestOp, bestN = op, n
			}
		}
		out[up] = bestOp
	}
	return out
}

func norm(s string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(s))
}

// indexRefRe matches `index .Values "a" "b"` (also `$.Values`).
var indexRefRe = regexp.MustCompile(`index\s+(\$?)\.Values((?:\s+"[^"]+")+)`)
var quotedRe = regexp.MustCompile(`"([^"]+)"`)

func lastSeg(p string) string { return p[strings.LastIndex(p, ".")+1:] }

func firstSeg(p string) string {
	if i := strings.Index(p, "."); i >= 0 {
		return p[:i]
	}
	return p
}

func newTranslator(overrides map[string]string, op *operatorPaths) *Translator {
	t := &Translator{overrides: overrides, learned: map[string]string{}, op: op,
		sections: map[string]string{}, byNorm: map[string][]string{}}
	for p := range op.paths {
		t.byNorm[norm(lastSeg(p))] = append(t.byNorm[norm(lastSeg(p))], p)
	}
	for _, ps := range t.byNorm {
		sort.Strings(ps)
	}
	return t
}

// learn aligns an upstream document with the matching operator template and
// records upstream->operator value renames found on lines that are identical
// apart from their .Values references. Lines are matched by shape anywhere in
// the document, since the operator sometimes reorders arguments.
func (t *Translator) learn(v votes, upstream, operator string) {
	a, b := splitLines(upstream), splitLines(operator)
	shapes := map[string][][]string{}
	for _, l := range b {
		if sk, toks := skeleton(l); len(toks) > 0 {
			shapes[sk] = append(shapes[sk], toks)
		}
	}
	for _, h := range diffLines(a, b) {
		if h.op != opReplace {
			continue
		}
		for _, la := range a[h.a1:h.a2] {
			skA, tokA := skeleton(la)
			if len(tokA) == 0 {
				continue
			}
			// prefer the line with the same shape in the same changed hunk,
			// fall back to a shape that is unique in the whole document
			var match []string
			n := 0
			for j := h.b1; j < h.b2; j++ {
				if skB, tokB := skeleton(b[j]); skB == skA && len(tokB) == len(tokA) {
					match, n = tokB, n+1
				}
			}
			if n != 1 {
				cands := shapes[skA]
				if len(cands) != 1 || len(cands[0]) != len(tokA) {
					continue // ambiguous or not found
				}
				match = cands[0]
			}
			for k := range tokA {
				if tokA[k] != match[k] && t.op.Has(match[k]) {
					v.add(tokA[k], match[k])
				}
			}
		}
	}
}

func (t *Translator) finishLearning(v votes) {
	t.learned = v.best()
	sec := votes{}
	for up, op := range t.learned {
		if strings.Contains(up, ".") && strings.Contains(op, ".") {
			sec.add(firstSeg(up), firstSeg(op))
		}
	}
	t.sections = sec.best()
}

func skeleton(line string) (string, []string) {
	var toks []string
	sk := valuesRefRe.ReplaceAllStringFunc(line, func(m string) string {
		toks = append(toks, m[len(".Values."):])
		return ".Values.§"
	})
	return strings.TrimSpace(sk), toks
}

// Path translates one upstream value path. ok is false when no operator
// equivalent is known.
func (t *Translator) Path(up string) (string, string, bool) {
	if op, ok := t.overrides[up]; ok {
		return op, "override", true
	}
	if op, ok := t.learned[up]; ok {
		return op, "learned", true
	}
	if t.op.Has(up) {
		return up, "same", true
	}
	if p, ok := t.bySegments(up); ok {
		return p, "convention", true
	}
	// Same leaf name in the operator section that upstream's section maps to
	// (learned, e.g. func -> components). Only direct children of that section
	// are considered, so an unknown upstream value is never mapped onto an
	// unrelated field that happens to share its name.
	var in []string
	cands := t.byNorm[norm(lastSeg(up))]
	if !strings.Contains(up, ".") {
		for _, c := range cands {
			if !strings.Contains(c, ".") {
				in = append(in, c)
			}
		}
	} else if strings.Count(up, ".") == 1 {
		if sec, ok := t.sections[firstSeg(up)]; ok {
			for _, c := range cands {
				if c == sec+"."+lastSeg(c) {
					in = append(in, c)
				}
			}
		}
	}
	if len(in) == 1 {
		return in[0], "convention", true
	}
	return "", "", false
}

// bySegments matches each path segment against the operator fields at the
// same level, ignoring case, '_' and '-'.
func (t *Translator) bySegments(up string) (string, bool) {
	prefix := ""
	for _, seg := range strings.Split(up, ".") {
		var match []string
		for p := range t.op.paths {
			parent := ""
			if i := strings.LastIndex(p, "."); i >= 0 {
				parent = p[:i]
			}
			if parent == prefix && norm(lastSeg(p)) == norm(seg) {
				match = append(match, p)
			}
		}
		if len(match) != 1 {
			return "", false
		}
		prefix = match[0]
	}
	return prefix, prefix != ""
}

// Text translates every .Values reference of an upstream template. Paths that
// cannot be translated are left unchanged and returned.
func (t *Translator) Text(s string) (string, []string) {
	var unknown []string
	out := valuesRefRe.ReplaceAllStringFunc(s, func(m string) string {
		up := m[len(".Values."):]
		if op, _, ok := t.Path(up); ok {
			return ".Values." + op
		}
		unknown = append(unknown, up)
		return m
	})
	out = indexRefRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := indexRefRe.FindStringSubmatch(m)
		qs := quotedRe.FindAllStringSubmatch(sub[2], -1)
		segs := make([]string, 0, len(qs))
		for _, q := range qs {
			segs = append(segs, q[1])
		}
		up := strings.Join(segs, ".")
		op, _, ok := t.Path(up)
		if !ok {
			unknown = append(unknown, up)
			return m
		}
		return "index " + sub[1] + ".Values \"" + strings.ReplaceAll(op, ".", "\" \"") + "\""
	})
	return out, unknown
}

func formatValue(v interface{}) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case nil:
		return "null"
	default:
		return fmt.Sprint(x)
	}
}

// ---------------------------------------------------------------------------
// Line diff (LCS)
// ---------------------------------------------------------------------------

const (
	opEqual = iota
	opReplace
)

type hunk struct {
	op             int
	a1, a2, b1, b2 int
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// diffLines returns equal and changed hunks between a and b.
func diffLines(a, b []string) []hunk {
	n, m := len(a), len(b)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var hunks []hunk
	i, j := 0, 0
	for i < n || j < m {
		if i < n && j < m && a[i] == b[j] {
			i0, j0 := i, j
			for i < n && j < m && a[i] == b[j] {
				i++
				j++
			}
			hunks = append(hunks, hunk{opEqual, i0, i, j0, j})
			continue
		}
		i0, j0 := i, j
		for (i < n || j < m) && !(i < n && j < m && a[i] == b[j]) {
			if j >= m || (i < n && lcs[i+1][j] >= lcs[i][j+1]) {
				i++
			} else {
				j++
			}
		}
		hunks = append(hunks, hunk{opReplace, i0, i, j0, j})
	}
	return hunks
}

// unifiedDiff renders a compact unified diff of a -> b with 3 lines context.
func unifiedDiff(a, b string) string {
	al, bl := splitLines(a), splitLines(b)
	hs := diffLines(al, bl)
	var sb strings.Builder
	const ctx = 3
	for k, h := range hs {
		if h.op == opEqual {
			continue
		}
		start := h.a1 - ctx
		if k > 0 && hs[k-1].op == opEqual {
			if s := hs[k-1].a1; start < s {
				start = s
			}
		}
		if start < 0 {
			start = 0
		}
		fmt.Fprintf(&sb, "@@ -%d +%d @@\n", h.a1+1, h.b1+1)
		for _, l := range al[start:h.a1] {
			sb.WriteString("  " + l + "\n")
		}
		for _, l := range al[h.a1:h.a2] {
			sb.WriteString("- " + l + "\n")
		}
		for _, l := range bl[h.b1:h.b2] {
			sb.WriteString("+ " + l + "\n")
		}
		end := h.a2 + ctx
		if end > len(al) {
			end = len(al)
		}
		if k+1 < len(hs) && hs[k+1].op == opEqual && end > hs[k+1].a2 {
			end = hs[k+1].a2
		}
		for _, l := range al[h.a2:end] {
			sb.WriteString("  " + l + "\n")
		}
	}
	return sb.String()
}
