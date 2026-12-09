package bridge

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// applicable reports whether a source was delivered to the model: injected
// (possibly truncated) or named in the budget note.
func applicable(s Source) bool {
	return s.Kind != KindAgents && s.Kind != KindAntigravityRule &&
		(s.Skipped == "" || s.Skipped == SkipBudget)
}

// Delta returns sources newly applicable when moving from prev to cur
// (e.g. cwd entered a subdirectory with its own CLAUDE.md).
//
// A source is new when it is applicable in cur (injected or over budget)
// and prev has no applicable source with the same path and content hash, so
// edited files are delivered again. The result is a bundle of only those
// sources, framed as additional instructions and composed under the same
// max_bytes as cur; it is empty (no Sources, Text and Hash "") when nothing
// is new. Bundles that lost their render data (for example through JSON)
// still work: as prev only Sources are used, and as cur the new files are
// listed for the model to read instead of being inlined.
func Delta(prev, cur Bundle) Bundle {
	delivered := make(map[string]string, len(prev.Sources))
	for _, s := range prev.Sources {
		if applicable(s) {
			delivered[pathKey(s.Path)] = s.Hash
		}
	}
	var picked []int
	for i, s := range cur.Sources {
		if !applicable(s) {
			continue
		}
		if h, ok := delivered[pathKey(s.Path)]; ok && h == s.Hash {
			continue
		}
		picked = append(picked, i)
	}
	if len(picked) == 0 {
		return Bundle{}
	}
	r := &renderInfo{maxBytes: DefaultMaxBytes, delta: true, units: map[int]unit{}, truncated: map[int]bool{}}
	if cur.r != nil {
		r.root, r.home, r.windows, r.maxBytes = cur.r.root, cur.r.home, cur.r.windows, cur.r.maxBytes
	}
	out := Bundle{Sources: make([]Source, 0, len(picked))}
	units := make([]unit, 0, len(picked))
	for _, i := range picked {
		s := cur.Sources[i]
		s.Skipped = ""
		j := len(out.Sources)
		out.Sources = append(out.Sources, s)
		disp := cur.displayOf(i)
		r.displays = append(r.displays, disp)
		u, ok := unit{}, false
		if cur.r != nil {
			u, ok = cur.r.units[i]
		}
		if !ok {
			u = pointerUnit(s, disp, i)
		}
		u.idx = j
		units = append(units, u)
	}
	text, pl := compose(headerDelta, units, r.maxBytes)
	for j, u := range units {
		r.units[j] = u
		switch pl[j].state {
		case placeOmitted:
			out.Sources[u.idx].Skipped = SkipBudget
		case placeTruncated:
			r.truncated[u.idx] = true
		}
	}
	out.Text = text
	out.Hash = bundleHash(out.Sources, r.displays, text)
	out.r = r
	return out
}

// pointerUnit stands in for a source whose rendered content is not
// available: the model is told to read the file.
func pointerUnit(s Source, display string, pos int) unit {
	applies := "the whole workspace"
	switch {
	case s.Kind == KindGlobal:
		applies = "all workspaces (user-level)"
	case len(s.Globs) > 0:
		applies = strings.Join(s.Globs, ", ")
	case s.Scope != "":
		applies = s.Scope + "/**"
	}
	return unit{
		dist:    0,
		rank:    0,
		pos:     pos,
		level:   -1000 - pos,
		display: display,
		open:    openTag(display, s.Kind, applies, ""),
		content: "[agy-x: this instruction file now applies; read " + neutralize(display) + " before continuing]",
	}
}

// displayOf returns how source i is shown.
func (b Bundle) displayOf(i int) string {
	if b.r != nil && i < len(b.r.displays) {
		return b.r.displays[i]
	}
	if b.r != nil {
		return displayPath(b.r.root, b.r.home, b.Sources[i].Path, b.r.windows)
	}
	return sanitizeLine(filepath.ToSlash(b.Sources[i].Path))
}

// Step renders the bundle as an inject step (user_markdown lists the sources).
// It returns nil when the bundle has no text to inject.
func (b Bundle) Step() *protocol.InjectStep {
	if strings.TrimSpace(b.Text) == "" {
		return nil
	}
	st := protocol.UserMarkdownStep(b.Text, b.markdown())
	return &st
}

const (
	markdownMaxSources = 40
	markdownMaxBytes   = 8 << 10
)

// markdown is the user-facing summary of the bundle.
func (b Bundle) markdown() string {
	injected := 0
	for _, s := range b.Sources {
		if s.Injected() {
			injected++
		}
	}
	var out strings.Builder
	switch {
	case b.r != nil && b.r.delta:
		fmt.Fprintf(&out, "**agy-x rule bridge** — %s now %s (%s)", plural(injected, "more instruction file"), verb(injected), textutil.HumanBytes(int64(len(b.Text))))
	default:
		fmt.Fprintf(&out, "**agy-x rule bridge** — bridged %s (%s)", plural(injected, "instruction file"), textutil.HumanBytes(int64(len(b.Text))))
	}
	out.WriteString("\n")
	for i, s := range b.Sources {
		if i == markdownMaxSources {
			fmt.Fprintf(&out, "\n- … and %d more", len(b.Sources)-i)
			break
		}
		disp := strings.ReplaceAll(b.displayOf(i), "`", "'")
		fmt.Fprintf(&out, "\n- `%s` · %s · %s", disp, s.Kind, b.status(i))
	}
	return textutil.TruncateHead(out.String(), markdownMaxBytes)
}

func (b Bundle) status(i int) string {
	s := b.Sources[i]
	switch s.Skipped {
	case "":
		if b.r != nil && b.r.truncated[i] {
			return "injected (truncated to fit)"
		}
		if len(s.Globs) > 0 {
			return "injected (matched " + globList(s.Globs) + ")"
		}
		return "injected"
	case SkipNative:
		return "loaded natively by Antigravity"
	case SkipBudget:
		return "omitted: over the bridge budget"
	case SkipDuplicate:
		return "skipped: duplicate content"
	case SkipConditionalMiss:
		return "not active: no matching files (" + globList(s.Globs) + ")"
	case SkipInvalidGlob:
		return "skipped: invalid paths glob (" + globList(s.Globs) + ")"
	case SkipOverridden:
		return "skipped: AGENTS.override.md takes precedence"
	case SkipUnsafe:
		return "refused by the safety policy"
	case SkipUnreadable:
		return "unreadable"
	case SkipEmpty:
		return "empty"
	}
	return s.Skipped
}

func globList(globs []string) string {
	parts := make([]string, 0, len(globs))
	for _, g := range globs {
		parts = append(parts, "`"+strings.ReplaceAll(capLine(sanitizeLine(g), 80), "`", "'")+"`")
	}
	return strings.Join(parts, ", ")
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func verb(n int) string {
	if n == 1 {
		return "applies"
	}
	return "apply"
}
