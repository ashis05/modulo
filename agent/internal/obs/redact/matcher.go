package redact

import (
	"sort"

	"github.com/ashis05/modulo/agent/internal/logsink"
)

// automaton is an Aho-Corasick matcher in a compact form, so memory and time are
// bounded by the caps in redact.go whatever the values look like.
//
// Nodes are numbered in breadth-first order and the children of a node are
// contiguous and sorted by byte, so an edge needs no storage of its own: node i
// has children first[i] .. first[i]+nchild[i]-1 and the byte of the edge into a
// node is label[node]. Cost per node: 1 (label) + 4 (first) + 2 (nchild) +
// 4 (fail) + 4 (maxLen) + 4 (depth) = 19 bytes, so the largest allowed input
// (MaxNeedleBytes) is a trie of at most MaxNeedleBytes+1 nodes, about 10 MB.
//
// Matching walks the line once. The state after each byte is the longest suffix
// of the text so far that is a prefix of some needle; maxLen[state] is the
// length of the longest needle that ends here (precomputed along the failure
// links), so no failure chain is walked to report a match. Time is linear in the
// line: each byte costs one table lookup at the root or a binary search over a
// node's children (at most 8 steps), and the failure steps are amortised.
type automaton struct {
	label  []byte
	first  []int32
	nchild []uint16
	fail   []int32
	maxLen []int32
	depth  []int32
	// rootNext[b] is the child of the root for byte b (0 = none; no child of
	// any node is ever node 0).
	rootNext [256]int32
}

// newAutomaton builds the matcher for needles (any order, duplicates allowed,
// none empty).
func newAutomaton(needles []string) *automaton {
	if len(needles) == 0 {
		return nil
	}
	sorted := make([]string, len(needles))
	copy(sorted, needles)
	sort.Strings(sorted)
	out := sorted[:0]
	for i, n := range sorted {
		if i == 0 || n != sorted[i-1] {
			out = append(out, n)
		}
	}
	sorted = out

	// The trie has exactly 1 + sum(len - common prefix with the previous needle)
	// nodes, so every array is allocated once at its final size: growing them by
	// append would leave about as much garbage as the automaton itself.
	n := 1
	for i, s := range sorted {
		l := 0
		if i > 0 {
			p := sorted[i-1]
			for l < len(p) && l < len(s) && p[l] == s[l] {
				l++
			}
		}
		n += len(s) - l
	}
	type group struct{ lo, hi, depth int32 }
	a := &automaton{
		label: make([]byte, 0, n), first: make([]int32, 0, n), nchild: make([]uint16, 0, n),
		fail: make([]int32, 0, n), maxLen: make([]int32, 0, n), depth: make([]int32, 0, n),
	}
	queue := make([]group, 1, n)
	queue[0] = group{0, int32(len(sorted)), 0}
	a.label = append(a.label, 0)
	a.first = append(a.first, 0)
	a.nchild = append(a.nchild, 0)
	a.fail = append(a.fail, 0)
	a.maxLen = append(a.maxLen, 0)
	a.depth = append(a.depth, 0)
	for qi := 0; qi < len(queue); qi++ {
		g := queue[qi]
		lo := g.lo
		if len(sorted[lo]) == int(g.depth) { // the shortest needle with this prefix ends here
			a.maxLen[qi] = g.depth
			lo++
		}
		a.first[qi] = int32(len(queue))
		count := 0
		for i := lo; i < g.hi; {
			c := sorted[i][g.depth]
			j := i + 1
			for j < g.hi && sorted[j][g.depth] == c {
				j++
			}
			queue = append(queue, group{i, j, g.depth + 1})
			a.label = append(a.label, c)
			a.first = append(a.first, 0)
			a.nchild = append(a.nchild, 0)
			a.fail = append(a.fail, 0)
			a.maxLen = append(a.maxLen, 0)
			a.depth = append(a.depth, g.depth+1)
			count++
			i = j
		}
		a.nchild[qi] = uint16(count)
	}
	for c := a.first[0]; c < a.first[0]+int32(a.nchild[0]); c++ {
		a.rootNext[a.label[c]] = c
	}
	// Failure links, in node order (which is breadth-first order).
	for u := int32(0); u < int32(len(a.label)); u++ {
		for v := a.first[u]; v < a.first[u]+int32(a.nchild[u]); v++ {
			if u != 0 {
				c := a.label[v]
				f := a.fail[u]
				for {
					if w := a.child(f, c); w > 0 {
						a.fail[v] = w
						break
					}
					if f == 0 {
						break
					}
					f = a.fail[f]
				}
			}
			if a.maxLen[v] == 0 {
				a.maxLen[v] = a.maxLen[a.fail[v]]
			}
		}
	}
	return a
}

// child returns the child of node u for byte b, or 0.
func (a *automaton) child(u int32, b byte) int32 {
	if u == 0 {
		return a.rootNext[b]
	}
	lo, hi := a.first[u], a.first[u]+int32(a.nchild[u])
	for lo < hi {
		m := int32(uint32(lo+hi) >> 1)
		switch c := a.label[m]; {
		case c == b:
			return m
		case c < b:
			lo = m + 1
		default:
			hi = m
		}
	}
	return 0
}

func (a *automaton) step(state int32, b byte) int32 {
	for {
		if w := a.child(state, b); w > 0 {
			return w
		}
		if state == 0 {
			return 0
		}
		state = a.fail[state]
	}
}

// spans appends the byte ranges of s covered by any needle. Overlapping or
// touching ranges are folded together as they are found.
func (a *automaton) spans(s string, spans []logsink.Span) []logsink.Span {
	state := int32(0)
	cur := logsink.Span{Start: -1}
	for i := 0; i < len(s); i++ {
		state = a.step(state, s[i])
		m := int(a.maxLen[state])
		if m == 0 {
			continue
		}
		start, end := i+1-m, i+1
		if cur.Start >= 0 && start <= cur.End {
			if start < cur.Start {
				cur.Start = start
			}
			cur.End = end
		} else {
			if cur.Start >= 0 {
				spans = append(spans, cur)
			}
			cur = logsink.Span{Start: start, End: end}
		}
	}
	if cur.Start >= 0 {
		spans = append(spans, cur)
	}
	return spans
}

// partialSuffix is the length of the longest suffix of s that is a proper
// prefix of some needle (a prefix with more of the needle to come) and whose
// cut does not fall inside a whole match. A whole needle that ends s is not
// counted unless it also starts a longer one. Cutting inside a whole match would
// leave its first part showing ("SECRETabcd" cut to "SECRETabc" because "d"
// starts another value), so such a cut is skipped: that suffix lies in text
// Redact hides anyway.
func (a *automaton) partialSuffix(s string) int {
	state := int32(0)
	for i := 0; i < len(s); i++ {
		state = a.step(state, s[i])
	}
	var spans []logsink.Span
	for state != 0 {
		if a.nchild[state] > 0 {
			p := int(a.depth[state])
			if spans == nil {
				spans = a.spans(s, []logsink.Span{})
			}
			if !strictlyInside(spans, len(s)-p) {
				return p
			}
		}
		state = a.fail[state]
	}
	return 0
}

// strictlyInside reports whether c lies inside one of the sorted, disjoint
// spans, not at its start or end.
func strictlyInside(spans []logsink.Span, c int) bool {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].End > c })
	return i < len(spans) && spans[i].Start < c
}
