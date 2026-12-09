package bridge

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// importToken is one `@path` reference found in prose.
type importToken struct {
	line       int
	start, end int      // byte range in the line, '@' included
	spellings  []string // path as written, then with trailing punctuation removed
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' }

// scanImports finds `@path` tokens outside code: the '@' must start the
// line or follow whitespace; "\ " escapes a space inside the path. It also
// returns the code-masked lines the scan used.
func scanImports(text string) ([]importToken, []string) {
	lines := maskCode(text)
	var toks []importToken
	for li, l := range lines {
		if !strings.Contains(l, "@") {
			continue
		}
		for i := 0; i < len(l); i++ {
			if l[i] != '@' || (i > 0 && !isSpace(l[i-1])) {
				continue
			}
			j := i + 1
			var b strings.Builder
			for j < len(l) {
				c := l[j]
				if c == '\\' && j+1 < len(l) && l[j+1] == ' ' {
					b.WriteByte(' ')
					j += 2
					continue
				}
				if isSpace(c) {
					break
				}
				b.WriteByte(c)
				j++
			}
			raw := b.String()
			if raw != "" && !strings.HasPrefix(raw, "@") && !strings.Contains(raw, "://") {
				toks = append(toks, importToken{line: li, start: i, end: j, spellings: spellings(raw)})
			}
			i = j - 1
		}
	}
	return toks, lines
}

// spellings lists raw and its variants without trailing sentence
// punctuation or emphasis markers ("@docs/a.md." → "docs/a.md").
func spellings(raw string) []string {
	out := []string{raw}
	s := raw
	for len(s) > 1 && strings.IndexByte(".,;:!?)]}>\"'*_", s[len(s)-1]) >= 0 {
		s = s[:len(s)-1]
		out = append(out, s)
	}
	return out
}

// win32Trims reports whether Win32 path normalization would drop a trailing
// "." or " " from p's last name, so that p names another file.
func win32Trims(p string) bool {
	name := p[strings.LastIndexAny(p, `/\`)+1:]
	return name != "." && name != ".." && strings.TrimRight(name, ". ") != name
}

// importOnly reports whether every non-blank line of text consists only of
// import tokens that named existing files (and list or quote markers).
func importOnly(text string, toks []importToken, masked []string, attempted []bool) bool {
	orig := strings.Split(text, "\n")
	byLine := map[int][]int{}
	for i, t := range toks {
		byLine[t.line] = append(byLine[t.line], i)
	}
	found := false
	for li, l := range orig {
		if strings.TrimSpace(l) == "" {
			continue
		}
		idx := byLine[li]
		if len(idx) == 0 {
			return false
		}
		rest := []byte(masked[li])
		for _, i := range idx {
			if !attempted[i] {
				return false
			}
			for k := toks[i].start; k < toks[i].end && k < len(rest); k++ {
				rest[k] = ' '
			}
		}
		r := strings.TrimSpace(string(rest))
		r = strings.TrimLeft(r, ">-*+ \t")
		if r != "" {
			return false
		}
		found = true
	}
	return found
}

type frame struct {
	key, display string
}

// expander inlines the imports of one primary source.
type expander struct {
	d          *discovery
	nativeReal map[string]string // path key → display of native files
	nativeNorm map[string]string // content hash → display of native files
	primaries  map[string]string // path key → display of injectable primary sources
	parts      []string          // imported blocks and notes, in DFS order
	seen       map[string]bool
	inlined    int
	covered    int // imports already present elsewhere (native, own block, above)
	unsafe     int
}

func pathKey(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func (x *expander) note(s string) {
	x.parts = append(x.parts, "[agy-x: "+neutralize(s)+"]")
}

// run expands the imports in text, the content of the file whose resolved
// path is real, and reports per token whether it was treated as an import
// (it named an existing file, or a location refused without a lookup).
// t is the restriction of the chain that reached text (see trust); a
// repository restriction is inherited by every import below.
func (x *expander) run(text, real string, depth int, stack []frame, t trust) ([]importToken, []string, []bool) {
	toks, masked := scanImports(text)
	attempted := make([]bool, len(toks))
	for i, tok := range toks {
		lex, sp, escape, ok := x.resolve(tok, real, t)
		if !ok {
			continue
		}
		attempted[i] = true
		x.include(lex, sp, escape, depth, stack, t)
	}
	return toks, masked, attempted
}

// resolve finds the first spelling of t that names an existing file. A
// directory is not an import, and neither is a path outside the workspace,
// the home-like roots and the data directories: such a path is not looked up
// at all. In a repository chain, a home path outside repoMayReach is refused
// (escape set) without being looked up either, so the note does not reveal
// whether it exists. escape is also set when a relative path climbs out of
// the root that holds the importing file.
func (x *expander) resolve(tok importToken, importer string, t trust) (lex, spelling, escape string, ok bool) {
	refusedP, refusedSp := "", ""
	for _, sp := range tok.spellings {
		var p string
		relative := false
		switch {
		case sp == "~" || strings.ContainsRune(sp, 0):
			continue
		case strings.HasPrefix(sp, "~/") || strings.HasPrefix(sp, `~\`):
			if x.d.env.home == "" {
				continue
			}
			p = filepath.Join(x.d.env.home, filepath.FromSlash(sp[2:]))
		case uncLike(sp):
			continue
		case x.d.windows && win32Trims(sp):
			// Windows would open "docs/a.md." as docs/a.md: leave it to
			// the spelling without the punctuation.
			continue
		case filepath.IsAbs(filepath.FromSlash(sp)):
			p = filepath.Clean(filepath.FromSlash(sp))
		default:
			p = filepath.Join(filepath.Dir(importer), filepath.FromSlash(sp))
			relative = true
		}
		if !x.d.reachable(p) {
			// Outside every allowed root: not an import, and never looked up.
			continue
		}
		if t.repo && !x.d.repoMayReach(p, t) {
			refusedP, refusedSp = p, sp
			continue
		}
		if _, err := x.d.probe(p); err != nil {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return "", "", "", false
		}
		if relative {
			zr := x.d.zoneRoot(importer)
			if zr == "" || !paths.IsWithin(zr, p) {
				where := "the user's home directory"
				switch {
				case zr == x.d.root:
					where = "the workspace"
				case zr != "" && zr != x.d.env.home:
					where = displayPath("", x.d.env.home, zr, x.d.windows)
				}
				escape = "the relative path leaves " + where
			}
		}
		return p, sp, escape, true
	}
	if refusedP != "" {
		return refusedP, refusedSp, x.d.repoScope(), true
	}
	return "", "", "", false
}

func (x *expander) include(lex, sp, escape string, depth int, stack []frame, t trust) {
	tok := "@" + capLine(sanitizeLine(sp), 160)
	if escape != "" {
		x.unsafe++
		x.note(tok + " not imported: " + escape)
		return
	}
	real, err := filepath.EvalSymlinks(lex)
	if err != nil {
		x.note(tok + " not imported: dangling or unreadable symlink")
		return
	}
	fi, err := os.Stat(real)
	if err != nil || !fi.Mode().IsRegular() {
		x.note(tok + " not imported: not a regular file")
		return
	}
	key := pathKey(real)
	for i, f := range stack {
		if f.key != key {
			continue
		}
		chain := make([]string, 0, len(stack)-i+1)
		for _, g := range stack[i:] {
			chain = append(chain, g.display)
		}
		chain = append(chain, f.display)
		x.note(tok + " not imported: import cycle (" + strings.Join(chain, " → ") + ")")
		return
	}
	if disp, ok := x.nativeReal[key]; ok {
		x.covered++
		x.note(tok + " is " + disp + ", which Antigravity already loads natively; not repeated")
		return
	}
	if disp, ok := x.primaries[key]; ok {
		x.covered++
		x.note(tok + " is " + disp + ", included as its own block")
		return
	}
	if x.seen[key] {
		x.covered++
		x.note(tok + " is already imported above")
		return
	}
	if depth+1 > MaxImportDepth {
		x.note(tok + " not imported: import depth limit (" + strconv.Itoa(MaxImportDepth) + ") reached")
		return
	}
	if x.inlined >= maxImportsPerSource {
		x.note(tok + " not imported: more than " + strconv.Itoa(maxImportsPerSource) + " imports")
		return
	}
	if why := x.d.policy(real); why != "" {
		x.unsafe++
		x.note(tok + " not imported: " + why)
		return
	}
	if t.repo && !x.d.repoMayRead(real, t) {
		// A link in an admitted place that resolves elsewhere.
		x.unsafe++
		x.note(tok + " not imported: " + x.d.repoScope())
		return
	}
	data, cut, err := readLimited(real, maxFileBytes, fi.Size())
	switch {
	case err != nil:
		x.note(tok + " not imported: read error")
		return
	case isBinary(data):
		x.note(tok + " not imported: binary file")
		return
	case hasPrivateKey(data):
		x.unsafe++
		x.note(tok + " not imported: contains a private key")
		return
	}
	_, text := processBody(decode(data, cut), false)
	norm := normForHash(neutralize(text))
	if disp, ok := x.nativeNorm[textutil.Hash(norm)]; ok && norm != "" {
		x.covered++
		x.note(tok + " has the same content as " + disp + ", which Antigravity already loads natively; not repeated")
		return
	}
	x.seen[key] = true
	if text == "" {
		return
	}
	x.inlined++
	disp := x.d.display(lex)
	body := neutralize(text)
	if cut {
		body += "\n" + cutNote
	}
	x.parts = append(x.parts, "<imported source=\""+attr(disp)+"\" imported-by=\""+attr(stack[len(stack)-1].display)+"\">\n"+body+"\n</imported>")
	next := make([]frame, len(stack), len(stack)+1)
	copy(next, stack)
	x.run(text, real, depth+1, append(next, frame{key: key, display: disp}), x.d.below(t, real))
}

const cutNote = "[agy-x: file exceeds 256 KiB; only the beginning is included]"

// processBody optionally splits frontmatter and strips HTML comments.
func processBody(text string, stripFM bool) (frontmatter, string) {
	var fm frontmatter
	if stripFM {
		fm, text = splitFrontmatter(text)
	}
	return fm, tidy(stripHTMLComments(text))
}
