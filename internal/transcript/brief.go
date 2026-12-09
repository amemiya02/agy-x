package transcript

import (
	"fmt"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/textutil"
)

// BriefCap is the hard size limit of a CompactBrief.
const BriefCap = 6 << 10

type briefSection struct {
	title string
	lines []string
}

// CompactBrief builds the /compact handoff brief: goal (first user input +
// latest user inputs), decisions, files touched (from tool args), open
// errors (last failing tool outputs via textutil.ErrorLines), next steps —
// focused by intent when given. ≤ 6 KiB.
//
// The brief is extractive: every line is copied (clipped) from the
// transcript, never paraphrased. With an intent, items mentioning its
// keywords are ranked first in each section; when the brief exceeds
// BriefCap the lowest-ranked lines of the largest sections are dropped.
func (l *Ledger) CompactBrief(intent string) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	kws := keywords(intent)
	intent = clip(oneLine(intent), 300)

	head := []string{"# Handoff brief"}
	stats := fmt.Sprintf("Conversation %s · %d steps · %d turns", l.conv, len(l.metas), l.curTurn)
	if p := l.lastPrompt(); p > 0 && l.cfg.ContextWindow > 0 {
		stats += fmt.Sprintf(" · context %s tokens (%.0f%% of %s)", fmtTokens(p), 100*float64(p)/float64(l.cfg.ContextWindow), fmtTokens(l.cfg.ContextWindow))
	}
	head = append(head, stats)
	if intent != "" {
		head = append(head, "Focus: "+intent)
	}

	sections := []*briefSection{
		{title: "## Goal", lines: l.briefGoal()},
		{title: "## Recent requests", lines: l.briefRequests(kws)},
		{title: "## Decisions & findings", lines: l.briefDecisions(kws)},
		{title: "## Files", lines: l.briefFiles(kws)},
		{title: "## Open errors", lines: l.briefErrors(kws)},
		{title: "## Next steps", lines: l.briefNext(kws)},
	}
	render := func() string {
		var b strings.Builder
		b.WriteString(strings.Join(head, "\n"))
		b.WriteByte('\n')
		for _, s := range sections {
			if len(s.lines) == 0 {
				continue
			}
			b.WriteByte('\n')
			b.WriteString(s.title)
			b.WriteByte('\n')
			for _, ln := range s.lines {
				b.WriteString(ln)
				b.WriteByte('\n')
			}
		}
		return b.String()
	}
	out := render()
	for len(out) > BriefCap {
		var big *briefSection
		size := 0
		for _, s := range sections {
			n := 0
			for _, ln := range s.lines {
				n += len(ln) + 1
			}
			// Keep the first line of the goal and of open errors as long as possible.
			if len(s.lines) > 1 || (n > 0 && s.title != "## Goal") {
				if n > size {
					big, size = s, n
				}
			}
		}
		if big == nil {
			break
		}
		big.lines = big.lines[:len(big.lines)-1]
		out = render()
	}
	return textutil.TruncateHead(out, BriefCap)
}

func (l *Ledger) lastPrompt() int {
	for i := len(l.metas) - 1; i >= 0; i-- {
		if m := &l.metas[i]; m.kind == kPlanner && m.prompt() > 0 {
			return m.prompt()
		}
	}
	return 0
}

type userTurn struct {
	step int
	turn int
	text string
}

func (l *Ledger) userInputs() []userTurn {
	var out []userTurn
	for i := range l.metas {
		m := &l.metas[i]
		if m.kind == kUser && m.ext != nil && m.ext.text != "" {
			out = append(out, userTurn{step: m.index, turn: int(m.turn), text: m.ext.text})
		}
	}
	return out
}

func (l *Ledger) briefGoal() []string {
	var lines []string
	users := l.userInputs()
	if len(users) > 0 {
		lines = append(lines, "First request (turn "+fmt.Sprint(users[0].turn)+"): "+clip(oneLine(users[0].text), 700))
	}
	if l.plan.focus != "" {
		lines = append(lines, "Agent focus (step "+fmt.Sprint(l.plan.fstep)+"): "+clip(oneLine(l.plan.focus), 300))
	}
	if ck := l.lastCheckpoint(); ck != nil && ck.ext != nil && ck.ext.text != "" {
		lines = append(lines, fmt.Sprintf("Host compaction summary (step %d): %s", ck.index, clip(oneLine(elideMarkers(unwrapTag(ck.ext.text))), 900)))
	}
	return lines
}

