package bridge

import (
	"bytes"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// readLimited reads at most limit bytes of a file and reports whether the
// file was longer. sizeHint (the size from a prior stat, 0 if unknown) sizes
// the buffer so a typical file is read in one call.
func readLimited(name string, limit int, sizeHint int64) ([]byte, bool, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	size := 512
	if sizeHint > 0 {
		size = int(min(sizeHint, int64(limit))) + 1
	}
	data := make([]byte, 0, size)
	for len(data) <= limit {
		if len(data) == cap(data) {
			data = append(data, 0)[:len(data)]
		}
		n, err := f.Read(data[len(data):min(cap(data), limit+1)])
		data = data[:len(data)+n]
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	if len(data) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

// isBinary reports NUL bytes in the first 8 KiB.
func isBinary(b []byte) bool {
	if len(b) > 8192 {
		b = b[:8192]
	}
	return bytes.IndexByte(b, 0) >= 0
}

var privateKeyRE = lazyre.New(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----\r?\n.{32,}?-----END [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)

// hasPrivateKey reports a complete PEM / OpenSSH / PGP private key block (a
// document that merely names the header is not flagged).
func hasPrivateKey(b []byte) bool {
	return bytes.Contains(b, []byte("PRIVATE KEY")) && privateKeyRE.Match(b)
}

// decode turns file bytes into normalised text: valid UTF-8, LF line
// endings, no BOM, no control or invisible formatting characters. When the
// file was cut at the read limit the partial last line is dropped.
func decode(b []byte, cut bool) string {
	if cut {
		if i := bytes.LastIndexByte(b, '\n'); i > 0 {
			b = b[:i]
		}
	}
	return sanitize(string(b))
}

// sanitize normalises line endings and strips ANSI escapes, C0/C1 control
// characters (except tab and newline) and invisible formatting characters
// that can hide or reorder text (bidi controls, zero-width spaces, Unicode
// tag characters, BOMs).
func sanitize(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if strings.ContainsRune(s, '\r') {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	if strings.ContainsRune(s, 0x1b) {
		s = textutil.StripANSI(s)
	}
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf || (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		case r == 0x2028 || r == 0x2029:
			b.WriteByte('\n')
		case invisible(r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// invisible reports characters that render as nothing (or only change how
// neighbours render) and can hide text from a human reviewer: bidi controls,
// zero-width and filler characters, invisible operators, variation
// selectors and Unicode tags. ZWNJ and ZWJ (U+200C, U+200D) are kept: they
// are needed to spell words in several scripts and to compose emoji.
func invisible(r rune) bool {
	switch {
	case r == 0x00AD, // soft hyphen
		r == 0x034F,              // combining grapheme joiner
		r == 0x061C,              // Arabic letter mark
		r == 0x115F, r == 0x1160, // Hangul choseong/jungseong fillers
		r == 0x3164, r == 0xFFA0, // Hangul fillers
		r == 0x180E,              // Mongolian vowel separator
		r == 0x200B,              // zero-width space
		r == 0x200E, r == 0x200F, // LRM, RLM
		r == 0xFEFF: // BOM / zero-width no-break space
		return true
	case r >= 0x17B4 && r <= 0x17B5, // Khmer inherent vowels
		r >= 0x180B && r <= 0x180D, r == 0x180F, // Mongolian variation selectors
		r >= 0x202A && r <= 0x202E,   // bidi embeddings and overrides
		r >= 0x2060 && r <= 0x2064,   // word joiner, invisible operators
		r >= 0x2066 && r <= 0x206F,   // bidi isolates, deprecated format characters
		r >= 0xFE00 && r <= 0xFE0F,   // variation selectors
		r >= 0xFFF9 && r <= 0xFFFB,   // interlinear annotation
		r >= 0xE0000 && r <= 0xE007F, // tags
		r >= 0xE0100 && r <= 0xE01EF: // variation selectors supplement
		return true
	}
	return false
}

// sanitizeLine is sanitize for single-line values (paths, names): newlines
// and tabs become spaces.
func sanitizeLine(s string) string {
	s = sanitize(s)
	if strings.ContainsAny(s, "\n\t") {
		s = strings.NewReplacer("\n", " ", "\t", " ").Replace(s)
	}
	return s
}

// capPathLeft shortens a slash path to max bytes by dropping leading
// components, so the file name survives ("…/pkg/CLAUDE.md"). A file name
// longer than max keeps its end.
func capPathLeft(p string, max int) string {
	const ell = "…"
	if len(p) <= max {
		return p
	}
	if max <= len(ell) {
		return capLine(p, max)
	}
	tail := p[len(p)-(max-len(ell)):]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	if i := strings.IndexByte(tail, '/'); i >= 0 && i < len(tail)-1 {
		tail = tail[i:]
	}
	return ell + tail
}

// collapseSpace joins all whitespace runs into single spaces.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// capLine shortens a single-line value to max bytes with an ellipsis.
func capLine(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	ell := "…"
	if max <= len(ell) {
		ell = ""
	}
	n := max - len(ell)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ell
}

// tidy trims trailing whitespace on every line, drops leading blank lines
// and collapses runs of blank lines to one.
func tidy(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			if len(out) == 0 {
				continue
			}
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// fenceOpen returns the fence marker when line opens a fenced code block.
func fenceOpen(line string) string {
	t := strings.TrimRight(line, "\n")
	indent := len(t) - len(strings.TrimLeft(t, " "))
	if indent > 3 {
		return ""
	}
	t = t[indent:]
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return ""
	}
	c := t[0]
	n := 0
	for n < len(t) && t[n] == c {
		n++
	}
	if n < 3 {
		return ""
	}
	if c == '`' && strings.ContainsRune(t[n:], '`') {
		return ""
	}
	return t[:n]
}

// fenceCloses reports whether line closes a fence opened with marker.
func fenceCloses(line, marker string) bool {
	t := strings.TrimRight(line, " \t\n")
	indent := len(t) - len(strings.TrimLeft(t, " "))
	if indent > 3 {
		return false
	}
	t = t[indent:]
	n := 0
	for n < len(t) && t[n] == marker[0] {
		n++
	}
	return n >= len(marker) && n == len(t)
}

// codeSpanEnd returns the index just past the code span starting at s[i]
// (a backtick run), or -1 when the run is not closed on this line.
func codeSpanEnd(s string, i int) (runLen, end int) {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	j := i + n
	for j < len(s) {
		k := strings.IndexByte(s[j:], '`')
		if k < 0 {
			return n, -1
		}
		k += j
		m := 0
		for k+m < len(s) && s[k+m] == '`' {
			m++
		}
		if m == n {
			return n, k + m
		}
		j = k + m
	}
	return n, -1
}

// stripHTMLComments removes <!-- ... --> outside fenced code blocks and code
// spans. An unterminated comment hides the rest of the file, as it does when
// the Markdown is rendered.
func stripHTMLComments(s string) string {
	if !strings.Contains(s, "<!--") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	inComment := false
	fence := ""
	for _, line := range strings.SplitAfter(s, "\n") {
		if inComment {
			end := strings.Index(line, "-->")
			if end < 0 {
				continue
			}
			line = line[end+3:]
			inComment = false
			out.WriteString(stripInlineComments(line, &inComment))
			continue
		}
		if fence != "" {
			out.WriteString(line)
			if fenceCloses(line, fence) {
				fence = ""
			}
			continue
		}
		if f := fenceOpen(line); f != "" {
			fence = f
			out.WriteString(line)
			continue
		}
		out.WriteString(stripInlineComments(line, &inComment))
	}
	return out.String()
}

func stripInlineComments(line string, inComment *bool) string {
	if !strings.Contains(line, "<!--") {
		return line
	}
	var b strings.Builder
	for i := 0; i < len(line); {
		switch {
		case line[i] == '`':
			n, end := codeSpanEnd(line, i)
			if end < 0 {
				b.WriteString(line[i : i+n])
				i += n
				continue
			}
			b.WriteString(line[i:end])
			i = end
		case strings.HasPrefix(line[i:], "<!--"):
			end := strings.Index(line[i+4:], "-->")
			if end < 0 {
				*inComment = true
				if strings.HasSuffix(line, "\n") {
					b.WriteByte('\n')
				}
				return b.String()
			}
			i += 4 + end + 3
		default:
			b.WriteByte(line[i])
			i++
		}
	}
	return b.String()
}

// maskCode returns the lines of s with fenced code blocks emptied and code
// spans replaced by spaces, so token scanners see only prose. Line count and
// byte offsets within each line are preserved.
func maskCode(s string) []string {
	lines := strings.Split(s, "\n")
	fence := ""
	for i, line := range lines {
		if fence != "" {
			if fenceCloses(line, fence) {
				fence = ""
			}
			lines[i] = ""
			continue
		}
		if f := fenceOpen(line); f != "" {
			fence = f
			lines[i] = ""
			continue
		}
		if !strings.ContainsRune(line, '`') {
			continue
		}
		b := []byte(line)
		for j := 0; j < len(b); {
			if b[j] != '`' {
				j++
				continue
			}
			n, end := codeSpanEnd(line, j)
			if end < 0 {
				j += n
				continue
			}
			for k := j; k < end; k++ {
				b[k] = ' '
			}
			j = end
		}
		lines[i] = string(b)
	}
	return lines
}

var tagLookalikeRE = lazyre.New(`(?i)<(\s*/?\s*)(repo-instructions|imported)`)

// neutralize escapes text that looks like the bridge's own framing tags so
// file content cannot close a block early or forge another source.
func neutralize(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	return tagLookalikeRE.ReplaceAllString(s, "&lt;$1$2")
}

var attrReplacer = strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;")

// attr escapes a value for a framing-tag attribute.
func attr(s string) string { return attrReplacer.Replace(sanitizeLine(s)) }

// normForHash is the form content is compared and hashed in.
func normForHash(s string) string { return strings.TrimSpace(tidy(s)) }

// frontmatter is the subset of YAML frontmatter the bridge reads.
type frontmatter map[string]fmValue

type fmValue struct {
	scalar string
	list   []string
	isList bool
}

func (f frontmatter) str(key string) string {
	if f == nil {
		return ""
	}
	v := f[key]
	if v.isList {
		return strings.Join(v.list, ", ")
	}
	return v.scalar
}

// strs returns a list value, or a scalar split on top-level commas.
func (f frontmatter) strs(key string) []string {
	if f == nil {
		return nil
	}
	v, ok := f[key]
	if !ok {
		return nil
	}
	var items []string
	if v.isList {
		items = v.list
	} else {
		for _, p := range splitTopLevel(v.scalar, ',') {
			items = append(items, scalarValue(strings.TrimSpace(p)))
		}
	}
	var out []string
	for _, it := range items {
		if it = strings.TrimSpace(it); it != "" {
			out = append(out, it)
		}
	}
	return out
}

func (f frontmatter) has(key string) bool {
	if f == nil {
		return false
	}
	_, ok := f[key]
	return ok
}

// splitFrontmatter separates a leading YAML frontmatter block ("---" line,
// content, "---" or "..." line) from the body. Text without a complete block
// is returned unchanged with a nil frontmatter.
func splitFrontmatter(s string) (frontmatter, string) {
	first, rest, ok := strings.Cut(s, "\n")
	if !ok || strings.TrimRight(first, " \t") != "---" {
		return nil, s
	}
	lines := strings.Split(rest, "\n")
	for i, l := range lines {
		if i > 400 {
			break
		}
		t := strings.TrimRight(l, " \t")
		if t == "---" || t == "..." {
			return parseYAMLSubset(lines[:i]), strings.Join(lines[i+1:], "\n")
		}
	}
	return nil, s
}

var yamlKeyRE = lazyre.New(`^([A-Za-z_][A-Za-z0-9_.-]*)\s*:(?:[ \t]+(.*?))?[ \t]*$`)

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

func isListItem(t string) bool { return t == "-" || strings.HasPrefix(t, "- ") }

// parseYAMLSubset reads top-level keys with plain, quoted, block-scalar
// (| and >), flow-list ([a, b]) and block-list values. Nested mappings are
// skipped; malformed lines are ignored rather than rejected.
func parseYAMLSubset(lines []string) frontmatter {
	fm := frontmatter{}
	for i := 0; i < len(lines); {
		line := lines[i]
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || indentOf(line) > 0 {
			i++
			continue
		}
		m := yamlKeyRE.FindStringSubmatch(line)
		i++
		if m == nil {
			continue
		}
		key := strings.ToLower(m[1])
		v := strings.TrimSpace(m[2])
		if strings.HasPrefix(v, "#") {
			// "key: # comment": the value (often a block list) follows.
			v = ""
		}
		switch {
		case v == "":
			var items []string
			isList := false
			for i < len(lines) {
				l := lines[i]
				lt := strings.TrimSpace(l)
				if lt == "" || strings.HasPrefix(lt, "#") {
					i++
					continue
				}
				if isListItem(lt) {
					isList = true
					items = append(items, scalarValue(strings.TrimSpace(strings.TrimPrefix(lt, "-"))))
					i++
					continue
				}
				if indentOf(l) == 0 {
					break
				}
				i++
			}
			fm[key] = fmValue{list: items, isList: isList}
		case v[0] == '[':
			flow := v
			for !strings.Contains(flow, "]") && i < len(lines) {
				flow += " " + strings.TrimSpace(lines[i])
				i++
			}
			inner := strings.TrimPrefix(flow, "[")
			if j := strings.LastIndexByte(inner, ']'); j >= 0 {
				inner = inner[:j]
			}
			var items []string
			for _, p := range splitTopLevel(inner, ',') {
				if p = scalarValue(strings.TrimSpace(p)); p != "" {
					items = append(items, p)
				}
			}
			fm[key] = fmValue{list: items, isList: true}
		case v[0] == '|' || v[0] == '>':
			folded := v[0] == '>'
			var block []string
			indent := -1
			for i < len(lines) {
				l := lines[i]
				if strings.TrimSpace(l) == "" {
					block = append(block, "")
					i++
					continue
				}
				in := indentOf(l)
				if in == 0 {
					break
				}
				if indent < 0 {
					indent = in
				}
				block = append(block, l[min(in, indent):])
				i++
			}
			fm[key] = fmValue{scalar: joinBlockScalar(block, folded)}
		default:
			val := scalarValue(v)
			if v[0] != '"' && v[0] != '\'' {
				for i < len(lines) {
					l := lines[i]
					lt := strings.TrimSpace(l)
					if lt == "" || indentOf(l) == 0 || isListItem(lt) {
						break
					}
					val += " " + stripYAMLComment(lt)
					i++
				}
			}
			fm[key] = fmValue{scalar: val}
		}
	}
	return fm
}

func joinBlockScalar(lines []string, folded bool) string {
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if !folded {
		return strings.Join(lines, "\n")
	}
	var b strings.Builder
	for i, l := range lines {
		switch {
		case l == "":
			b.WriteByte('\n')
		case i > 0 && lines[i-1] != "":
			b.WriteByte(' ')
			b.WriteString(strings.TrimSpace(l))
		default:
			b.WriteString(strings.TrimSpace(l))
		}
	}
	return b.String()
}

// scalarValue reads a YAML scalar: a single- or double-quoted string up to
// its closing quote (anything after it, such as a comment, is ignored), or a
// plain value without its trailing comment. In double-quoted values only \"
// and \\ are unescaped so Windows paths survive.
func scalarValue(v string) string {
	if v == "" {
		return ""
	}
	var b strings.Builder
	switch v[0] {
	case '\'':
		for i := 1; i < len(v); i++ {
			if v[i] == '\'' {
				if i+1 < len(v) && v[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return b.String()
			}
			b.WriteByte(v[i])
		}
		return b.String()
	case '"':
		for i := 1; i < len(v); i++ {
			c := v[i]
			if c == '\\' && i+1 < len(v) && (v[i+1] == '"' || v[i+1] == '\\') {
				b.WriteByte(v[i+1])
				i++
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		return b.String()
	}
	return stripYAMLComment(v)
}

func stripYAMLComment(v string) string {
	if strings.HasPrefix(v, "#") {
		return ""
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}
