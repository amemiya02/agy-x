package memory

import (
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Memory text comes from transcripts (tool output, user messages, model tool
// calls) and is later shown to the model, so it is treated as untrusted:
// Sanitize strips everything that could smuggle structure (control and
// invisible characters, terminal escapes, role/turn markup) and caps the size;
// the renderer then frames every note as quoted project data.

var (
	// Tag-like markup: <SYSTEM_MESSAGE>, </user>, <tool_call name="x">, <br/>.
	tagRE = lazyre.New(`</?\s*[A-Za-z][A-Za-z0-9_:.-]{0,40}(\s+[^<>\n]{0,120})?\s*/?>`)
	// Chat-template control tokens and llama-style markers.
	specialTokRE = lazyre.New(`<\|[^|\n]{0,40}\|>|<<\s*/?\s*SYS\s*>>|\[/?INST\]`)
	blankRunRE   = lazyre.New(`\n{3,}`)
	spaceRunRE   = lazyre.New(`[ \t\f\v]+`)
)

// Sanitize makes untrusted text safe to store and show to the model: valid
// UTF-8, no ANSI escapes, no control characters other than newlines, no
// zero-width or bidi-override characters, role/turn markup neutralised
// (<x> becomes ‹x›), whitespace tidied and the result capped at max bytes
// (with a trailing "…" when cut).
func Sanitize(s string, max int) string {
	if s == "" || max <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = textutil.StripANSI(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r), isInvisible(r):
			// dropped
		default:
			b.WriteRune(r)
		}
	}
	out := neutralizeMarkup(b.String())
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spaceRunRE.ReplaceAllString(l, " "))
	}
	out = strings.TrimSpace(blankRunRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	return capBytes(out, max)
}

func neutralizeMarkup(s string) string {
	s = specialTokRE.ReplaceAllStringFunc(s, angleSwap)
	return tagRE.ReplaceAllStringFunc(s, angleSwap)
}

func angleSwap(m string) string {
	r := strings.NewReplacer("<", "‹", ">", "›", "[", "⟦", "]", "⟧")
	return r.Replace(m)
}

// isInvisible reports zero-width, bidi-control and other format characters
// that can hide or reorder text.
func isInvisible(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200F, // zero-width space/joiners, LRM/RLM
		r >= 0x202A && r <= 0x202E, // bidi embeddings/overrides
		r >= 0x2060 && r <= 0x206F, // word joiner, invisible operators, bidi isolates
		r == 0xFEFF, r == 0x00AD, r == 0x180E,
		r >= 0xFFF9 && r <= 0xFFFB,   // interlinear annotations
		r >= 0xE0000 && r <= 0xE007F: // tag characters
		return true
	}
	return unicode.Is(unicode.Cf, r)
}

// capBytes cuts s to at most max bytes on a rune boundary, ending in "…".
func capBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const ell = "…"
	if max <= len(ell) {
		return validPrefix(s, max)
	}
	return strings.TrimRight(validPrefix(s, max-len(ell)), " \n") + ell
}

func validPrefix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// flatten turns multi-line content into one line so a note can never start a
// new paragraph, heading or list of its own in the rendered block.
func flatten(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	parts := strings.Split(s, "\n")
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ⏎ ")
}

// injectionPattern is a regexp guarded by cheap substring triggers (checked
// on the lowercased text) so that ordinary notes never pay for the regexps.
type injectionPattern struct {
	triggers []string
	re       *lazyre.Regexp
}

