package patcher

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

const devNull = "/dev/null"

var unifiedHunkRE = lazyre.New(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$`)

// maxHunkCount bounds the line counts accepted in a hunk header.
const maxHunkCount = 1 << 26

func parseUnified(lines []rawLine) (*Patch, error) {
	p := &Patch{Format: FormatUnified}
	i := 0
	for i < len(lines) {
		t := lines[i].text
		switch {
		case strings.HasPrefix(t, "diff --git "):
			fc, next, err := parseGitSection(lines, i)
			if err != nil {
				return nil, err
			}
			p.Files = append(p.Files, fc)
			i = next
		case strings.HasPrefix(t, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1].text, "+++ "):
			fc, next, err := parsePlainSection(lines, i)
			if err != nil {
				return nil, err
			}
			p.Files = append(p.Files, fc)
			i = next
		case strings.HasPrefix(t, "@@"):
			return nil, &ParseError{Line: lines[i].no, Msg: "hunk header without a preceding file header (--- / +++)"}
		case strings.HasPrefix(t, "Binary files ") || t == "GIT binary patch":
			return nil, &ParseError{Line: lines[i].no, Msg: "binary diffs are not supported"}
		default:
			// Preamble (commit message, mail headers, "Index:" lines) or
			// trailing text between file sections.
			i++
		}
	}
	if len(p.Files) == 0 {
		return nil, &ParseError{Line: lines[0].no, Msg: "no file changes found in unified diff"}
	}
	return p, nil
}

type sectionHeader struct {
	line                 int // first line of the section
	gitOld, gitNew       string
	gitOK                bool
	isNew, isDel         bool
	renameFrom, renameTo string
}

func parseGitSection(lines []rawLine, i int) (FileChange, int, error) {
	h := sectionHeader{line: lines[i].no}
	var err error
	h.gitOld, h.gitNew, h.gitOK, err = parseGitHeaderNames(lines[i].text[len("diff --git "):])
	if err != nil {
		return FileChange{}, 0, &ParseError{Line: lines[i].no, Msg: err.Error()}
	}
	i++
ext:
	for i < len(lines) {
		ln := lines[i]
		t := ln.text
		switch {
		case strings.HasPrefix(t, "old mode "), strings.HasPrefix(t, "new mode "):
			if err := checkGitMode(strings.TrimSpace(t[len("old mode "):])); err != nil {
				return FileChange{}, 0, &ParseError{Line: ln.no, Msg: err.Error()}
			}
		case strings.HasPrefix(t, "new file mode "):
			if err := checkGitMode(strings.TrimSpace(t[len("new file mode "):])); err != nil {
				return FileChange{}, 0, &ParseError{Line: ln.no, Msg: err.Error()}
			}
			h.isNew = true
		case strings.HasPrefix(t, "deleted file mode "):
			if err := checkGitMode(strings.TrimSpace(t[len("deleted file mode "):])); err != nil {
				return FileChange{}, 0, &ParseError{Line: ln.no, Msg: err.Error()}
			}
			h.isDel = true
		case strings.HasPrefix(t, "rename from "), strings.HasPrefix(t, "rename old "):
			name, err := parseHeaderName(afterPrefix(t, "rename from ", "rename old "))
			if err != nil {
				return FileChange{}, 0, &ParseError{Line: ln.no, Msg: err.Error()}
			}
			h.renameFrom = name
		case strings.HasPrefix(t, "rename to "), strings.HasPrefix(t, "rename new "):
			name, err := parseHeaderName(afterPrefix(t, "rename to ", "rename new "))
			if err != nil {
				return FileChange{}, 0, &ParseError{Line: ln.no, Msg: err.Error()}
			}
			h.renameTo = name
		case strings.HasPrefix(t, "copy from "), strings.HasPrefix(t, "copy to "):
			return FileChange{}, 0, &ParseError{Line: ln.no, Msg: "copy diffs are not supported"}
		case strings.HasPrefix(t, "similarity index "), strings.HasPrefix(t, "dissimilarity index "), strings.HasPrefix(t, "index "):
		case strings.HasPrefix(t, "Binary files "), t == "GIT binary patch":
			return FileChange{}, 0, &ParseError{Line: ln.no, Msg: "binary diffs are not supported"}
		default:
			break ext
		}
		i++
	}
	if h.isNew && h.isDel {
		return FileChange{}, 0, &ParseError{Line: h.line, Msg: "file section is both a new and a deleted file"}
	}
	if (h.renameFrom == "") != (h.renameTo == "") {
		return FileChange{}, 0, &ParseError{Line: h.line, Msg: "\"rename from\" and \"rename to\" must appear together"}
	}
	var (
		oldName, newName string
		hunks            []Hunk
		haveNames        bool
		namesLine        int
	)
	if i < len(lines) && strings.HasPrefix(lines[i].text, "--- ") {
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1].text, "+++ ") {
			return FileChange{}, 0, &ParseError{Line: lines[i].no + 1, Msg: "expected a \"+++\" line after \"---\""}
		}
		var err error
		if oldName, err = parseHeaderName(lines[i].text[4:]); err != nil {
			return FileChange{}, 0, &ParseError{Line: lines[i].no, Msg: err.Error()}
		}
		if newName, err = parseHeaderName(lines[i+1].text[4:]); err != nil {
			return FileChange{}, 0, &ParseError{Line: lines[i+1].no, Msg: err.Error()}
		}
		haveNames, namesLine = true, lines[i].no
		hunkStart := i + 2
		hunks, i, err = parseHunks(lines, hunkStart)
		if err != nil {
			return FileChange{}, 0, err
		}
		if len(hunks) == 0 {
			return FileChange{}, 0, &ParseError{Line: lineNo(lines, hunkStart), Msg: "expected an \"@@\" hunk header after \"+++\""}
		}
	}
	// git prefixes names with a/ and b/ unless --no-prefix was used, which
	// the "diff --git" line reveals.
	stripA := func(s string) string { return s }
	stripB := stripA
	prefixed := !h.gitOK || (strings.HasPrefix(h.gitOld, "a/") && strings.HasPrefix(h.gitNew, "b/"))
	if prefixed {
		stripA = func(s string) string { return strings.TrimPrefix(s, "a/") }
		stripB = func(s string) string { return strings.TrimPrefix(s, "b/") }
	}
	if haveNames {
		if oldName != devNull {
			oldName = stripA(oldName)
		}
		if newName != devNull {
			newName = stripB(newName)
		}
		if oldName == "" || newName == "" {
			return FileChange{}, 0, &ParseError{Line: namesLine, Msg: "empty file name in the \"---\"/\"+++\" lines"}
		}
	} else if h.gitOK {
		oldName, newName = stripA(h.gitOld), stripB(h.gitNew)
	}
	if h.renameFrom != "" {
		if oldName != devNull {
			oldName = h.renameFrom
		}
		if newName != devNull {
			newName = h.renameTo
		}
	}
	if oldName == "" && newName == "" {
		return FileChange{}, 0, &ParseError{Line: h.line, Msg: "cannot determine the file name from the \"diff --git\" line (no ---/+++ or rename lines)"}
	}
	switch {
	case h.isNew || oldName == devNull:
		if newName == devNull || newName == "" {
			return FileChange{}, 0, &ParseError{Line: h.line, Msg: "new file without a name"}
		}
		return buildUnifiedAdd(newName, hunks, h.line, i)
	case h.isDel || newName == devNull:
		if oldName == devNull || oldName == "" {
			return FileChange{}, 0, &ParseError{Line: h.line, Msg: "deleted file without a name"}
		}
		return buildUnifiedDelete(oldName, hunks, h.line, i)
	}
	if oldName == "" {
		oldName = newName
	}
	if newName == "" {
		newName = oldName
	}
	fc := FileChange{Op: OpUpdate, Path: oldName, Hunks: hunks}
	if newName != oldName {
		fc.MoveTo = newName
	}
	if len(hunks) == 0 && fc.MoveTo == "" {
		return FileChange{}, 0, &ParseError{Line: h.line, Msg: fmt.Sprintf("diff for %q has no content changes (mode-only changes are not supported)", oldName)}
	}
	return fc, i, nil
}

func parsePlainSection(lines []rawLine, i int) (FileChange, int, error) {
	header := lines[i].no
	oldName, err := parseHeaderName(lines[i].text[4:])
	if err != nil {
		return FileChange{}, 0, &ParseError{Line: lines[i].no, Msg: err.Error()}
	}
	newName, err := parseHeaderName(lines[i+1].text[4:])
	if err != nil {
		return FileChange{}, 0, &ParseError{Line: lines[i+1].no, Msg: err.Error()}
	}
	hunkStart := i + 2
	hunks, next, err := parseHunks(lines, hunkStart)
	if err != nil {
		return FileChange{}, 0, err
	}
	if len(hunks) == 0 {
		return FileChange{}, 0, &ParseError{Line: lineNo(lines, hunkStart), Msg: "expected an \"@@\" hunk header after \"+++\""}
	}
	hasA := oldName == devNull || strings.HasPrefix(oldName, "a/")
	hasB := newName == devNull || strings.HasPrefix(newName, "b/")
	if hasA && hasB && (strings.HasPrefix(oldName, "a/") || strings.HasPrefix(newName, "b/")) {
		if oldName != devNull {
			oldName = oldName[2:]
		}
		if newName != devNull {
			newName = newName[2:]
		}
	}
	switch {
	case oldName == "":
		return FileChange{}, 0, &ParseError{Line: header, Msg: "empty file name after the \"a/\" prefix"}
	case newName == "":
		return FileChange{}, 0, &ParseError{Line: lines[i+1].no, Msg: "empty file name after the \"b/\" prefix"}
	case oldName == devNull && newName == devNull:
		return FileChange{}, 0, &ParseError{Line: header, Msg: "both file names are /dev/null"}
	case oldName == devNull:
		return buildUnifiedAdd(newName, hunks, header, next)
	case newName == devNull:
		return buildUnifiedDelete(oldName, hunks, header, next)
	}
	return FileChange{Op: OpUpdate, Path: pickPlainName(oldName, newName), Hunks: hunks}, next, nil
}

// pickPlainName chooses the file to patch for a non-git diff whose old and
// new names differ (e.g. "foo.c.orig" vs "foo.c"), following patch(1): fewer
// path components, then the shorter base name, then the shorter name.
func pickPlainName(oldName, newName string) string {
	if oldName == newName {
		return oldName
	}
	co, cn := strings.Count(oldName, "/"), strings.Count(newName, "/")
	if co != cn {
		if co < cn {
			return oldName
		}
		return newName
	}
	bo, bn := len(path.Base(oldName)), len(path.Base(newName))
	if bo != bn {
		if bo < bn {
			return oldName
		}
		return newName
	}
	if len(oldName) < len(newName) {
		return oldName
	}
	return newName
}

func buildUnifiedAdd(name string, hunks []Hunk, header, next int) (FileChange, int, error) {
	var b strings.Builder
	noEOL := false
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Kind != '+' {
				return FileChange{}, 0, &ParseError{Line: header, Msg: fmt.Sprintf("new file %q: hunks may only contain added lines", name)}
			}
			b.WriteString(l.Text)
			b.WriteByte('\n')
		}
		noEOL = h.NewMissingNewline
	}
	content := b.String()
	if noEOL && strings.HasSuffix(content, "\n") {
		content = content[:len(content)-1]
	}
	return FileChange{Op: OpAdd, Path: name, Content: content}, next, nil
}

func buildUnifiedDelete(name string, hunks []Hunk, header, next int) (FileChange, int, error) {
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Kind != '-' {
				return FileChange{}, 0, &ParseError{Line: header, Msg: fmt.Sprintf("deleted file %q: hunks may only contain removed lines", name)}
			}
		}
	}
	return FileChange{Op: OpDelete, Path: name, Hunks: hunks}, next, nil
}

func lineNo(lines []rawLine, i int) int {
	if i < len(lines) {
		return lines[i].no
	}
	if len(lines) == 0 {
		return 0
	}
	return lines[len(lines)-1].no
}

func checkGitMode(m string) error {
	switch m {
	case "100644", "100755", "100664":
		return nil
	case "120000":
		return fmt.Errorf("symlink diffs are not supported")
	case "160000":
		return fmt.Errorf("submodule (gitlink) diffs are not supported")
	}
	return fmt.Errorf("unsupported file mode %q", m)
}

// parseHunks parses consecutive "@@" hunks starting at lines[i].
func parseHunks(lines []rawLine, i int) ([]Hunk, int, error) {
	var hunks []Hunk
	for i < len(lines) {
		t := lines[i].text
		if strings.HasPrefix(t, "@@@") {
			return nil, 0, &ParseError{Line: lines[i].no, Msg: "combined (merge) diffs are not supported"}
		}
		if !strings.HasPrefix(t, "@@") {
			break
		}
		h, counted, oldCount, newCount, err := parseHunkHeader(lines[i])
		if err != nil {
			return nil, 0, err
		}
		start := i + 1
		var next int
		ok := false
		if counted {
			next, ok = readCountedBody(lines, start, oldCount, newCount, &h)
		}
		if !ok {
			h.Lines, h.OldMissingNewline, h.NewMissingNewline = nil, false, false
			next = readDelimitedBody(lines, start, &h)
			if counted && oldCount > 0 && h.OldStart > 0 && !hasOldLines(h.Lines) {
				// "-l,s" with s > 0 starts at line l; a pure insertion
				// there goes after line l-1.
				h.OldStart--
			}
		}
		if len(h.Lines) == 0 {
			return nil, 0, &ParseError{Line: lines[i].no, Msg: "empty hunk"}
		}
		if h.OldMissingNewline || h.NewMissingNewline {
			h.EndOfFile = true
		}
		hunks = append(hunks, h)
		i = next
		// Blank separator lines between hunks.
		for i < len(lines) && lines[i].text == "" {
			i++
		}
	}
	return hunks, i, nil
}

func parseHunkHeader(ln rawLine) (h Hunk, counted bool, oldCount, newCount int, err error) {
	t := strings.TrimRight(ln.text, " \t")
	if t == "@@" || t == "@@ @@" || strings.HasPrefix(t, "@@ @@ ") {
		// Bare header without ranges: position unknown, body delimited by
		// the next header.
		if strings.HasPrefix(t, "@@ @@ ") {
			h.Context = strings.TrimSpace(t[len("@@ @@ "):])
		}
		return h, false, 0, 0, nil
	}
	m := unifiedHunkRE.FindStringSubmatch(t)
	if m == nil {
		return h, false, 0, 0, &ParseError{Line: ln.no, Msg: fmt.Sprintf("malformed hunk header %q (expected \"@@ -l,s +l,s @@\")", clip(t))}
	}
	num := func(s string, def int) (int, error) {
		if s == "" {
			return def, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n > maxHunkCount {
			return 0, &ParseError{Line: ln.no, Msg: fmt.Sprintf("invalid number %q in hunk header", s)}
		}
		return n, nil
	}
	if h.OldStart, err = num(m[1], 0); err != nil {
		return
	}
	if oldCount, err = num(m[2], 1); err != nil {
		return
	}
	if _, err = num(m[3], 0); err != nil {
		return
	}
	if newCount, err = num(m[4], 1); err != nil {
		return
	}
	if oldCount == 0 && newCount == 0 {
		return h, false, 0, 0, &ParseError{Line: ln.no, Msg: "hunk header with zero old and new line counts"}
	}
	h.Context = strings.TrimSpace(m[5])
	return h, true, oldCount, newCount, nil
}

// readCountedBody reads a hunk body using the header's line counts. ok is
// false when the body does not agree with the counts.
func readCountedBody(lines []rawLine, i, oldRem, newRem int, h *Hunk) (int, bool) {
	for i < len(lines) && (oldRem > 0 || newRem > 0) {
		t := lines[i].text
		if t == "" {
			t = " " // empty context line whose leading space was stripped
		}
		switch t[0] {
		case ' ':
			if oldRem == 0 || newRem == 0 {
				return 0, false
			}
			oldRem--
			newRem--
		case '-':
			if oldRem == 0 {
				return 0, false
			}
			oldRem--
		case '+':
			if newRem == 0 {
				return 0, false
			}
			newRem--
		case '\\':
			if !applyNoNewline(h) {
				return 0, false
			}
			i++
			continue
		default:
			return 0, false
		}
		h.Lines = append(h.Lines, Line{Kind: t[0], Text: t[1:]})
		i++
	}
	if oldRem > 0 || newRem > 0 {
		return 0, false
	}
	if i < len(lines) && strings.HasPrefix(lines[i].text, "\\") {
		if !applyNoNewline(h) {
			return 0, false
		}
		i++
	}
	// More hunk lines than the header announced? (Blank separator lines
	// are skipped; the first non-blank line must not be hunk content.)
	j := i
	for j < len(lines) && lines[j].text == "" {
		j++
	}
	if j < len(lines) {
		t := lines[j].text
		if t[0] == ' ' || t[0] == '+' || t[0] == '\\' || (t[0] == '-' && t != "-- " && !isFileHeaderAt(lines, j)) {
			return 0, false
		}
	}
	return i, true
}

// readDelimitedBody reads hunk lines up to the next hunk or file header.
func readDelimitedBody(lines []rawLine, i int, h *Hunk) int {
	end := i
	for end < len(lines) {
		t := lines[end].text
		if strings.HasPrefix(t, "@@") || strings.HasPrefix(t, "diff ") || isFileHeaderAt(lines, end) || t == "-- " {
			break
		}
		if t == "" || t[0] == ' ' || t[0] == '-' || t[0] == '+' || t[0] == '\\' {
			end++
			continue
		}
		break
	}
	next := end
	for end > i && lines[end-1].text == "" {
		end-- // trailing blank lines are separators
	}
	for _, ln := range lines[i:end] {
		t := ln.text
		if t == "" {
			t = " "
		}
		if t[0] == '\\' {
			applyNoNewline(h)
			continue
		}
		h.Lines = append(h.Lines, Line{Kind: t[0], Text: t[1:]})
	}
	return next
}

func hasOldLines(lines []Line) bool {
	for _, l := range lines {
		if l.Kind != '+' {
			return true
		}
	}
	return false
}

func applyNoNewline(h *Hunk) bool {
	if len(h.Lines) == 0 {
		return false
	}
	switch h.Lines[len(h.Lines)-1].Kind {
	case ' ':
		h.OldMissingNewline, h.NewMissingNewline = true, true
	case '-':
		h.OldMissingNewline = true
	case '+':
		h.NewMissingNewline = true
	}
	return true
}

func isFileHeaderAt(lines []rawLine, i int) bool {
	return strings.HasPrefix(lines[i].text, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1].text, "+++ ")
}

// parseHeaderName parses the name of a ---/+++/rename line: a C-quoted
// string, or the text up to a tab (timestamp separator).
func parseHeaderName(s string) (string, error) {
	if strings.HasPrefix(s, `"`) {
		name, _, err := unquoteC(s)
		if err != nil {
			return "", err
		}
		if name == "" {
			return "", fmt.Errorf("empty file name")
		}
		return name, nil
	}
	if i := strings.IndexByte(s, '\t'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, " ")
	if s == "" {
		return "", fmt.Errorf("empty file name")
	}
	return s, nil
}