func (l *Ledger) lastCheckpoint() *stepMeta {
	for i := len(l.metas) - 1; i >= 0; i-- {
		if l.metas[i].kind == kCheckpoint {
			return &l.metas[i]
		}
	}
	return nil
}

func (l *Ledger) briefRequests(kws []string) []string {
	users := l.userInputs()
	if len(users) <= 1 {
		return nil
	}
	rest := users[1:]
	pick := map[int]bool{}
	for i := max(0, len(rest)-3); i < len(rest); i++ {
		pick[i] = true
	}
	// Older requests matching the intent.
	extra := 0
	for i := len(rest) - 4; i >= 0 && extra < 2 && len(kws) > 0; i-- {
		if score(rest[i].text, kws) > 0 {
			pick[i] = true
			extra++
		}
	}
	var lines []string
	for i, u := range rest {
		if pick[i] {
			lines = append(lines, fmt.Sprintf("- (turn %d) %s", u.turn, clip(oneLine(u.text), 400)))
		}
	}
	// Newest first so trimming drops the oldest.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

func (l *Ledger) briefDecisions(kws []string) []string {
	notes := append([]noteEntry(nil), l.notes...)
	sort.SliceStable(notes, func(i, j int) bool {
		si, sj := score(notes[i].text, kws), score(notes[j].text, kws)
		if si != sj {
			return si > sj
		}
		return notes[i].step > notes[j].step
	})
	seen := map[string]bool{}
	var lines []string
	for _, n := range notes {
		key := strings.ToLower(n.text)
		if seen[key] {
			continue
		}
		seen[key] = true
		lines = append(lines, fmt.Sprintf("- %s (step %d)", n.text, n.step))
		if len(lines) == 12 {
			break
		}
	}
	return lines
}

type fileUse struct {
	path  string
	last  int
	count int
}

func (l *Ledger) briefFiles(kws []string) []string {
	mod, read := map[string]*fileUse{}, map[string]*fileUse{}
	for i := range l.metas {
		m := &l.metas[i]
		if m.kind != kGeneric || m.failed() {
			continue
		}
		c := l.callOf(m)
		if c == nil {
			continue
		}
		var into map[string]*fileUse
		switch {
		case c.class == cWrite:
			into = mod
		case isFileRead(c):
			into = read
		default:
			continue
		}
		for _, p := range c.allPaths() {
			u := into[p]
			if u == nil {
				u = &fileUse{path: p}
				into[p] = u
			}
			u.last, u.count = m.index, u.count+1
		}
	}
	for p := range mod {
		delete(read, p)
	}
	list := func(label string, set map[string]*fileUse, limit int) string {
		if len(set) == 0 {
			return ""
		}
		us := make([]*fileUse, 0, len(set))
		for _, u := range set {
			us = append(us, u)
		}
		sort.Slice(us, func(i, j int) bool {
			si, sj := score(us[i].path, kws), score(us[j].path, kws)
			if si != sj {
				return si > sj
			}
			if us[i].last != us[j].last {
				return us[i].last > us[j].last
			}
			return us[i].path < us[j].path
		})
		names := make([]string, 0, limit)
		for i, u := range us {
			if i == limit {
				break
			}
			names = append(names, clip(u.path, 160))
		}
		s := fmt.Sprintf("- %s (%d): %s", label, len(set), strings.Join(names, ", "))
		if len(us) > limit {
			s += fmt.Sprintf(", +%d more", len(us)-limit)
		}
		return s
	}
	var lines []string
	if s := list("Modified", mod, 15); s != "" {
		lines = append(lines, s)
	}
	if s := list("Read", read, 10); s != "" {
		lines = append(lines, s)
	}
	return lines
}

type openErr struct {
	step   int
	tool   string
	target string
	exit   *int
}

// openErrors returns failures not followed by a success of the same tool on
// the same target, newest first. Host ERROR_MESSAGE steps count only in the
// latest two turns.
func (l *Ledger) openErrors() []openErr {
	open := map[string]openErr{}
	for i := range l.metas {
		m := &l.metas[i]
		switch m.kind {
		case kGeneric:
			c := l.callOf(m)
			if c == nil {
				if m.failed() {
					open[fmt.Sprintf("\x00%d", m.index)] = openErr{step: m.index, exit: m.exitCode()}
				}
				continue
			}
			key := c.name + "\x00" + oneLine(c.target)
			if m.failed() {
				open[key] = openErr{step: m.index, tool: c.name, target: c.target, exit: m.exitCode()}
			} else if m.flags&fRunning == 0 {
				delete(open, key)
			}
		case kError:
			if int(m.turn) >= l.curTurn-1 {
				open[fmt.Sprintf("\x01%d", m.index)] = openErr{step: m.index, tool: "host error"}
			}
		}
	}
	out := make([]openErr, 0, len(open))
	for _, e := range open {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].step > out[j].step })
	return out
}

