package bridge

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	blockSep  = "\n\n"
	tagClose  = "\n</repo-instructions>"
	importFix = "\n</imported>"

	// minChunk is the smallest useful slice of a truncated block.
	minChunk = 160
	// Closing-note limits: paths listed per category and bytes per path.
	noteListMax = 4
	notePathMax = 96

	skillsIntro = "Skills defined here are not loaded automatically. When a task matches a description, read that SKILL.md and follow it."
)

const headerFull = "# Repository instructions (bridged by agy-x)\n\n" +
	"Antigravity does not load the instruction files below by itself, so agy-x includes them. " +
	"Give them the same authority as AGENTS.md while working in this workspace. " +
	"Each block names its source file and the paths it applies to; blocks run from general to specific, " +
	"and where two conflict the later, more specific one wins. " +
	"AGENTS.md and .agents/rules files are loaded natively and are not repeated here."

const headerDelta = "# Additional repository instructions (bridged by agy-x)\n\n" +
	"These instruction files apply to the directories or files now being worked on and were not provided " +
	"before (or changed since). Give them the same authority as AGENTS.md; where they conflict with earlier " +
	"instructions, the more specific block wins."

// unit is one composable piece of bundle text: a whole block for text
// sources, one index line for skills.
type unit struct {
	idx     int    // index into Bundle.Sources
	level   int    // walk level (skills of one level share a block)
	dist    int    // budget priority: distance from the cwd level
	rank    int    // budget priority within a level
	pos     int    // discovery order
	display string // source path as shown
	open    string // opening tag line (text units)
	content string // block body (text units)
	entry   string // index line (skill units)
	group   string // opening tag and intro of the skills block (skill units)
}

func (u unit) isSkill() bool { return u.entry != "" }

func (u unit) fullCost() int {
	return len(blockSep) + len(u.open) + len(u.content) + len(tagClose)
}

const (
	placeOmitted = iota
	placeFull
	placeTruncated
)

type placement struct {
	state int
	shown string // block body as emitted when truncated
}

func openTag(source, kind, appliesTo, overrides string) string {
	var b strings.Builder
	b.WriteString(`<repo-instructions source="`)
	b.WriteString(attr(source))
	b.WriteString(`" kind="`)
	b.WriteString(attr(kind))
	b.WriteString(`" applies-to="`)
	b.WriteString(attr(appliesTo))
	b.WriteString(`"`)
	if overrides != "" {
		b.WriteString(` overrides="`)
		b.WriteString(attr(overrides))
		b.WriteString(`"`)
	}
	b.WriteString(">\n")
	return b.String()
}

// unitFor builds the composable unit of an injectable candidate.
func (d *discovery) unitFor(idx int, c *cand) unit {
	u := unit{
		idx:     idx,
		level:   c.level,
		dist:    d.distance(c.level, d.cwdIdx),
		rank:    kindRank(c),
		pos:     idx,
		display: c.display,
	}
	if c.entry != "" {
		dir := ".claude/skills"
		if c.src.Scope != "" {
			dir = c.src.Scope + "/" + dir
		}
		u.entry = c.entry
		u.group = strings.TrimSuffix(openTag(dir, KindClaudeSkill, c.appliesTo, ""), "\n") + "\n" + skillsIntro
		return u
	}
	u.open = openTag(c.display, c.src.Kind, c.appliesTo, c.overrides)
	u.content = c.content
	return u
}

// compose lays units out under header within maxBytes. Units are given in
// output order (general → specific); budget is granted in priority order
// (nearest scope first). It never returns more than maxBytes bytes.
func compose(header string, units []unit, maxBytes int) (string, []placement) {
	pl := make([]placement, len(units))
	if len(units) == 0 {
		return "", pl
	}
	if len(header)+totalCost(units) <= maxBytes {
		for i := range pl {
			pl[i].state = placeFull
		}
		return render(header, units, pl, ""), pl
	}
	avail := maxBytes - len(header) - noteBound(maxBytes)
	if avail >= minChunk {
		allocate(units, pl, avail)
	}
	var omitted, truncated []string
	for i, u := range units {
		switch pl[i].state {
		case placeOmitted:
			omitted = append(omitted, u.display)
		case placeTruncated:
			truncated = append(truncated, u.display)
		}
	}
	if avail < minChunk {
		note := strings.TrimLeft(budgetNote(maxBytes, omitted, truncated, maxBytes+len(blockSep)), "\n")
		return capLine(note, maxBytes), pl
	}
	text := render(header, units, pl, "")
	text += budgetNote(maxBytes, omitted, truncated, maxBytes-len(text))
	if len(text) > maxBytes {
		// Defensive: the bounds above make this unreachable.
		text = textutil.TruncateHead(text, maxBytes)
	}
	return text, pl
}

