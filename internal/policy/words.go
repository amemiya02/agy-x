package policy

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Per-byte provenance flags of an expanded shell word.
const (
	mLit    byte = 1 << iota // unquoted literal: brace, tilde and glob expansion apply
	mExp                     // unquoted expansion result: field splitting and globbing apply
	mDyn                     // placeholder for a value that cannot be resolved statically
	mAlt                     // with mDyn: a plausible literal value (e.g. ${X:-git})
	mBreak                   // hard field break (elements of "$@")
	mQuoted                  // came from a quoted or escaped context
	mEmpty                   // sentinel for an empty quoted string ("" or '')
)

const (
	maxBraceFields = 128
	maxFields      = 4096
)

// wfield is one fully expanded word plus provenance for every byte.
type wfield struct {
	s        string
	mask     []byte
	quoted   bool
	download bool // contains the output of a network download (curl/wget substitution)
}

// qf builds a field whose bytes are all literal and quoted (no special meaning).
func qf(s string) wfield {
	m := make([]byte, len(s))
	for i := range m {
		m[i] = mQuoted
	}
	return wfield{s: s, mask: m, quoted: true}
}

// litf builds an unquoted literal field (eligible for globbing).
func litf(s string) wfield {
	m := make([]byte, len(s))
	for i := range m {
		m[i] = mLit
	}
	return wfield{s: s, mask: m}
}

func (f wfield) dyn() bool {
	for _, m := range f.mask {
		if m&mDyn != 0 {
			return true
		}
	}
	return false
}

func isGlobByte(c byte) bool { return c == '*' || c == '?' || c == '[' }

// hasGlob reports whether the field contains an active (unquoted) glob character.
// A lone "[" without a closing "]" is literal (the test builtin "[").
func (f wfield) hasGlob() bool {
	for i := 0; i < len(f.s); i++ {
		if f.mask[i]&(mLit|mExp) == 0 {
			continue
		}
		switch f.s[i] {
		case '*', '?':
			return true
		case '[':
			if j := strings.IndexByte(f.s[i+1:], ']'); j > 0 {
				return true
			}
		}
	}
	return false
}

// worst is the value with every unresolved expansion replaced by the empty
// string (the classic `rm -rf "$UNSET"/` failure mode).
func (f wfield) worst() string {
	var b strings.Builder
	for i := 0; i < len(f.s); i++ {
		if f.mask[i]&mDyn != 0 && f.mask[i]&mAlt == 0 {
			continue
		}
		b.WriteByte(f.s[i])
	}
	return b.String()
}

