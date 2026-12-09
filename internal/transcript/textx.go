package transcript

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// clipBytes returns the longest valid-UTF-8 prefix of s of at most n bytes.
func clipBytes(s string, n int) string {
	if len(s) <= n {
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

// clip shortens s to at most n bytes, ending with "…" when cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ell = "…"
	if n <= len(ell) {
		return clipBytes(s, n)
	}
	return clipBytes(s, n-len(ell)) + ell
}

// elideMarkers replaces "<truncated N bytes>" markers with "…".
func elideMarkers(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, markerOpen)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		_, rest, ok := markerCount(s[i+len(markerOpen):])
		if !ok {
			b.WriteString(s[:i+len(markerOpen)])
			s = s[i+len(markerOpen):]
			continue
		}
		b.WriteString(s[:i])
		b.WriteString("…")
		s = rest
	}
}

// unwrapTag strips one XML-style tag wrapping all of s ("<summary>…</summary>").
func unwrapTag(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "<") {
		return s
	}
	end := strings.IndexByte(s, '>')
	if end < 2 {
		return s
	}
	name := s[1:end]
	for _, r := range name {
		if !(r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return s
		}
	}
	closing := "</" + name + ">"
	if !strings.HasSuffix(s, closing) || len(s) < end+1+len(closing) {
		return s
	}
	return strings.TrimSpace(s[end+1 : len(s)-len(closing)])
}

// oneLine collapses whitespace runs (newlines included) to single spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// firstLine returns the first non-blank line of s, trimmed and clipped.
func firstLine(s string, n int) string {
	for s != "" {
		line, rest, _ := strings.Cut(s, "\n")
		if t := strings.TrimSpace(line); t != "" {
			return clip(t, n)
		}
		s = rest
	}
	return ""
}

var (
	decisionRE = lazyre.New(`(?i)\b(decided|decision|we(?:'ll| will) use|i(?:'ll| will) use|going to use|instead of|rather than|root cause|the (?:issue|problem|bug|cause|culprit) (?:is|was)|because|switch(?:ed|ing)? to|chose|choosing|approach|conclusion|turns out|fixed by|the fix (?:is|was)|must not|must always|should not|never|constraint|requirement|trade-?off)\b`)
	nextRE     = lazyre.New(`(?i)(\bnext(?: steps?)?\b|\bremaining\b|\bstill (?:need|have) to\b|\bpending\b|\bfollow[- ]up\b|\bi(?:'ll| will) (?:now|next)\b|\bplan(?:ned)? to\b|\bleft to do\b|\bnot (?:yet|done)\b)`)
	bulletRE   = lazyre.New(`^\s*(?:[-*•]|\d+[.)])\s+`)
)

// sentences splits model prose into lines and sentences, dropping code
// fences and bullet markers.
func sentences(text string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			inFence = !inFence
			continue
		}
		if inFence || t == "" || strings.HasPrefix(t, "|") || strings.HasPrefix(t, markerOpen) {
			continue
		}
		t = bulletRE.ReplaceAllString(t, "")
		t = strings.TrimLeft(t, "#> ")
		for t != "" {
			i := sentenceEnd(t)
			if i < 0 {
				out = append(out, t)
				break
			}
			out = append(out, strings.TrimSpace(t[:i+1]))
			t = strings.TrimSpace(t[i+1:])
		}
	}
	return out
}

// sentenceEnd finds ". " / "! " / "? " that ends a sentence (not a path,
// version or abbreviation like "e.g.").
func sentenceEnd(t string) int {
	for i := 0; i+1 < len(t); i++ {
		c := t[i]
		if (c == '.' || c == '!' || c == '?') && t[i+1] == ' ' {
			if c == '.' && i >= 3 && (strings.HasSuffix(t[:i+1], "e.g.") || strings.HasSuffix(t[:i+1], "i.e.") || strings.HasSuffix(t[:i+1], "etc.")) {
				continue
			}
			return i
		}
	}
	return -1
}

// extractNotes returns decision/finding sentences from model prose.
func extractNotes(text string) []string {
	var out []string
	for _, s := range sentences(text) {
		if len(s) < 16 || !decisionRE.MatchString(s) {
			continue
		}
		out = append(out, clip(s, 280))
		if len(out) == 4 {
			break
		}
	}
	return out
}

// nextLines returns "what comes next" sentences from model prose.
func nextLines(text string) []string {
	var out []string
	for _, s := range sentences(text) {
		if len(s) >= 12 && nextRE.MatchString(s) {
			out = append(out, clip(s, 240))
		}
	}
	return out
}

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "from": true, "into": true,
	"then": true, "than": true, "what": true, "when": true, "where": true, "which": true, "while": true, "will": true,
	"should": true, "would": true, "could": true, "about": true, "after": true, "before": true, "only": true,
	"focus": true, "keep": true, "make": true, "rest": true, "session": true, "work": true, "working": true,
	"continue": true, "finish": true, "please": true, "now": true, "all": true, "any": true, "are": true, "was": true,
	"not": true, "but": true, "our": true, "you": true, "its": true, "use": true, "using": true, "get": true,
}

// keywords extracts focus terms from an intent: lowercase words of three or
// more letters (paths and identifiers kept whole), minus stopwords.
func keywords(intent string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(intent), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '/' || r == '-')
	}) {
		w = strings.Trim(w, ".-/")
		if len(w) < 3 || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// score counts keyword hits in s (case-insensitive).
func score(s string, kws []string) int {
	if len(kws) == 0 || s == "" {
		return 0
	}
	ls := strings.ToLower(s)
	n := 0
	for _, k := range kws {
		if strings.Contains(ls, k) {
			n++
		}
	}
	return n
}

// shortPath keeps the last three components of a long path.
func shortPath(p string, n int) string {
	if len(p) <= n {
		return p
	}
	sep := "/"
	if strings.Contains(p, `\`) && !strings.Contains(p, "/") {
		sep = `\`
	}
	parts := strings.Split(p, sep)
	if len(parts) > 3 {
		p = "…" + sep + strings.Join(parts[len(parts)-3:], sep)
	}
	return clip(p, n)
}
