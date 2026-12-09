package bridge

import (
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// The helpers in this file are pure string functions over slash paths so the
// Windows behaviour can be tested on every OS: callers pass windows=true to
// get backslash separators and case-insensitive comparison.

// slashPath converts an OS path to a cleaned slash path.
func slashPath(p string, windows bool) string {
	if windows {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

// relSlash returns target relative to base as a slash path ("" when equal).
// ok is false when target is not base or below it.
func relSlash(base, target string, windows bool) (string, bool) {
	b := slashPath(base, windows)
	t := slashPath(target, windows)
	if b == "" || t == "" {
		return "", false
	}
	if equalPath(b, t, windows) {
		return "", true
	}
	prefix := b
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if len(t) <= len(prefix) || !equalPath(t[:len(prefix)], prefix, windows) {
		return "", false
	}
	return t[len(prefix):], true
}

func equalPath(a, b string, windows bool) bool {
	if windows {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// normalizeGlob turns a frontmatter glob into a doublestar pattern relative
// to the rule's base directory:
//
//   - Windows separators: a pattern without any '/' has every '\' turned
//     into '/'; in a pattern that already uses '/', a '\' is kept as an
//     escape only before a glob metacharacter and is a separator otherwise.
//   - "./" and leading "/" anchor at the base and are removed; repeated
//     slashes collapse.
//   - A trailing "/" means everything below the directory ("docs/" →
//     "docs/**").
//   - A pattern without any "/" matches at any depth ("*.ts" → "**/*.ts"),
//     as in .gitignore.
func normalizeGlob(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.Contains(p, `\`) {
		if !strings.Contains(p, "/") {
			p = strings.ReplaceAll(p, `\`, "/")
		} else {
			var b strings.Builder
			for i := 0; i < len(p); i++ {
				c := p[i]
				if c != '\\' {
					b.WriteByte(c)
					continue
				}
				if i+1 < len(p) && isGlobMeta(p[i+1]) {
					b.WriteByte(c)
					b.WriteByte(p[i+1])
					i++
					continue
				}
				b.WriteByte('/')
			}
			p = b.String()
		}
	}
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "." {
		return "**"
	}
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	if !strings.Contains(p, "/") && p != "**" {
		p = "**/" + p
	}
	return p
}

func isGlobMeta(c byte) bool {
	switch c {
	case '*', '?', '[', ']', '{', '}', '\\', '!', ',':
		return true
	}
	return false
}

func hasMeta(seg string) bool {
	return strings.ContainsAny(seg, `*?[{\`)
}

// splitTopLevel splits s on sep outside braces, brackets and quotes.
func splitTopLevel(s string, sep byte) []string {
	var out []string
	depthBrace, depthBracket := 0, 0
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\\':
			i++
		case c == '"' || c == '\'':
			quote = c
		case c == '{':
			depthBrace++
		case c == '}':
			if depthBrace > 0 {
				depthBrace--
			}
		case c == '[':
			depthBracket++
		case c == ']':
			if depthBracket > 0 {
				depthBracket--
			}
		case c == sep && depthBrace == 0 && depthBracket == 0:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// expandBraces expands {a,b} alternatives (nested allowed) into at most
// limit brace-free patterns.
func expandBraces(p string, limit int) []string {
	depth, open := 0, -1
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case '{':
			if depth == 0 {
				open = i
			}
			depth++
		case '}':
			if depth == 0 {
				continue
			}
			depth--
			if depth != 0 || open < 0 {
				continue
			}
			alts := splitTopLevel(p[open+1:i], ',')
			if len(alts) < 2 {
				open = -1
				continue
			}
			var out []string
			for _, a := range alts {
				for _, e := range expandBraces(p[:open]+a+p[i+1:], limit-len(out)) {
					out = append(out, e)
					if len(out) >= limit {
						return out
					}
				}
			}
			return out
		}
	}
	return []string{p}
}

// globMatch reports whether a normalised pattern matches a slash path.
func globMatch(pattern, name string, fold bool) bool {
	if fold {
		pattern, name = strings.ToLower(pattern), strings.ToLower(name)
	}
	ok, err := doublestar.Match(pattern, name)
	return err == nil && ok
}

// dirMayMatch reports whether the directory dir (slash path relative to the
// rule base) lies inside the subtree a pattern targets: dir must be at or
// below the pattern's literal leading directories and the pattern must still
// be able to match dir itself or something below it. Patterns that start
// with a wildcard never match by directory.
func dirMayMatch(pattern, dir string, fold bool) bool {
	if dir == "" {
		return false
	}
	if fold {
		pattern, dir = strings.ToLower(pattern), strings.ToLower(dir)
	}
	for _, alt := range expandBraces(pattern, 64) {
		if dirMatchOne(alt, dir) {
			return true
		}
	}
	return false
}

func dirMatchOne(pattern, dir string) bool {
	ps := strings.Split(pattern, "/")
	ds := strings.Split(dir, "/")
	lit := 0
	for lit < len(ps) && !hasMeta(ps[lit]) {
		lit++
	}
	if lit == 0 || len(ds) < lit {
		return false
	}
	w := len(ds) + 1
	memo := make([]int8, (len(ps)+1)*w)
	var m func(pi, di int) bool
	m = func(pi, di int) bool {
		if di == len(ds) || pi == len(ps) {
			return true
		}
		k := pi*w + di
		if memo[k] != 0 {
			return memo[k] > 0
		}
		var r bool
		if ps[pi] == "**" {
			r = m(pi+1, di) || m(pi, di+1)
		} else {
			ok, err := doublestar.Match(ps[pi], ds[di])
			r = err == nil && ok && m(pi+1, di+1)
		}
		if r {
			memo[k] = 1
		} else {
			memo[k] = -1
		}
		return r
	}
	return m(0, 0)
}

func globValid(g string) bool { return g != "" && doublestar.ValidatePattern(g) }

// ruleMatches reports whether a conditional rule applies. globs are
// normalised and relative to the rule base; cwd and files are slash paths
// relative to the same base (cwd "" = the base itself, files outside the
// base must already be filtered out).
func ruleMatches(globs []string, cwd string, files []string, fold bool) bool {
	for _, g := range globs {
		if !globValid(g) {
			continue
		}
		for _, f := range files {
			if globMatch(g, f, fold) {
				return true
			}
		}
		if dirMayMatch(g, cwd, fold) {
			return true
		}
	}
	return false
}

// underScope returns p (relative to the workspace root) relative to scope,
// or false when p is outside it.
func underScope(scope, p string, fold bool) (string, bool) {
	if scope == "" {
		return p, true
	}
	if equalPath(p, scope, fold) {
		return "", true
	}
	if len(p) > len(scope) && p[len(scope)] == '/' && equalPath(p[:len(scope)], scope, fold) {
		return p[len(scope)+1:], true
	}
	return "", false
}