// pattern renders the field as a glob: unresolved spans become "*", active
// glob characters stay, and quoted glob characters are escaped.
func (f wfield) pattern() string {
	var b strings.Builder
	prevStar := false
	for i := 0; i < len(f.s); i++ {
		m := f.mask[i]
		c := f.s[i]
		if m&mDyn != 0 && m&mAlt == 0 {
			if !prevStar {
				b.WriteByte('*')
				prevStar = true
			}
			continue
		}
		prevStar = false
		if (isGlobByte(c) || c == ']' || c == '\\') && m&(mLit|mExp) == 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// fbuilder accumulates the parts of one shell word.
type fbuilder struct {
	b        []byte
	m        []byte
	download bool
}

func (fb *fbuilder) add(s string, mask byte) {
	fb.b = append(fb.b, s...)
	for i := 0; i < len(s); i++ {
		fb.m = append(fb.m, mask)
	}
}

func (fb *fbuilder) addByte(c, mask byte) {
	fb.b = append(fb.b, c)
	fb.m = append(fb.m, mask)
}

func (fb *fbuilder) addEmptyQuoted() { fb.addByte(0, mQuoted|mEmpty) }

func (fb *fbuilder) addDyn(placeholder string) { fb.add(placeholder, mDyn) }

func (fb *fbuilder) empty() bool { return len(fb.b) == 0 }

func (fb *fbuilder) reset() {
	fb.b = fb.b[:0]
	fb.m = fb.m[:0]
	fb.download = false
}

// fields performs field splitting, brace expansion and tilde expansion.
func (fb *fbuilder) fields(home string, braces bool) []wfield {
	var raw []rawField
	cur := rawField{}
	started := false
	flush := func() {
		if started {
			raw = append(raw, cur)
		}
		cur = rawField{}
		started = false
	}
	for i := 0; i < len(fb.b); i++ {
		c, m := fb.b[i], fb.m[i]
		if m&mBreak != 0 {
			flush()
			continue
		}
		if m&mExp != 0 && m&mQuoted == 0 && (c == ' ' || c == '\t' || c == '\n') {
			flush()
			continue
		}
		started = true
		cur.b = append(cur.b, c)
		cur.m = append(cur.m, m)
	}
	flush()
	var out []wfield
	for _, rf := range raw {
		var parts []rawField
		if braces {
			parts = braceExpand(rf, 0)
		} else {
			parts = []rawField{rf}
		}
		for _, p := range parts {
			f := p.finish(home)
			if f.s == "" && !f.quoted {
				continue // unquoted empty expansions vanish
			}
			f.download = fb.download
			out = append(out, f)
			if len(out) >= maxFields {
				return out
			}
		}
	}
	return out
}

type rawField struct {
	b []byte
	m []byte
}

func (rf rawField) finish(home string) wfield {
	quoted := false
	b := make([]byte, 0, len(rf.b))
	m := make([]byte, 0, len(rf.m))
	for i := range rf.b {
		if rf.m[i]&mQuoted != 0 {
			quoted = true
		}
		if rf.m[i]&mEmpty != 0 {
			continue
		}
		b = append(b, rf.b[i])
		m = append(m, rf.m[i])
	}
	// Tilde expansion: unquoted leading "~" alone or followed by "/".
	if home != "" && len(b) > 0 && b[0] == '~' && m[0]&mLit != 0 && (len(b) == 1 || b[1] == '/') {
		nb := append([]byte(home), b[1:]...)
		nm := make([]byte, len(home), len(nb))
		for i := range nm {
			nm[i] = mQuoted
		}
		nm = append(nm, m[1:]...)
		b, m = nb, nm
	}
	return wfield{s: string(b), mask: m, quoted: quoted}
}

// braceExpand expands the first unquoted {a,b} or {x..y} group recursively.
func braceExpand(rf rawField, depth int) []rawField {
	if depth > 8 {
		return []rawField{rf}
	}
	n := len(rf.b)
	for i := 0; i < n; i++ {
		if rf.b[i] != '{' || rf.m[i]&mLit == 0 {
			continue
		}
		// Find the matching close brace and top-level commas.
		level := 0
		var commas []int
		closeAt := -1
		for j := i + 1; j < n; j++ {
			if rf.m[j]&mLit == 0 {
				continue
			}
			switch rf.b[j] {
			case '{':
				level++
			case '}':
				if level == 0 {
					closeAt = j
				} else {
					level--
				}
			case ',':
				if level == 0 {
					commas = append(commas, j)
				}
			}
			if closeAt >= 0 {
				break
			}
		}
		if closeAt < 0 {
			return []rawField{rf}
		}
		var alts []rawField
		if len(commas) > 0 {
			start := i + 1
			for _, c := range append(commas, closeAt) {
				alts = append(alts, rawField{b: rf.b[start:c], m: rf.m[start:c]})
				start = c + 1
			}
		} else if seq := braceSequence(string(rf.b[i+1 : closeAt])); seq != nil {
			for _, s := range seq {
				mm := make([]byte, len(s))
				for k := range mm {
					mm[k] = mLit
				}
				alts = append(alts, rawField{b: []byte(s), m: mm})
			}
		} else {
			continue
		}
		prefix := rawField{b: rf.b[:i], m: rf.m[:i]}
		suffix := rawField{b: rf.b[closeAt+1:], m: rf.m[closeAt+1:]}
		var out []rawField
		for _, a := range alts {
			joined := rawField{
				b: append(append(append([]byte{}, prefix.b...), a.b...), suffix.b...),
				m: append(append(append([]byte{}, prefix.m...), a.m...), suffix.m...),
			}
			out = append(out, braceExpand(joined, depth+1)...)
			if len(out) >= maxBraceFields {
				return out[:maxBraceFields]
			}
		}
		return out
	}
	return []rawField{rf}
}

// braceSequence expands {1..5}, {a..e} and {1..10..2}.
func braceSequence(s string) []string {
	parts := strings.Split(s, "..")
	if len(parts) != 2 && len(parts) != 3 {
		return nil
	}
	step := 1
	if len(parts) == 3 {
		v, err := strconv.Atoi(parts[2])
		if err != nil || v == 0 {
			return nil
		}
		if v < 0 {
			v = -v
		}
		step = v
	}
	if a, errA := strconv.Atoi(parts[0]); errA == nil {
		b, errB := strconv.Atoi(parts[1])
		if errB != nil {
			return nil
		}
		var out []string
		if a <= b {
			for v := a; v <= b && len(out) < maxBraceFields; v += step {
				out = append(out, strconv.Itoa(v))
			}
		} else {
			for v := a; v >= b && len(out) < maxBraceFields; v -= step {
				out = append(out, strconv.Itoa(v))
			}
		}
		return out
	}
	if len(parts[0]) == 1 && len(parts[1]) == 1 {
		a, b := parts[0][0], parts[1][0]
		var out []string
		if a <= b {
			for v := int(a); v <= int(b); v += step {
				out = append(out, string(rune(v)))
			}
		} else {
			for v := int(a); v >= int(b); v -= step {
				out = append(out, string(rune(v)))
			}
		}
		return out
	}
	return nil
}

// decodeANSIC decodes the body of a bash $'...' string.
func decodeANSIC(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch e := s[i]; e {
		case 'a':
			b.WriteByte(7)
		case 'b':
			b.WriteByte(8)
		case 'e', 'E':
			b.WriteByte(27)
		case 'f':
			b.WriteByte(12)
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte(11)
		case '\\', '\'', '"', '?':
			b.WriteByte(e)
		case 'c':
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i] & 0x1f)
			}
		case 'x', 'u', 'U':
			maxDigits := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
			j := i + 1
			for j < len(s) && j-(i+1) < maxDigits && isHex(s[j]) {
				j++
			}
			if j == i+1 {
				b.WriteByte('\\')
				b.WriteByte(e)
				continue
			}
			v, _ := strconv.ParseUint(s[i+1:j], 16, 32)
			if e == 'x' {
				b.WriteByte(byte(v))
			} else if utf8.ValidRune(rune(v)) {
				b.WriteRune(rune(v))
			}
			i = j - 1
		default:
			if e >= '0' && e <= '7' {
				j := i
				for j < len(s) && j-i < 3 && s[j] >= '0' && s[j] <= '7' {
					j++
				}
				v, _ := strconv.ParseUint(s[i:j], 8, 16)
				b.WriteByte(byte(v))
				i = j - 1
				continue
			}
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// unescapeDq removes the backslashes that are special inside double quotes.
func unescapeDq(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '$', '`', '"', '\\':
				b.WriteByte(s[i+1])
				i++
				continue
			case '\n':
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// progBase returns the lowercased basename of a program word with Windows
// executable suffixes removed.
func progBase(s string) string {
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.ToLower(strings.TrimSpace(s))
	for _, ext := range [...]string{".exe", ".com", ".bat", ".cmd"} {
		if len(s) > len(ext) && strings.HasSuffix(s, ext) {
			s = s[:len(s)-len(ext)]
			break
		}
	}
	return s
}

// normProg maps a program word to its canonical name: basename, lowercase,
// without .exe, executables aliases applied, versioned interpreters folded.
func normProg(s string, aliases map[string]string) string {
	b := progBase(s)
	if a, ok := aliases[b]; ok {
		return a
	}
	for _, fam := range [...]string{"python3.", "python2.", "pypy3."} {
		if strings.HasPrefix(b, fam) && allDigits(b[len(fam):]) {
			base := strings.TrimSuffix(fam, ".")
			if a, ok := aliases[base]; ok {
				return a
			}
			return base
		}
	}
	return b
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isFlagWord(s string) bool { return len(s) > 1 && s[0] == '-' }

func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// splitAssign splits NAME=VALUE when NAME is a valid variable name.
func splitAssign(s string) (string, string, bool) {
	i := strings.IndexByte(s, '=')
	if i <= 0 || !validEnvName(s[:i]) {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

func fieldStrings(fs []wfield) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.s
	}
	return out
}

func anyDyn(fs []wfield) bool {
	for _, f := range fs {
		if f.dyn() {
			return true
		}
	}
	return false
}

func joinFields(fs []wfield) wfield {
	var fb fbuilder
	for i, f := range fs {
		if i > 0 {
			fb.addByte(' ', mQuoted)
		}
		fb.b = append(fb.b, f.s...)
		fb.m = append(fb.m, f.mask...)
		if f.download {
			fb.download = true
		}
	}
	return wfield{s: string(fb.b), mask: fb.m, quoted: true, download: fb.download}
}