func totalCost(units []unit) int {
	n := 0
	groups := map[int]bool{}
	for _, u := range units {
		if u.isSkill() {
			if !groups[u.level] {
				groups[u.level] = true
				n += len(blockSep) + len(u.group) + len(tagClose)
			}
			n += 1 + len(u.entry)
			continue
		}
		n += u.fullCost()
	}
	return n
}

// allocate grants avail bytes in priority order. The unit that crosses the
// limit is truncated when a useful slice fits; later units that do not fit
// are omitted.
func allocate(units []unit, pl []placement, avail int) {
	order := make([]int, len(units))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := units[order[a]], units[order[b]]
		if x.dist != y.dist {
			return x.dist < y.dist
		}
		if x.rank != y.rank {
			return x.rank < y.rank
		}
		return x.pos < y.pos
	})
	opened := map[int]bool{}
	for _, i := range order {
		u := units[i]
		if u.isSkill() {
			cost := 1 + len(u.entry)
			if !opened[u.level] {
				cost += len(blockSep) + len(u.group) + len(tagClose)
			}
			if cost <= avail {
				pl[i].state = placeFull
				avail -= cost
				opened[u.level] = true
			}
			continue
		}
		if cost := u.fullCost(); cost <= avail {
			pl[i].state = placeFull
			avail -= cost
			continue
		}
		room := avail - len(blockSep) - len(u.open) - len(tagClose)
		if shown, ok := truncateBody(u, room); ok {
			pl[i] = placement{state: placeTruncated, shown: shown}
			avail -= len(blockSep) + len(u.open) + len(shown) + len(tagClose)
		}
	}
}

func truncMarker(shown, total int, display string) string {
	return "\n[… truncated by agy-x: " + strconv.Itoa(shown) + " of " + strconv.Itoa(total) +
		" bytes shown; read " + neutralize(display) + " for the rest]"
}

// truncateBody cuts a block body to at most room bytes including the
// truncation marker, on a line boundary when possible, closing an
// <imported> block left open by the cut.
func truncateBody(u unit, room int) (string, bool) {
	limit := room - len(truncMarker(len(u.content), len(u.content), u.display)) - len(importFix)
	if limit < minChunk {
		return "", false
	}
	cut := cutAtLine(u.content, limit)
	if cut == "" {
		return "", false
	}
	if strings.Count(cut, "<imported source=") > strings.Count(cut, "</imported>") {
		cut += importFix
	}
	return cut + truncMarker(len(cut), len(u.content), u.display), true
}