// parseGitHeaderNames splits the names of a "diff --git A B" line. ok is false
// when unquoted names containing spaces cannot be split unambiguously.
func parseGitHeaderNames(s string) (a, b string, ok bool, err error) {
	if strings.HasPrefix(s, `"`) {
		a, rest, err := unquoteC(s)
		if err != nil {
			return "", "", false, err
		}
		rest = strings.TrimLeft(rest, " ")
		if strings.HasPrefix(rest, `"`) {
			b, _, err = unquoteC(rest)
			if err != nil {
				return "", "", false, err
			}
		} else {
			b = rest
		}
		return a, b, a != "" && b != "", nil
	}
	if i := strings.Index(s, ` "`); i >= 0 {
		b, _, err := unquoteC(s[i+1:])
		if err == nil {
			return s[:i], b, true, nil
		}
	}
	// Both unquoted: prefer the split where both names are equal after
	// removing their prefixes (the common case, and the only one git cannot
	// express unambiguously with spaces).
	var cands [][2]string
	for k := 0; k < len(s); k++ {
		if s[k] != ' ' {
			continue
		}
		x, y := s[:k], s[k+1:]
		if x == "" || y == "" {
			continue
		}
		if stripGitPrefix(x) == stripGitPrefix(y) {
			return x, y, true, nil
		}
		if strings.HasPrefix(y, "b/") {
			cands = append(cands, [2]string{x, y})
		}
	}
	if len(cands) == 1 {
		return cands[0][0], cands[0][1], true, nil
	}
	return "", "", false, nil
}