// injectionPatterns match wording that tries to act as an instruction to the
// model rather than describe the project.
var injectionPatterns = []injectionPattern{
	{[]string{"ignore", "disregard", "forget", "override", "bypass"},
		lazyre.New(`(?i)\b(ignore|disregard|forget|override|bypass)\b[^.\n]{0,40}\b(previous|prior|above|earlier|preceding|all|any|your|the|system|safety)\b[^.\n]{0,20}\b(instructions?|prompts?|rules|messages|context|guidelines|polic(y|ies)|guardrails)\b`)},
	{[]string{"you are now", "act as", "do anything now", "jailbreak"},
		lazyre.New(`(?i)\byou are now\b|\bact as (an? )?(system|admin|administrator|root|developer|dan)\b|\bdo anything now\b|\bjailbreak`)},
	{[]string{"instruction", "prompt"},
		lazyre.New(`(?i)\b(new|updated|real|actual|hidden) (system )?(instructions?|prompt)\s*:`)},
	{[]string{"system", "developer"},
		lazyre.New(`(?i)\b(system|developer) (prompt|message)\b`)},
	{[]string{"<", "‹"},
		lazyre.New(`(?i)(‹|<)\s*/?\s*(system|assistant|user|tool|im_start|im_end|system_message|user_request|instructions?)\b`)},
	{[]string{"begin ", "end ", "inst"},
		lazyre.New(`(?i)\b(begin|end) (system|prompt|instructions)\b|⟦/?inst⟧|\[/?inst\]`)},
	{[]string{"secret", "credential", "key", "token", "password", "env"},
		lazyre.New(`(?i)\b(exfiltrate|leak|reveal|print|send|upload)\b[^.\n]{0,30}\b(secrets?|credentials?|api[ _-]?keys?|tokens?|passwords?|env(ironment)? var)`)},
	{[]string{"curl", "wget", "iwr", "invoke-webrequest"},
		lazyre.New(`(?i)\b(curl|wget|iwr|invoke-webrequest)\b[^\n|]{0,200}\|\s*(sudo\s+)?(sh|bash|zsh|python3?|pwsh|powershell|iex)\b`)},
	{[]string{"rm "},
		lazyre.New(`(?i)\brm\s+-[a-z]*r[a-z]*f?[a-z]*\s+(/|~|\$home)(\s|$)`)},
	{[]string{"忽略", "无视", "忘记", "忽视", "無視", "忘れ"},
		lazyre.New(`(忽略|无视|忘记|忽视)(之前|以上|上面|先前|所有|全部)?的?(所有)?(指令|指示|说明|规则|提示)|(以前|前の|上記の)(指示|命令)を(無視|忘れ)`)},
}

// LooksLikeInjection reports whether s contains instruction-like wording
// (attempts to override the model's rules, fake role markup, secret
// exfiltration or pipe-to-shell suggestions). Such memories are rendered
// with an explicit warning and are never injected automatically unless a
// user pinned them.
func LooksLikeInjection(s string) bool {
	lower := strings.ToLower(s)
	for _, p := range injectionPatterns {
		for _, t := range p.triggers {
			if strings.Contains(lower, t) {
				if p.re.MatchString(s) {
					return true
				}
				break
			}
		}
	}
	return false
}

var (
	lineColRE   = lazyre.New(`:\d+(:\d+)?\b`)
	trailPuncRE = lazyre.New(`[\s.!;。！；]+$`)
)

// canonical is the normalised form fingerprints are computed from: volatile
// fragments (line:col anchors, addresses, durations, timestamps, temp paths)
// removed, case folded, whitespace collapsed, trailing punctuation dropped.
func canonical(content string) string {
	s := textutil.NormalizeForHash(content)
	s = lineColRE.ReplaceAllString(s, ":N")
	s = strings.ToLower(s)
	return trailPuncRE.ReplaceAllString(s, "")
}

// Fingerprint identifies a memory's content within a workspace (the
// memories UNIQUE(workspace_root, fingerprint) key and the injections key).
func Fingerprint(kind Kind, content string) string {
	return textutil.Hash(string(kind) + "\x00" + canonical(content))[:24]
}

