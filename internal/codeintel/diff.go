package codeintel

import (
	"strconv"
	"strings"
)

// diffContext is the number of unchanged lines around each hunk.
const diffContext = 3

// myersMaxD bounds the edit distance explored by the Myers pass (memory is
// O(D²)); beyond it the remaining region is emitted as one replacement.
const myersMaxD = 1000

// diffOp is one step of a line edit script.
type diffOp struct {
	kind byte // ' ' keep, '-' delete old line ai, '+' insert new line bi
	ai   int
	bi   int
}

// splitDiffLines splits text into lines on '\n' (git semantics); every line
// keeps its terminator so that a final line without newline is distinct.
func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// diffLineOps computes a minimal (bounded) edit script from a to b.
func diffLineOps(a, b []string) []diffOp {
	ids := map[string]int{}
	intern := func(ls []string) []int {
		out := make([]int, len(ls))
		for i, l := range ls {
			id, ok := ids[l]
			if !ok {
				id = len(ids)
				ids[l] = id
			}
			out[i] = id
		}
		return out
	}
	x, y := intern(a), intern(b)
	ops := make([]diffOp, 0, len(a)+len(b))
	// Common prefix and suffix are cheap and keep the Myers region small.
	p := 0
	for p < len(x) && p < len(y) && x[p] == y[p] {
		ops = append(ops, diffOp{' ', p, p})
		p++
	}
	s := 0
	for s < len(x)-p && s < len(y)-p && x[len(x)-1-s] == y[len(y)-1-s] {
		s++
	}
	ops = myersOps(ops, x, y, p, len(x)-s, p, len(y)-s)
	for k := s; k > 0; k-- {
		ops = append(ops, diffOp{' ', len(x) - k, len(y) - k})
	}
	return ops
}

// myersOps appends the Myers edit script for x[a0:a1] → y[b0:b1].
func myersOps(ops []diffOp, x, y []int, a0, a1, b0, b1 int) []diffOp {
	n, m := a1-a0, b1-b0
	if n == 0 || m == 0 {
		return blockReplace(ops, a0, a1, b0, b1)
	}
	maxD := n + m
	if maxD > myersMaxD {
		maxD = myersMaxD
	}
	off := maxD + 1
	v := make([]int, 2*maxD+3)
	// trace[d] holds V[-d-1 .. d+1] as it was before step d.
	var trace [][]int
	found := -1
	for d := 0; d <= maxD && found < 0; d++ {
		trace = append(trace, append([]int(nil), v[off-d-1:off+d+2]...))
		for k := -d; k <= d; k += 2 {
			var i int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				i = v[off+k+1]
			} else {
				i = v[off+k-1] + 1
			}
			j := i - k
			for i < n && j < m && x[a0+i] == y[b0+j] {
				i++
				j++
			}
			v[off+k] = i
			if i >= n && j >= m {
				found = d
				break
			}
		}
	}
	if found < 0 {
		return blockReplace(ops, a0, a1, b0, b1)
	}
	rev := make([]diffOp, 0, n+m)
	i, j := n, m
	for d := found; d >= 0; d-- {
		snap := trace[d]
		at := func(k int) int { return snap[k+d+1] }
		k := i - j
		pk := k - 1
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			pk = k + 1
		}
		pi := at(pk)
		pj := pi - pk
		for i > pi && j > pj {
			i--
			j--
			rev = append(rev, diffOp{' ', a0 + i, b0 + j})
		}
		if d == 0 {
			break
		}
		if i == pi {
			j--
			rev = append(rev, diffOp{'+', a0 + i, b0 + j})
		} else {
			i--
			rev = append(rev, diffOp{'-', a0 + i, b0 + j})
		}
	}
	for k := len(rev) - 1; k >= 0; k-- {
		ops = append(ops, rev[k])
	}
	return ops
}