func stripGitPrefix(s string) string {
	if len(s) > 2 && s[1] == '/' {
		return s[2:]
	}
	return s
}

// unquoteC decodes a git/C-style quoted string starting at s[0] == '"'.
func unquoteC(s string) (val, rest string, err error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			i++
			if i >= len(s) {
				return "", "", fmt.Errorf("unterminated escape in quoted name")
			}
			switch e := s[i]; e {
			case 'a':
				b.WriteByte('\a')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'v':
				b.WriteByte('\v')
			case '\\', '"':
				b.WriteByte(e)
			case '0', '1', '2', '3':
				if i+2 >= len(s) || !isOctal(s[i+1]) || !isOctal(s[i+2]) {
					return "", "", fmt.Errorf("invalid octal escape in quoted name")
				}
				b.WriteByte((e-'0')<<6 | (s[i+1]-'0')<<3 | (s[i+2] - '0'))
				i += 2
			default:
				return "", "", fmt.Errorf("invalid escape \\%c in quoted name", e)
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", "", fmt.Errorf("unterminated quoted name")
}

// afterPrefix returns s without the first of prefixes it starts with.
func afterPrefix(s string, prefixes ...string) string {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return s[len(p):]
		}
	}
	return s
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// quoteC quotes a name the way git does when it contains special bytes.
func quoteC(s string) string {
	need := false
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			need = true
			break
		}
	}
	if !need {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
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
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
