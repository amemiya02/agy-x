package policy

import (
	"path"
	"runtime"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/amemiya02/agy-x/internal/paths"
)

// ---------------------------------------------------------------------------
// Command patterns

type pword struct {
	orig  string
	s     string // lowercased
	glob  bool
	flag  bool
	long  bool
	short byte
	slash bool
}

type cpattern struct {
	raw      string
	prog     string
	progGlob bool
	words    []pword
	rest     bool
	literal  int
}

func hasGlobChars(s string) bool { return strings.ContainsAny(s, "*?[") }

func compilePattern(raw string, an *analyzer) *cpattern {
	ws := strings.Fields(raw)
	if len(ws) == 0 {
		return nil
	}
	p := &cpattern{raw: raw}
	if hasGlobChars(ws[0]) {
		p.prog, p.progGlob = strings.ToLower(ws[0]), true
	} else {
		p.prog = an.norm(ws[0])
		p.literal++
	}
	ws = ws[1:]
	if n := len(ws); n > 0 && ws[n-1] == "**" {
		p.rest = true
		ws = ws[:n-1]
	}
	for _, w := range ws {
		pw := pword{orig: w, s: strings.ToLower(w), glob: hasGlobChars(w), slash: strings.ContainsAny(w, `/\`)}
		if isFlagWord(w) {
			pw.flag = true
			pw.long = strings.HasPrefix(w, "--")
			if len(w) == 2 {
				pw.short = pw.s[1]
			}
		}
		if !pw.glob {
			p.literal++
		}
		p.words = append(p.words, pw)
	}
	return p
}

// argView is a command's argument list prepared for matching.
type argView struct {
	orig  []string
	lower []string
}

func newArgView(args []string) argView {
	v := argView{orig: args, lower: make([]string, len(args))}
	for i, a := range args {
		v.lower[i] = strings.ToLower(a)
	}
	return v
}

func (p *cpattern) progMatch(prog string, dynPat string) bool {
	if dynPat != "" {
		if p.progGlob {
			return true
		}
		if dynPat == "*" {
			return len(p.words) > 0
		}
		ok, _ := path.Match(dynPat, p.prog)
		return ok
	}
	if p.progGlob {
		ok, _ := path.Match(p.prog, prog)
		return ok
	}
	return p.prog == prog
}

func posEq(pw *pword, a string) bool {
	if pw.glob {
		if ok, _ := path.Match(pw.s, a); ok {
			return true
		}
	} else if pw.s == a {
		return true
	}
	if !pw.slash && strings.ContainsAny(a, `/\`) {
		b := baseKeepExt(a)
		if pw.glob {
			ok, _ := path.Match(pw.s, b)
			return ok
		}
		return pw.s == b
	}
	return false
}

func flagEq(pw *pword, a string) bool {
	if !isFlagWord(a) {
		return false
	}
	if pw.glob {
		name, _, _ := strings.Cut(a, "=")
		ok, _ := path.Match(pw.s, name)
		return ok
	}
	if a == pw.s {
		return true
	}
	switch {
	case pw.long:
		return strings.HasPrefix(a, pw.s+"=")
	case pw.short != 0:
		if a[1] == '-' {
			return false
		}
		for k := 1; k < len(a); k++ {
			c := a[k]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
		return strings.IndexByte(a[1:], pw.short) >= 0
	default:
		return strings.HasPrefix(a, pw.s+":") || strings.HasPrefix(a, pw.s+"=")
	}
}

// matchRestrictive: non-flag words form an ordered subsequence of the
// positional arguments; flag words may appear anywhere.
func (p *cpattern) matchRestrictive(args []string) bool {
	j := 0
	for wi := range p.words {
		pw := &p.words[wi]
		if pw.flag {
			continue
		}
		found := false
		for j < len(args) {
			a := args[j]
			j++
			if isFlagWord(a) {
				continue
			}
			if posEq(pw, a) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for wi := range p.words {
		pw := &p.words[wi]
		if !pw.flag {
			continue
		}
		found := false
		for _, a := range args {
			if flagEq(pw, a) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// matchAllow: the pattern is a strict positional prefix of the arguments.
func (p *cpattern) matchAllow(args []string) bool {
	if len(args) < len(p.words) {
		return false
	}
	for i := range p.words {
		pw := &p.words[i]
		a := args[i]
		if runtime.GOOS == "windows" {
			a = strings.ToLower(a)
		}
		want := pw.orig
		if runtime.GOOS == "windows" {
			want = pw.s
		}
		if pw.glob {
			if ok, _ := path.Match(want, a); !ok {
				return false
			}
		} else if want != a {
			return false
		}
	}
	return true
}

// containsToken reports whether the pattern names a token (used to let user
// allow rules cover explicitly listed dangerous flags).
func (p *cpattern) containsToken(tok string) bool {
	t := strings.ToLower(tok)
	if p.prog == t {
		return true
	}
	for i := range p.words {
		if p.words[i].s == t {
			return true
		}
		if p.words[i].flag && isFlagWord(t) && flagEq(&p.words[i], t) {
			return true
		}
	}
	return false
}

type patRef struct {
	rule int
	pat  *cpattern
}

type patIndex struct {
	byProg map[string][]patRef
	globs  []patRef
	all    []patRef
}

func (x *patIndex) add(r patRef) {
	if x.byProg == nil {
		x.byProg = map[string][]patRef{}
	}
	x.all = append(x.all, r)
	if r.pat.progGlob {
		x.globs = append(x.globs, r)
		return
	}
	x.byProg[r.pat.prog] = append(x.byProg[r.pat.prog], r)
}

// candidates calls fn for every pattern whose program can match.
func (x *patIndex) candidates(prog, dynPat string, fn func(patRef) bool) {
	if dynPat != "" {
		for _, r := range x.all {
			if r.pat.progMatch(prog, dynPat) && !fn(r) {
				return
			}
		}
		return
	}
	for _, r := range x.byProg[prog] {
		if !fn(r) {
			return
		}
	}
	for _, r := range x.globs {
		if r.pat.progMatch(prog, "") && !fn(r) {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Path globs

type globKind uint8

const (
	gAbs     globKind = iota // absolute pattern
	gRel                     // relative to the workspace / worktree
	gAnyTail                 // **/c1/.../cn  (literal components at the end)
	gAnyDir                  // **/c1/.../cn/**  (literal components anywhere)
	gAnySuf                  // **/*lit
	gAnyPre                  // **/lit*
	gAnyGen                  // **/<glob>
)

type globPat struct {
	raw   string
	pat   string
	kind  globKind
	comps []string
	lit   string
}

// pathCaseInsensitive reports whether path rules compare case-insensitively
// (default file systems on macOS and Windows).
var pathCaseInsensitive = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

func foldPath(s string) string {
	if pathCaseInsensitive {
		return strings.ToLower(s)
	}
	return s
}

func compileGlob(raw string) *globPat {
	p := strings.TrimSpace(raw)
	if p == "" {
		return nil
	}
	p = paths.ExpandHome(p)
	p = foldPath(strings.ReplaceAll(p, `\`, "/"))
	g := &globPat{raw: raw, pat: p}
	switch {
	case strings.HasPrefix(p, "/") || isWinDrive(p):
		g.kind = gAbs
	case strings.HasPrefix(p, "**/"):
		body := p[3:]
		g.kind = gAnyGen
		switch {
		case strings.HasSuffix(body, "/**") && !hasGlobChars(body[:len(body)-3]):
			g.kind, g.comps = gAnyDir, strings.Split(body[:len(body)-3], "/")
		case !hasGlobChars(body):
			g.kind, g.comps = gAnyTail, strings.Split(body, "/")
		case !strings.Contains(body, "/") && strings.HasPrefix(body, "*") && !hasGlobChars(body[1:]):
			g.kind, g.lit = gAnySuf, body[1:]
		case !strings.Contains(body, "/") && strings.HasSuffix(body, "*") && !hasGlobChars(body[:len(body)-1]):
			g.kind, g.lit = gAnyPre, body[:len(body)-1]
		}
	default:
		g.kind = gRel
	}
	return g
}

// pathForms are the spellings of one path that globs are matched against.
type pathForms struct {
	abs   []string   // slash form, folded
	comps [][]string // components of abs
	rel   []string   // relative to workspace/worktree roots, slash form, folded
}

func (g *globPat) match(pf *pathForms) bool {
	switch g.kind {
	case gRel:
		for _, r := range pf.rel {
			if ok, _ := doublestar.Match(g.pat, r); ok {
				return true
			}
		}
		return false
	case gAbs:
		for _, a := range pf.abs {
			if ok, _ := doublestar.Match(g.pat, a); ok {
				return true
			}
		}
		return false
	}
	for i, a := range pf.abs {
		cs := pf.comps[i]
		switch g.kind {
		case gAnyTail:
			if len(cs) >= len(g.comps) && compsEqual(cs[len(cs)-len(g.comps):], g.comps) {
				return true
			}
		case gAnyDir:
			for k := 0; k+len(g.comps) <= len(cs); k++ {
				if compsEqual(cs[k:k+len(g.comps)], g.comps) {
					return true
				}
			}
		case gAnySuf:
			if len(cs) > 0 && strings.HasSuffix(cs[len(cs)-1], g.lit) {
				return true
			}
		case gAnyPre:
			if len(cs) > 0 && strings.HasPrefix(cs[len(cs)-1], g.lit) {
				return true
			}
		default:
			if ok, _ := doublestar.Match(g.pat, a); ok {
				return true
			}
			for _, r := range pf.rel {
				if ok, _ := doublestar.Match(g.pat, r); ok {
					return true
				}
			}
		}
	}
	return false
}

func compsEqual(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func splitComps(slashAbs string) []string {
	var out []string
	for _, c := range strings.Split(slashAbs, "/") {
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}
