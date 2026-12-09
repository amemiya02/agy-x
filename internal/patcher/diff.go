package patcher

import (
	"fmt"
	"io/fs"
	"strings"
)

// edit is one line of an edit script: op ' ' keeps a[ai] (== b[bi]), '-'
// deletes a[ai], '+' inserts b[bi]. ai/bi are the positions in a/b at which
// the edit happens.
type edit struct {
	op     byte
	ai, bi int
}

const (
	diffContext = 3
	// myersLimit bounds n+m for the quadratic-memory Myers pass.
	myersLimit = 1200
)

// diffLines computes an edit script turning a into b.
func diffLines(a, b []string) []edit {
	out := make([]edit, 0, len(a)+len(b))
	return diffRange(out, a, b, 0, len(a), 0, len(b))
}

func diffRange(out []edit, a, b []string, a0, a1, b0, b1 int) []edit {
	// Common prefix.
	for a0 < a1 && b0 < b1 && a[a0] == b[b0] {
		out = append(out, edit{' ', a0, b0})
		a0++
		b0++
	}
	// Common suffix (emitted after the middle).
	s := 0
	for a1-s > a0 && b1-s > b0 && a[a1-1-s] == b[b1-1-s] {
		s++
	}
	out = diffMiddle(out, a, b, a0, a1-s, b0, b1-s)
	for k := 0; k < s; k++ {
		out = append(out, edit{' ', a1 - s + k, b1 - s + k})
	}
	return out
}

func diffMiddle(out []edit, a, b []string, a0, a1, b0, b1 int) []edit {
	n, m := a1-a0, b1-b0
	switch {
	case n == 0:
		for j := b0; j < b1; j++ {
			out = append(out, edit{'+', a0, j})
		}
		return out
	case m == 0:
		for i := a0; i < a1; i++ {
			out = append(out, edit{'-', i, b0})
		}
		return out
	case n+m <= myersLimit:
		return myers(out, a, b, a0, a1, b0, b1)
	}
	anchors := uniqueAnchors(a, b, a0, a1, b0, b1)
	if len(anchors) == 0 {
		for i := a0; i < a1; i++ {
			out = append(out, edit{'-', i, b0})
		}
		for j := b0; j < b1; j++ {
			out = append(out, edit{'+', a1, j})
		}
		return out
	}
	pa, pb := a0, b0
	for _, an := range anchors {
		out = diffRange(out, a, b, pa, an[0], pb, an[1])
		out = append(out, edit{' ', an[0], an[1]})
		pa, pb = an[0]+1, an[1]+1
	}
	return diffRange(out, a, b, pa, a1, pb, b1)
}