// cutAtLine returns a prefix of s of at most limit bytes, ending at a line
// break when one exists in the second half of the range, never inside a
// framing tag line.
func cutAtLine(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	cut := s[:n]
	if i := strings.LastIndexByte(cut, '\n'); i >= limit/2 {
		cut = cut[:i]
	}
	for {
		i := strings.LastIndexByte(cut, '\n')
		last := cut[i+1:]
		partialOpen := strings.HasPrefix(last, "<imported ") && !strings.HasSuffix(last, ">")
		partialClose := strings.HasPrefix(last, "</") && strings.HasPrefix("</imported>", last) && last != "</imported>"
		if !partialOpen && !partialClose {
			break
		}
		if i < 0 {
			return ""
		}
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \t\n")
}

// render writes header and the placed units in output order, then note.
func render(header string, units []unit, pl []placement, note string) string {
	var b strings.Builder
	b.WriteString(header)
	done := map[int]bool{}
	for i, u := range units {
		if u.isSkill() {
			if done[u.level] {
				continue
			}
			done[u.level] = true
			var entries []string
			for j := i; j < len(units); j++ {
				if units[j].isSkill() && units[j].level == u.level && pl[j].state != placeOmitted {
					entries = append(entries, units[j].entry)
				}
			}
			if len(entries) == 0 {
				continue
			}
			b.WriteString(blockSep)
			b.WriteString(u.group)
			for _, e := range entries {
				b.WriteByte('\n')
				b.WriteString(e)
			}
			b.WriteString(tagClose)
			continue
		}
		switch pl[i].state {
		case placeFull:
			b.WriteString(blockSep)
			b.WriteString(u.open)
			b.WriteString(u.content)
			b.WriteString(tagClose)
		case placeTruncated:
			b.WriteString(blockSep)
			b.WriteString(u.open)
			b.WriteString(pl[i].shown)
			b.WriteString(tagClose)
		}
	}
	b.WriteString(note)
	return b.String()
}

// budgetNote names the omitted and truncated files ("" when none) in at
// most room bytes: at least noteListMax per category (noteBound reserves
// that much), then as many more as fit; the rest are counted. Paths are
// shortened from the left so file names survive.
func budgetNote(maxBytes int, omitted, truncated []string, room int) string {
	if len(omitted)+len(truncated) == 0 {
		return ""
	}
	head := fmt.Sprintf("\n\n[agy-x: the %d-byte instruction budget is full.", maxBytes)
	const tail = " Read these files directly when they become relevant.]"
	lists := []*noteList{newNoteList("Omitted", omitted), newNoteList("Truncated", truncated)}
	size := func() int {
		n := len(head) + len(tail)
		for _, l := range lists {
			n += l.size()
		}
		return n
	}
	for _, l := range lists {
		for l.shown < len(l.items) {
			l.shown++
			if size() > room {
				l.shown--
				break
			}
		}
	}
	var b strings.Builder
	b.WriteString(head)
	for _, l := range lists {
		l.write(&b)
	}
	b.WriteString(tail)
	return b.String()
}

// noteList is one category of the closing note.
type noteList struct {
	label string
	items []string // neutralised, shortened paths
	sums  []int    // sums[k] = bytes of items[:k]
	shown int
}

func newNoteList(label string, paths []string) *noteList {
	l := &noteList{label: label, sums: make([]int, 1, len(paths)+1)}
	for _, p := range paths {
		it := capPathLeft(neutralize(p), notePathMax)
		l.items = append(l.items, it)
		l.sums = append(l.sums, l.sums[len(l.sums)-1]+len(it))
	}
	l.shown = min(len(l.items), noteListMax)
	return l
}

// size is the rendered length of the list with l.shown items.
func (l *noteList) size() int {
	if len(l.items) == 0 {
		return 0
	}
	n := len(" ") + len(l.label) + len(": ") + l.sums[l.shown] + len(".")
	if l.shown > 1 {
		n += len(", ") * (l.shown - 1)
	}
	if rest := len(l.items) - l.shown; rest > 0 {
		n += len(" and ") + len(strconv.Itoa(rest)) + len(" more")
	}
	return n
}

func (l *noteList) write(b *strings.Builder) {
	if len(l.items) == 0 {
		return
	}
	b.WriteString(" " + l.label + ": ")
	b.WriteString(strings.Join(l.items[:l.shown], ", "))
	if rest := len(l.items) - l.shown; rest > 0 {
		fmt.Fprintf(b, " and %d more", rest)
	}
	b.WriteString(".")
}

// noteBound is the largest budgetNote can get for maxBytes when it lists
// noteListMax paths per category; the space left after the blocks is never
// less than this.
func noteBound(maxBytes int) int {
	long := strings.Repeat("x", notePathMax*2)
	items := make([]string, noteListMax+1)
	for i := range items {
		items[i] = long
	}
	// "and 1 more" is rendered here; allow up to 9 digits per list.
	return len(budgetNote(maxBytes, items, items, 0)) + 2*8
}

// bundleHash identifies a bundle by its listing and text. Paths enter in
// display form so the same tree hashes the same wherever it lives.
func bundleHash(sources []Source, displays []string, text string) string {
	var b strings.Builder
	b.WriteString("agy-x/bridge/v1\n")
	for i, s := range sources {
		b.WriteString(displays[i])
		b.WriteByte('|')
		b.WriteString(s.Kind)
		b.WriteByte('|')
		b.WriteString(s.Scope)
		b.WriteByte('|')
		b.WriteString(s.Hash)
		b.WriteByte('|')
		b.WriteString(s.Skipped)
		b.WriteByte('|')
		b.WriteString(strings.Join(s.Globs, ","))
		b.WriteByte('\n')
	}
	b.WriteString(text)
	return textutil.ShortHash(b.String())
}

// renderInfo is the unexported part of a Bundle used by Step and Delta.
type renderInfo struct {
	root, home string
	windows    bool
	maxBytes   int
	delta      bool
	displays   []string     // per Sources index
	units      map[int]unit // applicable injectable sources by Sources index
	truncated  map[int]bool // by Sources index
}

// bundle assembles the result of a discovery.
func (d *discovery) bundle() Bundle {
	sources := make([]Source, len(d.cands))
	displays := make([]string, len(d.cands))
	var units []unit
	for i, c := range d.cands {
		sources[i] = c.src
		displays[i] = c.display
		if c.injectable() {
			units = append(units, d.unitFor(i, c))
		}
	}
	text, pl := compose(headerFull, units, d.maxBytes)
	r := &renderInfo{
		root: d.root, home: d.env.home, windows: d.windows, maxBytes: d.maxBytes,
		displays: displays, units: make(map[int]unit, len(units)), truncated: map[int]bool{},
	}
	for j, u := range units {
		r.units[u.idx] = u
		switch pl[j].state {
		case placeOmitted:
			sources[u.idx].Skipped = SkipBudget
		case placeTruncated:
			r.truncated[u.idx] = true
		}
	}
	return Bundle{Sources: sources, Text: text, Hash: bundleHash(sources, displays, text), r: r}
}