// blockReplace emits x[a0:a1] deleted and y[b0:b1] inserted.
func blockReplace(ops []diffOp, a0, a1, b0, b1 int) []diffOp {
	for i := a0; i < a1; i++ {
		ops = append(ops, diffOp{'-', i, b0})
	}
	for j := b0; j < b1; j++ {
		ops = append(ops, diffOp{'+', a1, j})
	}
	return ops
}

// unifiedHunks renders the hunks ("@@ ... @@" sections) turning old into new.
// It returns "" when the texts are equal.
func unifiedHunks(old, new string) string {
	a, b := splitDiffLines(old), splitDiffLines(new)
	ops := diffLineOps(a, b)
	// Locate change groups with their context.
	type span struct{ from, to int } // indexes into ops, [from, to)
	var groups []span
	for idx := 0; idx < len(ops); {
		if ops[idx].kind == ' ' {
			idx++
			continue
		}
		start := idx
		end := idx
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			// Run of unchanged lines: does another change follow within 2*context?
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run < len(ops) && run-end <= 2*diffContext {
				end = run
				continue
			}
			break
		}
		from := start - diffContext
		if from < 0 {
			from = 0
		}
		to := end + diffContext
		if to > len(ops) {
			to = len(ops)
		}
		if len(groups) > 0 && from <= groups[len(groups)-1].to {
			groups[len(groups)-1].to = to
		} else {
			groups = append(groups, span{from, to})
		}
		idx = end
	}
	if len(groups) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, g := range groups {
		oldStart, newStart := -1, -1
		oldCount, newCount := 0, 0
		for _, op := range ops[g.from:g.to] {
			switch op.kind {
			case ' ':
				if oldStart < 0 {
					oldStart = op.ai
				}
				if newStart < 0 {
					newStart = op.bi
				}
				oldCount++
				newCount++
			case '-':
				if oldStart < 0 {
					oldStart = op.ai
				}
				oldCount++
			case '+':
				if newStart < 0 {
					newStart = op.bi
				}
				newCount++
			}
		}
		first := ops[g.from]
		if oldStart < 0 {
			oldStart = first.ai
		}
		if newStart < 0 {
			newStart = first.bi
		}
		sb.WriteString("@@ -")
		sb.WriteString(hunkRange(oldStart, oldCount))
		sb.WriteString(" +")
		sb.WriteString(hunkRange(newStart, newCount))
		sb.WriteString(" @@\n")
		for _, op := range ops[g.from:g.to] {
			var line string
			switch op.kind {
			case ' ', '-':
				line = a[op.ai]
			case '+':
				line = b[op.bi]
			}
			sb.WriteByte(op.kind)
			body := strings.TrimSuffix(line, "\n")
			sb.WriteString(strings.TrimSuffix(body, "\r"))
			sb.WriteByte('\n')
			if !strings.HasSuffix(line, "\n") {
				sb.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	return sb.String()
}

// hunkRange renders the "start,count" of a hunk header (0-based start in,
// 1-based out; an empty range names the line before it).
func hunkRange(start0, count int) string {
	start := start0 + 1
	if count == 0 {
		start = start0
	}
	if count == 1 {
		return strconv.Itoa(start)
	}
	return strconv.Itoa(start) + "," + strconv.Itoa(count)
}

// quoteDiffPath renders a slash-separated path for a diff header, C-quoting
// it the way git does when it contains special characters.
func quoteDiffPath(p string) string {
	needs := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f || c >= 0x80 || c == '"' || c == '\\' {
			needs = true
			break
		}
	}
	if !needs && p == strings.TrimSpace(p) {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			if c < 0x20 || c >= 0x7f {
				b.WriteByte('\\')
				b.WriteByte('0' + c>>6)
				b.WriteByte('0' + (c>>3)&7)
				b.WriteByte('0' + c&7)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// prefixedPath returns the quoted "a/<p>" or "b/<p>" header name.
func prefixedPath(prefix, p string) string {
	q := quoteDiffPath(p)
	if strings.HasPrefix(q, `"`) {
		return `"` + prefix + q[1:]
	}
	return prefix + q
}