// uniqueAnchors returns pairs (i, j) of lines that occur exactly once in
// a[a0:a1] and once in b[b0:b1], forming the longest increasing chain
// (patience diff).
func uniqueAnchors(a, b []string, a0, a1, b0, b1 int) [][2]int {
	type cnt struct{ na, nb, ib int }
	m := make(map[string]*cnt)
	for i := a0; i < a1; i++ {
		c := m[a[i]]
		if c == nil {
			c = &cnt{}
			m[a[i]] = c
		}
		c.na++
	}
	for j := b0; j < b1; j++ {
		if c := m[b[j]]; c != nil {
			c.nb++
			c.ib = j
		}
	}
	var pairs [][2]int
	for i := a0; i < a1; i++ {
		if c := m[a[i]]; c.na == 1 && c.nb == 1 {
			pairs = append(pairs, [2]int{i, c.ib})
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	// Longest increasing subsequence on the b indices (patience sorting).
	tails := []int{} // indices into pairs
	prev := make([]int, len(pairs))
	for k, p := range pairs {
		lo, hi := 0, len(tails)
		for lo < hi {
			mid := (lo + hi) / 2
			if pairs[tails[mid]][1] < p[1] {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			prev[k] = tails[lo-1]
		} else {
			prev[k] = -1
		}
		if lo == len(tails) {
			tails = append(tails, k)
		} else {
			tails[lo] = k
		}
	}
	res := make([][2]int, len(tails))
	for k, i := len(tails)-1, tails[len(tails)-1]; k >= 0; k, i = k-1, prev[i] {
		res[k] = pairs[i]
	}
	return res
}

// myers is the classic O((n+m)·D) greedy diff with an O(D²) trace; callers
// bound n+m by myersLimit.
func myers(out []edit, a, b []string, a0, a1, b0, b1 int) []edit {
	n, m := a1-a0, b1-b0
	max := n + m
	off := max + 1
	v := make([]int32, 2*max+3)
	var trace [][]int32
	var dEnd int
loop:
	for d := 0; d <= max; d++ {
		snap := make([]int32, 2*d+1)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = int(v[off+k+1])
			} else {
				x = int(v[off+k-1]) + 1
			}
			y := x - k
			for x < n && y < m && a[a0+x] == b[b0+y] {
				x++
				y++
			}
			v[off+k] = int32(x)
			if x >= n && y >= m {
				for kk := -d; kk <= d; kk++ {
					snap[kk+d] = v[off+kk]
				}
				trace = append(trace, snap)
				dEnd = d
				break loop
			}
		}
		for kk := -d; kk <= d; kk++ {
			snap[kk+d] = v[off+kk]
		}
		trace = append(trace, snap)
	}
	// Backtrack.
	rev := make([]edit, 0, n+m)
	x, y := n, m
	for d := dEnd; d > 0; d-- {
		pv := trace[d-1]
		get := func(k int) int { return int(pv[k+(d-1)]) }
		k := x - y
		var pk int
		if k == -d || (k != d && get(k-1) < get(k+1)) {
			pk = k + 1
		} else {
			pk = k - 1
		}
		px := get(pk)
		py := px - pk
		for x > px && y > py {
			x--
			y--
			rev = append(rev, edit{' ', a0 + x, b0 + y})
		}
		if x == px {
			y--
			rev = append(rev, edit{'+', a0 + x, b0 + y})
		} else {
			x--
			rev = append(rev, edit{'-', a0 + x, b0 + y})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, edit{' ', a0 + x, b0 + y})
	}
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return out
}

// fileDiff renders a git-style unified diff for one planned file.
// oldName/newName are display names ("" for /dev/null).
func fileDiff(oldName, newName string, old, nw []byte, oldMode, newMode fs.FileMode) (diff string, added, removed int) {
	var b strings.Builder
	aName, bName := oldName, newName
	if aName == "" {
		aName = newName
	}
	if bName == "" {
		bName = oldName
	}
	fmt.Fprintf(&b, "diff --git %s %s\n", quoteC("a/"+aName), quoteC("b/"+bName))
	switch {
	case oldName == "":
		fmt.Fprintf(&b, "new file mode %s\n", gitMode(newMode))
	case newName == "":
		fmt.Fprintf(&b, "deleted file mode %s\n", gitMode(oldMode))
	case oldName != newName:
		fmt.Fprintf(&b, "rename from %s\nrename to %s\n", quoteC(oldName), quoteC(newName))
	}
	fa, fb := splitFile(old), splitFile(nw)
	ka, kb := diffKeys(fa), diffKeys(fb)
	edits := diffLines(ka, kb)
	changed := false
	for _, e := range edits {
		if e.op != ' ' {
			changed = true
			break
		}
	}
	if !changed {
		if oldName != "" && newName != "" && oldName == newName {
			return "", 0, 0 // unchanged file: no diff at all
		}
		return b.String(), 0, 0
	}
	from, to := "/dev/null", "/dev/null"
	if oldName != "" {
		from = quoteC("a/" + oldName)
	}
	if newName != "" {
		to = quoteC("b/" + newName)
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", from, to)
	for _, g := range groupEdits(edits) {
		writeHunk(&b, g, fa, fb, &added, &removed)
	}
	return b.String(), added, removed
}

// diffKeys makes comparison keys that include the line ending, so a change
// of the final newline or of a line ending is a real difference.
func diffKeys(f fileLines) []string {
	k := make([]string, len(f.text))
	for i := range f.text {
		k[i] = f.text[i] + f.eol[i]
	}
	return k
}

func gitMode(m fs.FileMode) string {
	if m&0o111 != 0 {
		return "100755"
	}
	return "100644"
}

// groupEdits splits an edit script into hunks with diffContext lines of
// context, merging hunks whose context would overlap.
func groupEdits(edits []edit) [][]edit {
	var groups [][]edit
	i := 0
	for i < len(edits) {
		for i < len(edits) && edits[i].op == ' ' {
			i++
		}
		if i >= len(edits) {
			break
		}
		start := i - diffContext
		if start < 0 {
			start = 0
		}
		end := i
		for {
			for end < len(edits) && edits[end].op != ' ' {
				end++
			}
			// end is at an equal line (or the end); look for the next change
			// within 2*context equal lines.
			j := end
			for j < len(edits) && edits[j].op == ' ' && j-end < 2*diffContext {
				j++
			}
			if j < len(edits) && edits[j].op != ' ' {
				end = j
				continue
			}
			break
		}
		stop := end + diffContext
		if stop > len(edits) {
			stop = len(edits)
		}
		groups = append(groups, edits[start:stop])
		i = stop
	}
	return groups
}

func writeHunk(b *strings.Builder, g []edit, fa, fb fileLines, added, removed *int) {
	aStart, bStart := g[0].ai, g[0].bi
	aLen, bLen := 0, 0
	for _, e := range g {
		switch e.op {
		case ' ':
			aLen++
			bLen++
		case '-':
			aLen++
		case '+':
			bLen++
		}
	}
	fmt.Fprintf(b, "@@ -%s +%s @@\n", hunkRange(aStart, aLen), hunkRange(bStart, bLen))
	for _, e := range g {
		var text, eol string
		switch e.op {
		case ' ', '-':
			text, eol = fa.text[e.ai], fa.eol[e.ai]
		case '+':
			text, eol = fb.text[e.bi], fb.eol[e.bi]
		}
		switch e.op {
		case '-':
			*removed++
		case '+':
			*added++
		}
		b.WriteByte(e.op)
		b.WriteString(text)
		b.WriteByte('\n')
		if eol == "" {
			b.WriteString("\\ No newline at end of file\n")
		}
	}
}

func hunkRange(start, n int) string {
	switch n {
	case 0:
		return fmt.Sprintf("%d,0", start)
	case 1:
		return fmt.Sprint(start + 1)
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}
