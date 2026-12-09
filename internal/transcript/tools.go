package transcript

import (
	"sort"
	"strings"
	"time"
)

// ToolRecord describes one tool output (a GENERIC step) and the call it
// answers.
type ToolRecord struct {
	Step        int       `json:"step"`     // GENERIC step holding the output
	CallStep    int       `json:"callStep"` // PLANNER_RESPONSE that issued the call (-1 when unpaired)
	Ordinal     int       `json:"ordinal"`  // position of the call in that response
	Turn        int       `json:"turn"`
	Name        string    `json:"name"`
	Target      string    `json:"target,omitempty"`
	Status      string    `json:"status,omitempty"`
	Failed      bool      `json:"failed,omitempty"`
	ExitCode    *int      `json:"exitCode,omitempty"`
	Error       string    `json:"error,omitempty"`
	Output      string    `json:"output,omitempty"` // tool output without the host header; may hold a "<truncated N bytes>" marker
	Retained    bool      `json:"retained"`         // Output is available (only recent outputs are kept)
	Bytes       int       `json:"bytes"`            // output size as the model saw it
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
}

func (l *Ledger) record(m *stepMeta) ToolRecord {
	r := ToolRecord{Step: m.index, CallStep: m.pr, Ordinal: int(m.ord), Turn: int(m.turn), Status: m.status(),
		Failed: m.failed(), ExitCode: m.exitCode(), Bytes: int(m.bytes), StartedAt: m.time()}
	if m.flags&fHasEnd != 0 {
		r.CompletedAt = time.UnixMilli(m.at + int64(m.end)).UTC()
	}
	if m.ext != nil {
		r.Error = m.ext.err
	}
	if c := l.callOf(m); c != nil {
		r.Name, r.Target = c.name, c.target
	}
	if o, ok := l.outputs[m.index]; ok {
		r.Output, r.Retained = o.text, true
	}
	return r
}

// ToolOutputFor returns the output text recorded for a tool call (the
// GENERIC step following the PLANNER_RESPONSE that issued it), matched by
// tool name and arguments; used to recover PostToolUse output.
//
// Matching: the tool name is compared case-insensitively; argument keys are
// compared case-insensitively ignoring '_' and '-', and every key present on
// both sides must agree after canonicalization (numbers equal their string
// spelling, JSON-encoded structures equal the structures). A value the host
// truncated matches any value starting with its recorded head; a truncated
// structured value is not compared. Keys present on one side only are
// ignored, but at least one key must be compared unless both sides have no
// arguments. The newest matching output wins. Only retained outputs (the
// most recent ones) can be found.
func (l *Ledger) ToolOutputFor(name string, args map[string]any) (string, bool) {
	r, ok := l.FindTool(name, args, -1)
	if !ok {
		return "", false
	}
	return r.Output, true
}

// FindTool is ToolOutputFor returning the whole record, restricted to
// outputs at GENERIC step indexes >= minStep (pass the hook's stepIdx when
// it is known, -1 otherwise), so a repeated identical call cannot be
// answered with an earlier run's output.
func (l *Ledger) FindTool(name string, args map[string]any, minStep int) (ToolRecord, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	best := -1
	var bestMeta *stepMeta
	for idx := range l.outputs {
		if idx < minStep || idx <= best {
			continue
		}
		m := l.meta(idx)
		if m == nil {
			continue
		}
		c := l.callOf(m)
		if c == nil || !strings.EqualFold(c.name, name) {
			continue
		}
		if !matchArgs(c.args, args) {
			continue
		}
		best, bestMeta = idx, m
	}
	if bestMeta == nil {
		return ToolRecord{}, false
	}
	return l.record(bestMeta), true
}

// ToolAt returns the tool output recorded at GENERIC step index stepIdx.
func (l *Ledger) ToolAt(stepIdx int) (ToolRecord, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	m := l.meta(stepIdx)
	if m == nil || m.kind != kGeneric {
		return ToolRecord{}, false
	}
	return l.record(m), true
}

// ToolError is a failing tool output or ERROR_MESSAGE step.
type ToolError struct {
	Step     int       `json:"step"`
	Turn     int       `json:"turn"`
	Tool     string    `json:"tool,omitempty"`
	Target   string    `json:"target,omitempty"`
	ExitCode *int      `json:"exitCode,omitempty"`
	Lines    []string  `json:"lines"` // high-signal lines (textutil.ErrorLines)
	At       time.Time `json:"at"`
}

// RecentErrors returns up to n of the most recent failures, newest first
// (n <= 0 returns every retained failure).
func (l *Ledger) RecentErrors(n int) []ToolError {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.recentErrorsLocked(n)
}

func (l *Ledger) recentErrorsLocked(n int) []ToolError {
	errs := append([]errEntry(nil), l.errs...)
	sort.SliceStable(errs, func(i, j int) bool { return errs[i].step > errs[j].step })
	if n > 0 && len(errs) > n {
		errs = errs[:n]
	}
	out := make([]ToolError, 0, len(errs))
	for _, e := range errs {
		te := ToolError{Step: e.step, Lines: append([]string(nil), e.lines...)}
		if e.at != 0 {
			te.At = time.UnixMilli(e.at).UTC()
		}
		if m := l.meta(e.step); m != nil {
			te.Turn = int(m.turn)
			te.ExitCode = m.exitCode()
			if c := l.callOf(m); c != nil {
				te.Tool, te.Target = c.name, c.target
			}
		}
		out = append(out, te)
	}
	return out
}