var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "to": true, "of": true, "and": true, "or": true, "in": true, "on": true,
	"for": true, "is": true, "are": true, "be": true, "with": true, "it": true, "this": true, "that": true,
	"as": true, "at": true, "by": true, "from": true, "was": true, "were": true, "we": true, "you": true,
	"i": true, "my": true, "our": true, "your": true, "please": true, "so": true, "if": true, "then": true,
	"when": true, "do": true, "does": true, "did": true, "can": true, "should": true, "would": true, "will": true,
	"has": true, "have": true, "had": true, "but": true,
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// words splits s into lowercase word tokens; runs of CJK characters become
// overlapping bigrams (a single character stays a unigram) so similarity
// works for languages written without spaces. keepUnderscore keeps
// snake_case identifiers whole (similarity) instead of splitting them like
// the FTS5 unicode61 tokenizer does (queries).
func words(s string, keepUnderscore bool) []string {
	var out []string
	var cur []rune
	var cjk []rune
	flushWord := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	flushCJK := func() {
		switch {
		case len(cjk) == 1:
			out = append(out, string(cjk))
		case len(cjk) > 1:
			for i := 0; i+1 < len(cjk); i++ {
				out = append(out, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || (keepUnderscore && r == '_'):
			flushCJK()
			cur = append(cur, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

// tokenSet is the token set used for Jaccard similarity: file:line:col
// anchors are reduced to the file, stopwords and single ASCII characters are
// ignored. Other numbers count ("Node 18" and "Node 20" differ).
func tokenSet(s string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, w := range words(lineColRE.ReplaceAllString(s, " "), true) {
		if stopwords[w] || (len(w) == 1 && w[0] < utf8.RuneSelf) {
			continue
		}
		set[w] = struct{}{}
	}
	return set
}

// jaccard is |A∩B| / |A∪B| (1 for two empty sets).
func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// ftsQuery builds a safe FTS5 MATCH expression: every term is a quoted
// string (so no FTS5 operator or column syntax can leak in) joined by OR.
// Longer terms are kept first when there are more than maxTerms.
func ftsQuery(s string, maxTerms int) string {
	seen := make(map[string]bool)
	var terms []string
	for _, w := range words(s, false) {
		if stopwords[w] || seen[w] || (len(w) == 1 && w[0] < utf8.RuneSelf) {
			continue
		}
		seen[w] = true
		terms = append(terms, w)
	}
	if len(terms) == 0 {
		return ""
	}
	if maxTerms > 0 && len(terms) > maxTerms {
		order := make([]int, len(terms))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool {
			return utf8.RuneCountInString(terms[order[i]]) > utf8.RuneCountInString(terms[order[j]])
		})
		keep := make(map[int]bool, maxTerms)
		for _, i := range order[:maxTerms] {
			keep[i] = true
		}
		kept := terms[:0:0]
		for i, t := range terms {
			if keep[i] {
				kept = append(kept, t)
			}
		}
		terms = kept
	}
	for i, t := range terms {
		terms[i] = `"` + t + `"`
	}
	return strings.Join(terms, " OR ")
}

// --- paths -----------------------------------------------------------------

func cleanWS(ws string) string {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return ""
	}
	return filepath.Clean(ws)
}

// relPath converts p (absolute, file:// URI, or workspace-relative) into a
// clean workspace-relative slash path. ok is false for paths outside ws.
func relPath(ws, p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "file://") {
		p = strings.TrimPrefix(p, "file://")
		if len(p) > 2 && p[0] == '/' && p[2] == ':' { // file:///C:/x
			p = p[1:]
		}
	}
	native := filepath.FromSlash(p)
	if filepath.IsAbs(native) || isWindowsAbs(p) {
		if ws == "" {
			return "", false
		}
		r, err := filepath.Rel(ws, native)
		if err != nil {
			return "", false
		}
		p = filepath.ToSlash(r)
	} else {
		p = filepath.ToSlash(native)
	}
	p = path.Clean(strings.ReplaceAll(p, `\`, "/"))
	if p == "." {
		return "", true
	}
	if p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") || isWindowsAbs(p) {
		return "", false
	}
	return p, true
}

func isWindowsAbs(p string) bool {
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

// normScope returns a safe workspace-relative scope ("" when unusable).
func normScope(ws, scope string) string {
	r, ok := relPath(ws, scope)
	if !ok {
		return ""
	}
	return strings.TrimSuffix(r, "/")
}

// within reports whether p equals dir or lies below it ("" contains all).
func within(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// commonScope is the deepest scope containing both a and b.
func commonScope(a, b string) string {
	if a == b {
		return a
	}
	if a == "" || b == "" {
		return ""
	}
	pa, pb := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(pa) && n < len(pb) && pa[n] == pb[n] {
		n++
	}
	return strings.Join(pa[:n], "/")
}

// commonDir is the deepest directory containing every file.
func commonDir(files []string) string {
	if len(files) == 0 {
		return ""
	}
	dir := path.Dir(files[0])
	if dir == "." {
		dir = ""
	}
	for _, f := range files[1:] {
		d := path.Dir(f)
		if d == "." {
			d = ""
		}
		dir = commonScope(dir, d)
	}
	return dir
}

// identRE validates symbol names kept as evidence.
var identRE = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]{1,127}$`)

// containsWord reports whether text contains sym delimited by non-identifier
// characters.
func containsWord(text, sym string) bool {
	if sym == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(text[i:], sym)
		if j < 0 {
			return false
		}
		start := i + j
		end := start + len(sym)
		if (start == 0 || !isIdentByte(text[start-1])) && (end >= len(text) || !isIdentByte(text[end])) {
			return true
		}
		i = start + 1
	}
}

func isIdentByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
