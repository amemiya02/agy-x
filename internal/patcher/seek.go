package patcher

import (
	"fmt"
	"strings"
	"unicode"
)

// fileLines is a file split into lines; eol[i] is "\n", "\r\n" or "" (only
// possible for the last line, which then has no trailing newline).
type fileLines struct {
	text []string
	eol  []string
}

func splitFile(b []byte) fileLines {
	var f fileLines
	s := string(b)
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			f.text = append(f.text, s)
			f.eol = append(f.eol, "")
			break
		}
		line := s[:i]
		eol := "\n"
		if strings.HasSuffix(line, "\r") {
			line = line[:len(line)-1]
			eol = "\r\n"
		}
		f.text = append(f.text, line)
		f.eol = append(f.eol, eol)
		s = s[i+1:]
	}
	return f
}

func (f fileLines) bytes() []byte {
	n := 0
	for i := range f.text {
		n += len(f.text[i]) + len(f.eol[i])
	}
	b := make([]byte, 0, n)
	for i := range f.text {
		b = append(b, f.text[i]...)
		b = append(b, f.eol[i]...)
	}
	return b
}

func (f fileLines) dominantEOL() string {
	crlf, lf := 0, 0
	for _, e := range f.eol {
		switch e {
		case "\r\n":
			crlf++
		case "\n":
			lf++
		}
	}
	if crlf > lf {
		return "\r\n"
	}
	return "\n"
}

func (f fileLines) hasTrailingNewline() bool {
	return len(f.eol) > 0 && f.eol[len(f.eol)-1] != ""
}

// Match passes, in order of strictness.
const (
	passExact = iota
	passRstrip
	passTrim
	passPunct
	numPasses
)

var passNames = [numPasses]string{"exact", "ignoring trailing whitespace", "ignoring surrounding whitespace", "normalising unicode punctuation"}

func normalize(s string, pass int) string {
	switch pass {
	case passExact:
		return s
	case passRstrip:
		return strings.TrimRightFunc(s, unicode.IsSpace)
	case passTrim:
		return strings.TrimSpace(s)
	default:
		return strings.TrimSpace(strings.Map(punctMap, s))
	}
}

func punctMap(r rune) rune {
	switch r {
	case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212', '\uFE58', '\uFE63', '\uFF0D':
		return '-'
	case '\u2018', '\u2019', '\u201A', '\u201B', '\u2032', '\uFF07':
		return '\''
	case '\u201C', '\u201D', '\u201E', '\u201F', '\u2033', '\uFF02':
		return '"'
	case '\u00A0', '\u2002', '\u2003', '\u2004', '\u2005', '\u2006', '\u2007', '\u2008', '\u2009', '\u200A',
		'\u202F', '\u205F', '\u3000', '\u1680':
		return ' '
	case '\u200B', '\uFEFF', '\u2060':
		return -1 // zero-width characters
	}
	return r
}

// seeker locates hunks in one file, caching normalised lines per pass.
type seeker struct {
	f    fileLines
	norm [numPasses][]string
}

func newSeeker(f fileLines) *seeker {
	s := &seeker{f: f}
	s.norm[passExact] = f.text
	return s
}

func (s *seeker) lines(pass int) []string {
	if s.norm[pass] == nil {
		n := make([]string, len(s.f.text))
		for i, t := range s.f.text {
			n[i] = normalize(t, pass)
		}
		s.norm[pass] = n
	}
	return s.norm[pass]
}

// matches returns every position >= from where pat matches in pass.
func (s *seeker) matches(pat []string, from, pass int, eof bool) []int {
	fl := s.lines(pass)
	np := make([]string, len(pat))
	for i, p := range pat {
		np[i] = normalize(p, pass)
	}
	last := len(fl) - len(np)
	start := from
	if eof {
		start = last
		if start < from {
			return nil
		}
	}
	var out []int
	for i := start; i <= last; i++ {
		ok := true
		for j := range np {
			if fl[i+j] != np[j] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, i)
		}
	}
	return out
}