func (l *Ledger) briefErrors(kws []string) []string {
	errs := l.openErrors()
	lines := map[int][]string{}
	for _, e := range l.errs {
		lines[e.step] = e.lines
	}
	sort.SliceStable(errs, func(i, j int) bool {
		return score(errs[i].target, kws)+score(strings.Join(lines[errs[i].step], " "), kws) >
			score(errs[j].target, kws)+score(strings.Join(lines[errs[j].step], " "), kws)
	})
	var out []string
	for i, e := range errs {
		if i == 5 {
			break
		}
		head := "- "
		var meta []string
		switch {
		case e.target != "":
			head += "`" + clip(oneLine(e.target), 160) + "`"
			if e.tool != "" {
				meta = append(meta, e.tool)
			}
		case e.tool != "":
			head += e.tool
		default:
			head += "tool failure"
		}
		if e.exit != nil {
			meta = append(meta, fmt.Sprintf("exit %d", *e.exit))
		}
		meta = append(meta, fmt.Sprintf("step %d", e.step))
		head += " (" + strings.Join(meta, ", ") + ")"
		ls := lines[e.step]
		if m := l.meta(e.step); len(ls) == 0 && m != nil && m.ext != nil && m.ext.err != "" {
			ls = []string{firstLine(m.ext.err, 200)}
		}
		var b strings.Builder
		b.WriteString(head)
		for k, ln := range ls {
			if k == 4 {
				break
			}
			b.WriteString("\n    ")
			b.WriteString(clip(strings.TrimSpace(elideMarkers(ln)), 200))
		}
		out = append(out, b.String())
	}
	return out
}

func (l *Ledger) briefNext(kws []string) []string {
	var lines []string
	for _, it := range l.plan.items {
		st := strings.ToLower(it.status)
		if st == "done" || st == "completed" || st == "complete" || st == "cancelled" || st == "canceled" {
			continue
		}
		label := it.status
		if label == "" {
			label = "pending"
		}
		lines = append(lines, fmt.Sprintf("- [%s] %s", label, it.title))
		if len(lines) == 8 {
			break
		}
	}
	if len(lines) == 0 {
		var cands []string
		for i := len(l.texts) - 1; i >= 0 && i >= len(l.texts)-3; i-- {
			cands = append(cands, nextLines(l.texts[i].text)...)
		}
		sort.SliceStable(cands, func(i, j int) bool { return score(cands[i], kws) > score(cands[j], kws) })
		for i, c := range cands {
			if i == 4 {
				break
			}
			lines = append(lines, "- "+c)
		}
	}
	resolve := 0
	for _, e := range l.openErrors() {
		if resolve == 2 {
			break
		}
		if e.target == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("- Resolve the failing `%s` (step %d).", clip(oneLine(e.target), 120), e.step))
		resolve++
	}
	if len(lines) == 0 {
		if users := l.userInputs(); len(users) > 0 {
			lines = append(lines, "- Continue the latest request: "+clip(oneLine(users[len(users)-1].text), 300))
		}
	}
	return lines
}
