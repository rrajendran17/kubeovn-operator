package main

import (
	"strings"
)

// mergeLoose is a line based 3-way merge used when `git merge-file` reports
// conflicts. Compared to git it
//
//   - matches lines ignoring indentation and re-indents upstream lines by the
//     indentation offset between the operator template and upstream (the
//     operator templates are often indented differently), and
//   - resolves the conflict where the operator deleted lines and upstream only
//     inserted lines next to them (not in between them): the insertion is kept
//     and the deletion is kept.
//
// It returns the merged lines, the number of remaining conflicts and the number
// of auto-resolved conflicts.
func mergeLoose(ours, base, theirs []string) ([]string, int, int) {
	mO := matchLines(base, ours)
	mT := matchLines(base, theirs)
	var out []string
	conflicts, resolved := 0, 0
	bi, oi, ti := 0, 0, 0
	prevB, prevO := -1, -1
	emitChunk := func(bEnd, oEnd, tEnd, nextB, nextO int) {
		B, O, T := base[bi:bEnd], ours[oi:oEnd], theirs[ti:tEnd]
		delta := indentDelta(base, ours, prevB, prevO, nextB, nextO)
		switch {
		case sameKeys(T, B):
			out = append(out, O...)
		case sameKeys(O, B):
			out = append(out, reindent(T, delta)...)
		case sameKeys(O, T):
			out = append(out, O...)
		default:
			if r, ok := resolveDeleteInsert(B, O, T, delta); ok {
				out = append(out, r...)
				resolved++
				return
			}
			conflicts++
			out = append(out, "<<<<<<< operator (current)")
			out = append(out, O...)
			out = append(out, "=======")
			out = append(out, reindent(T, delta)...)
			out = append(out, ">>>>>>> upstream (to)")
		}
	}
	for i := range base {
		if mO[i] < 0 || mT[i] < 0 || mO[i] < oi || mT[i] < ti {
			continue
		}
		emitChunk(i, mO[i], mT[i], i, mO[i])
		out = append(out, ours[mO[i]])
		prevB, prevO = i, mO[i]
		bi, oi, ti = i+1, mO[i]+1, mT[i]+1
	}
	emitChunk(len(base), len(ours), len(theirs), -1, -1)
	return out, conflicts, resolved
}

func key(l string) string { return strings.TrimSpace(l) }

func keys(ls []string) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = key(l)
	}
	return out
}

func sameKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if key(a[i]) != key(b[i]) {
			return false
		}
	}
	return true
}

// matchLines returns for every line of a the index of the matching line of b
// (longest common subsequence ignoring indentation), or -1.
func matchLines(a, b []string) []int {
	m := make([]int, len(a))
	for i := range m {
		m[i] = -1
	}
	for _, h := range diffLines(keys(a), keys(b)) {
		if h.op != opEqual {
			continue
		}
		for k := 0; k < h.a2-h.a1; k++ {
			m[h.a1+k] = h.b1 + k
		}
	}
	return m
}

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// indentDelta is the indentation offset of the operator relative to upstream
// around a chunk, taken from the closest non-blank matched line.
func indentDelta(base, ours []string, prevB, prevO, nextB, nextO int) int {
	if prevB >= 0 && key(base[prevB]) != "" {
		return indentOf(ours[prevO]) - indentOf(base[prevB])
	}
	if nextB >= 0 && key(base[nextB]) != "" {
		return indentOf(ours[nextO]) - indentOf(base[nextB])
	}
	return 0
}

func reindent(lines []string, delta int) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		ind := indentOf(l)
		switch {
		case key(l) == "" || delta == 0 || (ind == 0 && strings.HasPrefix(l, "{{")):
			out[i] = l
		case delta > 0:
			out[i] = strings.Repeat(" ", delta) + l
		default:
			cut := -delta
			if cut > ind {
				cut = ind
			}
			out[i] = l[cut:]
		}
	}
	return out
}

// resolveDeleteInsert handles a chunk where the operator only deleted base
// lines and upstream only inserted lines, none of them between two lines the
// operator deleted.
func resolveDeleteInsert(B, O, T []string, delta int) ([]string, bool) {
	mBO := matchLines(B, O)
	kept := 0
	deleted := make([]bool, len(B))
	for i, j := range mBO {
		if j < 0 {
			deleted[i] = true
		} else {
			kept++
		}
	}
	if kept != len(O) || kept == len(B) {
		return nil, false // operator did more than delete, or nothing
	}
	mBT := matchLines(B, T)
	tToB := make([]int, len(T))
	for i := range tToB {
		tToB[i] = -1
	}
	for i, j := range mBT {
		if j < 0 {
			return nil, false // upstream deleted or changed a base line
		}
		tToB[j] = i
	}
	if len(T) == len(B) {
		return nil, false
	}
	var out []string
	prev := -1 // base index of the previous matched upstream line
	for j, l := range T {
		if b := tToB[j]; b >= 0 {
			if !deleted[b] {
				out = append(out, O[mBO[b]])
			}
			prev = b
			continue
		}
		next := len(B)
		for k := j + 1; k < len(T); k++ {
			if tToB[k] >= 0 {
				next = tToB[k]
				break
			}
		}
		if prev >= 0 && next < len(B) && deleted[prev] && deleted[next] {
			return nil, false // inserted inside a block the operator removed
		}
		out = append(out, reindent([]string{l}, delta)...)
	}
	return out, true
}