// headerAnchors returns, for every occurrence of the first context line at
// or after from, the position just after the greedy chain of all context
// lines (each the first occurrence after the previous one). prefix allows a
// file line that starts with the context (git truncates headings).
func (s *seeker) headerAnchors(ctx []string, from int, prefix bool) []int {
	fl := s.lines(passPunct)
	eq := func(line, c string) bool {
		if prefix {
			return c != "" && strings.HasPrefix(line, c)
		}
		return line == c
	}
	nc := make([]string, len(ctx))
	for i, c := range ctx {
		nc[i] = normalize(c, passPunct)
	}
	var out []int
	for p := from; p < len(fl); p++ {
		if !eq(fl[p], nc[0]) {
			continue
		}
		q := p
		ok := true
		for _, c := range nc[1:] {
			q++
			for q < len(fl) && !eq(fl[q], c) {
				q++
			}
			if q >= len(fl) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, q)
		}
	}
	return out
}

func splitContext(c string) []string {
	if strings.TrimSpace(c) == "" {
		return nil
	}
	var out []string
	for _, l := range strings.Split(c, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// pickByHeader keeps the matches that are the first match at or after the
// end of some context chain. ok is false when no chain was found.
func (s *seeker) pickByHeader(cands []int, ctx []string, from int) ([]int, bool) {
	for _, prefix := range []bool{false, true} {
		anchors := s.headerAnchors(ctx, from, prefix)
		if len(anchors) == 0 {
			continue
		}
		seen := map[int]bool{}
		var out []int
		for _, a := range anchors {
			for _, m := range cands {
				if m >= a {
					if !seen[m] {
						seen[m] = true
						out = append(out, m)
					}
					break
				}
			}
		}
		if len(out) > 0 {
			return out, true
		}
	}
	return nil, false
}

// replacement replaces f.text[start:start+oldLen] using hunk lines.
type replacement struct {
	start, oldLen int
	lines         []Line // hunk lines (context lines are taken from the file)
	hunk          *Hunk
}

type hunkError struct {
	hunk    int // 1-based
	reason  string
	nearest string
}

// applyHunks applies hunks to old in order. unified enables line-number
// hints. It returns the new content and one error per failing hunk.
func applyHunks(old []byte, hunks []Hunk, unified bool) ([]byte, []hunkError) {
	f := splitFile(old)
	s := newSeeker(f)
	var (
		reps   []replacement
		errs   []hunkError
		cursor int
		drift  int
	)
	for hi := range hunks {
		h := &hunks[hi]
		pos, lines, oldLen, herr := s.locate(h, cursor, drift, unified)
		if herr != nil {
			herr.hunk = hi + 1
			errs = append(errs, *herr)
			continue
		}
		if unified && h.OldStart > 0 {
			exp := h.OldStart - 1
			if oldLen == 0 {
				exp = h.OldStart
			}
			drift = pos - exp
		}
		reps = append(reps, replacement{start: pos, oldLen: oldLen, lines: lines, hunk: h})
		cursor = pos + oldLen
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return assemble(f, reps, unified), nil
}

// oldNew splits hunk lines into the old side (context and removed) and the
// new side (context and added).
func oldNew(lines []Line) (old, nw []string) {
	for _, l := range lines {
		switch l.Kind {
		case ' ':
			old = append(old, l.Text)
			nw = append(nw, l.Text)
		case '-':
			old = append(old, l.Text)
		case '+':
			nw = append(nw, l.Text)
		}
	}
	return old, nw
}

// locate finds where hunk h applies. It returns the start line, the hunk
// lines to use (possibly without a trailing empty context line) and the
// number of old lines replaced.
func (s *seeker) locate(h *Hunk, cursor, drift int, unified bool) (int, []Line, int, *hunkError) {
	for _, k := range h.Lines {
		if k.Kind != ' ' && k.Kind != '-' && k.Kind != '+' {
			return 0, nil, 0, &hunkError{reason: fmt.Sprintf("invalid hunk line kind %q", k.Kind)}
		}
	}
	lines := h.Lines
	old, _ := oldNew(lines)
	ctx := splitContext(h.Context)
	if len(old) == 0 {
		pos, err := s.insertionPoint(h, ctx, cursor, drift, unified)
		if err != nil {
			return 0, nil, 0, err
		}
		return pos, lines, 0, nil
	}
	pos, herr := s.find(old, h, ctx, cursor, drift, unified)
	if herr != nil {
		// A trailing empty context line often stands for the file's final
		// newline; retry without it.
		if trimmed, ok := dropTrailingEmptyContext(lines); ok {
			o2, _ := oldNew(trimmed)
			if len(o2) == 0 {
				if p, err := s.insertionPoint(h, ctx, cursor, drift, unified); err == nil {
					return p, trimmed, 0, nil
				}
			} else if p, err := s.find(o2, h, ctx, cursor, drift, unified); err == nil {
				return p, trimmed, len(o2), nil
			}
		}
		return 0, nil, 0, herr
	}
	return pos, lines, len(old), nil
}

func dropTrailingEmptyContext(lines []Line) ([]Line, bool) {
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Kind != '+' {
			last = i
			break
		}
	}
	if last < 0 || lines[last].Kind != ' ' || strings.TrimSpace(lines[last].Text) != "" {
		return nil, false
	}
	out := make([]Line, 0, len(lines)-1)
	out = append(out, lines[:last]...)
	out = append(out, lines[last+1:]...)
	return out, true
}

func (s *seeker) insertionPoint(h *Hunk, ctx []string, cursor, drift int, unified bool) (int, *hunkError) {
	n := len(s.f.text)
	switch {
	case h.EndOfFile:
		return n, nil
	case unified:
		pos := h.OldStart + drift
		if h.OldStart == 0 {
			pos = 0
		}
		if pos < cursor || pos > n {
			return 0, &hunkError{reason: fmt.Sprintf("insertion point after line %d is outside the file (%d lines) or before the previous hunk", h.OldStart, n)}
		}
		return pos, nil
	case len(ctx) > 0:
		anchors := s.headerAnchors(ctx, cursor, false)
		if len(anchors) == 0 {
			anchors = s.headerAnchors(ctx, cursor, true)
		}
		switch len(anchors) {
		case 0:
			return 0, &hunkError{reason: fmt.Sprintf("context line %q not found", clip(ctx[len(ctx)-1])), nearest: s.nearest(ctx[len(ctx)-1:], cursor)}
		case 1:
			return anchors[0] + 1, nil
		default:
			return 0, &hunkError{reason: fmt.Sprintf("context %q is ambiguous: it occurs at lines %s", clip(ctx[len(ctx)-1]), lineList(anchors))}
		}
	default:
		// Pure addition without context: append at the end of the file.
		return n, nil
	}
}

func (s *seeker) find(old []string, h *Hunk, ctx []string, cursor, drift int, unified bool) (int, *hunkError) {
	for pass := range numPasses {
		cands := s.matches(old, cursor, pass, h.EndOfFile)
		if len(cands) == 0 {
			continue
		}
		if len(cands) == 1 {
			return cands[0], nil
		}
		if len(ctx) > 0 {
			if picked, ok := s.pickByHeader(cands, ctx, cursor); ok {
				if len(picked) == 1 {
					return picked[0], nil
				}
				cands = picked
			}
		}
		if unified && h.OldStart > 0 {
			exp := h.OldStart - 1 + drift
			best, bestD, tie := -1, 0, false
			for _, c := range cands {
				d := c - exp
				if d < 0 {
					d = -d
				}
				switch {
				case best < 0 || d < bestD:
					best, bestD, tie = c, d, false
				case d == bestD:
					tie = true
				}
			}
			if !tie {
				return best, nil
			}
		}
		hint := "add more context lines or an \"@@ <context>\" line to make it unique"
		if len(ctx) > 0 {
			hint = "the @@ context does not narrow it down to one location; add more context lines"
		}
		return 0, &hunkError{reason: fmt.Sprintf("hunk is ambiguous: its %d old line(s) match (%s) at lines %s; %s", len(old), passNames[pass], lineList(cands), hint)}
	}
	where := ""
	if cursor > 0 {
		where = fmt.Sprintf(" after line %d (the end of the previous hunk)", cursor)
	}
	if h.EndOfFile {
		where = " at the end of the file (*** End of File)"
	}
	reason := fmt.Sprintf("could not find the hunk's %d old line(s) (context and removed lines)%s", len(old), where)
	if d := s.firstDiff(old, cursor); d != "" {
		reason += "; " + d
	}
	return 0, &hunkError{reason: reason, nearest: s.nearest(old, cursor)}
}

// firstDiff describes the first old line that does not occur in the file
// at all, which is usually the mistake.
func (s *seeker) firstDiff(old []string, from int) string {
	fl := s.lines(passPunct)
	set := make(map[string]bool, len(fl))
	for _, l := range fl {
		set[l] = true
	}
	for _, o := range old {
		if !set[normalize(o, passPunct)] {
			return fmt.Sprintf("this line does not occur in the file: %q", clip(o))
		}
	}
	return ""
}

// nearest renders the region of the file that shares the most lines with
// pat (compared loosely), preferring positions after from.
func (s *seeker) nearest(pat []string, from int) string {
	fl := s.lines(passPunct)
	if len(fl) == 0 {
		return "(the file is empty)"
	}
	np := make([]string, len(pat))
	for i, p := range pat {
		np[i] = normalize(p, passPunct)
	}
	best, bestScore := -1, 0
	for i := 0; i < len(fl); i++ {
		score := 0
		for j := range np {
			if i+j < len(fl) && np[j] != "" && fl[i+j] == np[j] {
				score++
			}
		}
		if score > bestScore || (score == bestScore && score > 0 && best < from && i >= from) {
			best, bestScore = i, score
		}
	}
	if best < 0 {
		return ""
	}
	const maxLines = 12
	end := best + len(pat)
	if end > len(fl) {
		end = len(fl)
	}
	if end-best > maxLines {
		end = best + maxLines
	}
	var b strings.Builder
	fmt.Fprintf(&b, "lines %d-%d (%d of %d lines similar):\n", best+1, end, bestScore, len(pat))
	for i := best; i < end; i++ {
		fmt.Fprintf(&b, "%6d | %s\n", i+1, clipLine(s.f.text[i]))
	}
	return strings.TrimRight(b.String(), "\n")
}

func clipLine(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func lineList(pos []int) string {
	const max = 8
	var parts []string
	for i, p := range pos {
		if i == max {
			parts = append(parts, fmt.Sprintf("… (%d total)", len(pos)))
			break
		}
		parts = append(parts, fmt.Sprint(p+1))
	}
	return strings.Join(parts, ", ")
}

// assemble builds the new file from the original lines and replacements,
// keeping context lines byte-for-byte, giving added lines the dominant line
// ending and settling the trailing-newline state.
func assemble(f fileLines, reps []replacement, unified bool) []byte {
	eol := f.dominantEOL()
	var out fileLines
	n := len(f.text)
	trailing := true
	if n > 0 {
		trailing = f.hasTrailingNewline()
	}
	i := 0
	for _, r := range reps {
		for ; i < r.start; i++ {
			out.text = append(out.text, f.text[i])
			out.eol = append(out.eol, f.eol[i])
		}
		for _, l := range r.lines {
			switch l.Kind {
			case ' ':
				out.text = append(out.text, f.text[i])
				out.eol = append(out.eol, f.eol[i])
				i++
			case '-':
				i++
			case '+':
				out.text = append(out.text, l.Text)
				out.eol = append(out.eol, eol)
			}
		}
		if r.start+r.oldLen == n && unified {
			switch {
			case r.hunk.NewMissingNewline:
				trailing = false
			case r.hunk.OldMissingNewline:
				trailing = true
			}
		}
	}
	for ; i < n; i++ {
		out.text = append(out.text, f.text[i])
		out.eol = append(out.eol, f.eol[i])
	}
	for k := range out.eol {
		if out.eol[k] == "" {
			out.eol[k] = eol
		}
	}
	if m := len(out.eol); m > 0 && !trailing {
		out.eol[m-1] = ""
	}
	return out.bytes()
}
