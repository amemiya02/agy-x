package transcript

import (
	"math"
	"sort"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Defaults applied by NewLedger to zero TranscriptConfig fields.
const (
	DefaultLargeReadBytes     = 16 << 10
	DefaultVerboseOutputBytes = 8 << 10
	DefaultContextWindow      = 1_000_000
)

// Retention bounds. The ledger keeps compact per-step records for the whole
// conversation and only a bounded amount of text: the latest tool outputs
// (for ToolOutputFor), arguments of the latest tool calls (for matching),
// recent failures, decision sentences and model messages (for CompactBrief).
const (
	keepOutputs     = 128
	keepOutputBytes = 2 << 20
	maxOutputText   = textutil.ModelCap
	keepArgs        = 256
	keepErrors      = 64
	keepNotes       = 64
	keepTexts       = 24
	maxUserText     = 2 << 10
	maxSummaryText  = 4 << 10
	maxModelText    = 4 << 10
	maxErrText      = 1 << 10
	maxTarget       = 512
	maxPlanItems    = 24
	maxIntern       = 16 << 10
)

type stepKind uint8

const (
	kOther stepKind = iota
	kUser
	kPlanner
	kGeneric
	kSystem
	kCheckpoint
	kError
)

func kindOf(typ string) stepKind {
	switch typ {
	case TypeUserInput:
		return kUser
	case TypePlannerResponse:
		return kPlanner
	case TypeGeneric:
		return kGeneric
	case TypeSystemMessage:
		return kSystem
	case TypeCheckpoint:
		return kCheckpoint
	case TypeErrorMessage:
		return kError
	}
	return kOther
}

// String is the waterfall kind name.
func (k stepKind) String() string {
	switch k {
	case kUser:
		return "user"
	case kPlanner:
		return "model"
	case kGeneric:
		return "tool"
	case kSystem:
		return "system"
	case kCheckpoint:
		return "compaction"
	case kError:
		return "error"
	}
	return "other"
}

func (k stepKind) typeName() string {
	switch k {
	case kUser:
		return TypeUserInput
	case kPlanner:
		return TypePlannerResponse
	case kGeneric:
		return TypeGeneric
	case kSystem:
		return TypeSystemMessage
	case kCheckpoint:
		return TypeCheckpoint
	case kError:
		return TypeErrorMessage
	}
	return ""
}

type classCode uint8

const (
	cOther classCode = iota
	cRead
	cWrite
	cCommand
	cMCP
	cBrowser
	cNetwork
)

func classOf(name string) classCode {
	switch policy.ClassifyTool(name) {
	case policy.ClassRead:
		return cRead
	case policy.ClassWrite:
		return cWrite
	case policy.ClassCommand:
		return cCommand
	case policy.ClassMCP:
		return cMCP
	case policy.ClassBrowser:
		return cBrowser
	case policy.ClassNetwork:
		return cNetwork
	}
	return cOther
}

const (
	fTruncated uint8 = 1 << iota
	fFailed
	fHasExit
	fHasEnd
	fRunning
)

// stepMeta is the compact per-step record kept for every step. Fields
// marked "derived" depend on step order and are recomputed by rebuild.
type stepMeta struct {
	index int
	pr    int   // derived: GENERIC → step index of the PLANNER_RESPONSE whose call it answers, -1
	at    int64 // created_at, unix ms (0 = unknown)
	end   int32 // GENERIC: ms from at to the header's Completed At (fHasEnd)
	dur   int32 // derived: step duration in ms (model latency, tool run time)
	turn  int32 // derived
	exit  int32
	in    int32
	cache int32
	out   int32
	bytes int32 // content bytes as the model saw them
	think int32 // thinking bytes
	args  int32 // tool-call argument bytes
	media int16
	ord   int16 // derived: GENERIC → ordinal of the answered call
	kind  stepKind
	st    uint8 // status code (st*)
	flags uint8
	ext   *metaExt // nil for plain steps
}

// Status codes.
const (
	stNone uint8 = iota
	stDone
	stError
	stRunning
	stCanceled
	stOther // raw value in ext.status
)

func statusCode(s string) uint8 {
	switch s {
	case "":
		return stNone
	case StatusDone:
		return stDone
	case StatusError:
		return stError
	case StatusRunning:
		return stRunning
	case StatusCanceled:
		return stCanceled
	}
	return stOther
}

// metaExt holds the fields only some steps carry.
type metaExt struct {
	typ    string // type when kind is kOther
	status string // status when st is stOther
	model  string
	err    string
	text   string // USER_INPUT: user text; CHECKPOINT: summary
	calls  []callMeta
	seq    uint64
}

func (m *stepMeta) status() string {
	switch m.st {
	case stDone:
		return StatusDone
	case stError:
		return StatusError
	case stRunning:
		return StatusRunning
	case stCanceled:
		return StatusCanceled
	case stOther:
		if m.ext != nil {
			return m.ext.status
		}
	}
	return ""
}

// x returns the extension record, allocating it on first use.
func (m *stepMeta) x() *metaExt {
	if m.ext == nil {
		m.ext = &metaExt{}
	}
	return m.ext
}

func (m *stepMeta) typ() string {
	if m.kind == kOther && m.ext != nil {
		return m.ext.typ
	}
	return m.kind.typeName()
}

func (m *stepMeta) prompt() int { return int(m.in) + int(m.cache) }

func (m *stepMeta) time() time.Time {
	if m.at == 0 {
		return time.Time{}
	}
	return time.UnixMilli(m.at).UTC()
}

func (m *stepMeta) failed() bool { return m.flags&fFailed != 0 }

// exitCode returns the parsed exit code or nil.
func (m *stepMeta) exitCode() *int {
	if m.flags&fHasExit == 0 {
		return nil
	}
	v := int(m.exit)
	return &v
}

// callMeta is the compact record of one tool call.
type callMeta struct {
	name   string
	target string
	rng    string   // read range ("start-end")
	paths  []string // all paths when they differ from target alone
	args   canonArgs
	size   int32
	class  classCode
}

func (c *callMeta) allPaths() []string {
	if c.paths != nil {
		return c.paths
	}
	if c.target != "" && (c.class == cRead || c.class == cWrite) {
		return []string{c.target}
	}
	return nil
}

type turnAcc struct {
	Turn
	startMs, endMs int64
	modelMs        int64
	toolMs         int64
}

type pendingCalls struct {
	pr      int
	n, next int
}

// batchState tracks the wall-clock span of the tool outputs answering one
// PLANNER_RESPONSE (tools of one response may run in parallel).
type batchState struct {
	pr         int
	turn       int32
	start, end int64
	counted    int64
}

type outputText struct {
	text string
	seq  uint64
}

type seqRef struct {
	step int
	ord  int
	seq  uint64
}

type errEntry struct {
	step  int
	at    int64
	lines []string
}

type noteEntry struct {
	step int
	text string
}

type planItem struct {
	title, status string
}

type planState struct {
	step  int
	items []planItem
	focus string
	fstep int
}

// Ledger aggregates steps for one conversation.
//
// Turn numbering: turn 0 holds steps before the first USER_INPUT (host
// preamble); each USER_INPUT step starts the next turn (1, 2, ...). TurnOf
// returns the same numbering, so transcript_steps.turn_index and
// turns.turn_index agree when SaveSteps is called with l.TurnOf.
//
// Steps normally arrive in step_index order. A step whose index is not past
// the last one replaces the step with that index (the host re-emits a step
// when it is edited) or is inserted in order; the order-dependent state is
// then recomputed. After Tail reports reset=true call Reset before Add.
//
// The ledger is safe for concurrent use; queries (Turns, TurnOf, XRay,
// CompactBrief, ToolOutputFor, FindTool, ToolAt, RecentErrors) never
// mutate it.
type Ledger struct {
	mu   sync.RWMutex
	conv string
	cfg  config.TranscriptConfig

	metas []stepMeta

	turns   []turnAcc
	curTurn int
	pend    pendingCalls
	batch   batchState

	seq      uint64
	outputs  map[int]outputText
	outQ     []seqRef
	outBytes int
	argQ     []seqRef
	errs     []errEntry
	notes    []noteEntry
	texts    []noteEntry
	plan     planState
	intern   map[string]string
}

// NewLedger returns an empty ledger. Zero thresholds in cfg take the
// package defaults.
func NewLedger(conversationID string, cfg config.TranscriptConfig) *Ledger {
	if cfg.LargeReadBytes <= 0 {
		cfg.LargeReadBytes = DefaultLargeReadBytes
	}
	if cfg.VerboseOutputBytes <= 0 {
		cfg.VerboseOutputBytes = DefaultVerboseOutputBytes
	}
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = DefaultContextWindow
	}
	l := &Ledger{conv: conversationID, cfg: cfg}
	l.resetLocked()
	return l
}

// ConversationID returns the conversation the ledger belongs to.
func (l *Ledger) ConversationID() string { return l.conv }

// Reset drops every step (use after Tail reports reset=true).
func (l *Ledger) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.resetLocked()
}

func (l *Ledger) resetLocked() {
	l.metas = nil
	l.turns = []turnAcc{newTurnAcc(0)}
	l.curTurn = 0
	l.pend = pendingCalls{pr: -1}
	l.batch = batchState{pr: math.MinInt}
	l.outputs = map[int]outputText{}
	l.outQ, l.argQ, l.errs, l.notes, l.texts = nil, nil, nil, nil, nil
	l.outBytes = 0
	l.plan = planState{step: -1, fstep: -1}
	l.intern = map[string]string{}
}

// Len is the number of steps in the ledger.
func (l *Ledger) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.metas)
}

// LastStep is the highest step index seen, or -1.
func (l *Ledger) LastStep() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if len(l.metas) == 0 {
		return -1
	}
	return l.metas[len(l.metas)-1].index
}

// Add ingests steps (normally the output of one Tail call).
func (l *Ledger) Add(steps ...Step) {
	if len(steps) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	dirty := false
	for i := range steps {
		s := &steps[i]
		if n := len(l.metas); n > 0 && s.Index <= l.metas[n-1].index {
			l.forget(s.Index)
			m := l.ingest(s)
			pos, found := l.find(s.Index)
			if found {
				l.metas[pos] = m
			} else {
				l.metas = append(l.metas, stepMeta{})
				copy(l.metas[pos+1:], l.metas[pos:])
				l.metas[pos] = m
			}
			dirty = true
			continue
		}
		l.metas = append(l.metas, l.ingest(s))
		if !dirty {
			l.apply(len(l.metas) - 1)
		}
	}
	if dirty {
		l.rebuild()
	}
}

// find returns the position of step index idx, or where it would be inserted.
func (l *Ledger) find(idx int) (int, bool) {
	pos := sort.Search(len(l.metas), func(i int) bool { return l.metas[i].index >= idx })
	return pos, pos < len(l.metas) && l.metas[pos].index == idx
}

func (l *Ledger) meta(idx int) *stepMeta {
	if pos, ok := l.find(idx); ok {
		return &l.metas[pos]
	}
	return nil
}

// callOf returns the call a GENERIC step answers.
func (l *Ledger) callOf(m *stepMeta) *callMeta {
	if m.kind != kGeneric || m.pr < 0 {
		return nil
	}
	pr := l.meta(m.pr)
	if pr == nil || pr.ext == nil || int(m.ord) >= len(pr.ext.calls) {
		return nil
	}
	return &pr.ext.calls[m.ord]
}

func (l *Ledger) internStr(s string) string {
	if s == "" {
		return ""
	}
	if v, ok := l.intern[s]; ok {
		return v
	}
	if len(l.intern) < maxIntern {
		l.intern[s] = s
	}
	return s
}

func i32(n int) int32 {
	switch {
	case n > math.MaxInt32:
		return math.MaxInt32
	case n < math.MinInt32:
		return math.MinInt32
	}
	return int32(n)
}

func clamp32(n int64) int32 { return int32(max(min(n, math.MaxInt32), math.MinInt32)) }

// ingest builds a step's intrinsic record and updates the retained text
// stores; it does not depend on step order.
func (l *Ledger) ingest(s *Step) stepMeta {
	m := stepMeta{index: s.Index, pr: -1, kind: kindOf(s.Type), st: statusCode(s.Status),
		bytes: i32(s.ContentBytes()), media: int16(min(len(s.Media), math.MaxInt16))}
	if !s.CreatedAt.IsZero() {
		m.at = s.CreatedAt.UnixMilli()
	}
	if len(s.TruncatedFields) > 0 {
		m.flags |= fTruncated
	}
	if m.st == stOther {
		m.x().status = l.internStr(s.Status)
	}
	if m.kind == kOther {
		m.x().typ = l.internStr(s.Type)
	}
	switch m.kind {
	case kPlanner:
		ext := m.x()
		l.seq++
		ext.seq = l.seq
		m.in, m.cache, m.out = i32(s.InputTokens), i32(s.CacheReadTokens), i32(s.OutputTokens)
		m.think = i32(s.ThinkingBytes())
		ext.model = l.internStr(s.Model)
		if s.Status == StatusError || s.Error != "" {
			m.flags |= fFailed
			ext.err = clip(s.Error, maxErrText)
			if s.Error != "" {
				l.keepError(s.Index, m.at, textutil.ErrorLines(s.Error, 12, 2048))
			}
		}
		argBytes := 0
		if len(s.ToolCalls) > 0 {
			ext.calls = make([]callMeta, len(s.ToolCalls))
			for j, c := range s.ToolCalls {
				cm := callMeta{name: l.internStr(c.Name), class: classOf(c.Name), size: i32(valueBytes(c.Args) + argsElided(c.Args))}
				cm.target = l.internStr(clip(c.Target(), maxTarget))
				if ps := c.Paths(); len(ps) > 1 || (len(ps) == 1 && ps[0] != c.Target()) {
					cm.paths = make([]string, len(ps))
					for k, p := range ps {
						cm.paths[k] = l.internStr(clip(p, maxTarget))
					}
				}
				if cm.class == cRead {
					cm.rng = c.readRange()
				}
				cm.args = makeCanonArgs(c.Args)
				argBytes += int(cm.size)
				ext.calls[j] = cm
				l.keepArgs(s.Index, j, ext.seq)
				l.trackPlan(s.Index, c)
			}
		}
		m.args = i32(argBytes)
		if s.Content != "" {
			l.keepText(s.Index, s.Content)
		}
	case kGeneric:
		out := ParseToolOutput(s.Content)
		if m.at == 0 && !out.CreatedAt.IsZero() {
			m.at = out.CreatedAt.UnixMilli()
		}
		if !out.CompletedAt.IsZero() && m.at != 0 {
			if e := out.CompletedAt.UnixMilli() - m.at; e >= 0 {
				m.end = clamp32(e)
				m.flags |= fHasEnd
			}
		}
		if out.ExitCode != nil {
			m.exit = i32(*out.ExitCode)
			m.flags |= fHasExit
		}
		if s.Status == StatusRunning {
			m.flags |= fRunning
		}
		text := out.Body
		if s.Error != "" {
			m.x().err = clip(s.Error, maxErrText)
			if text == "" {
				text = s.Error
			}
		}
		l.keepOutput(s.Index, text)
		if s.Status == StatusError || s.Error != "" || (out.ExitCode != nil && *out.ExitCode != 0) {
			m.flags |= fFailed
			src := out.Body
			if s.Error != "" {
				src = s.Error + "\n" + out.Body
			}
			l.keepError(s.Index, m.at, textutil.ErrorLines(src, 12, 2048))
		}
	case kUser:
		m.x().text = clip(UserText(s.Content), maxUserText)
	case kCheckpoint:
		m.in, m.cache, m.out = i32(s.InputTokens), i32(s.CacheReadTokens), i32(s.OutputTokens)
		m.x().text = clip(s.Content, maxSummaryText)
	case kError:
		msg := s.Error
		if msg == "" {
			msg = s.Content
		}
		m.x().err = clip(msg, maxErrText)
		m.flags |= fFailed
		l.keepError(s.Index, m.at, textutil.ErrorLines(msg, 12, 2048))
	}
	return m
}

// argsElided sums the bytes the host cut from truncated argument values.
func argsElided(args map[string]any) int {
	n := 0
	for _, v := range args {
		if s, ok := v.(string); ok {
			if _, k, cut := cutTrailingMarker(s); cut {
				n += k
			}
		}
	}
	return n
}

// valueBytes approximates the serialized size of tool-call arguments.
func valueBytes(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return len(x)
	case map[string]any:
		n := 0
		for k, e := range x {
			n += len(k) + valueBytes(e)
		}
		return n
	case []any:
		n := 0
		for _, e := range x {
			n += valueBytes(e)
		}
		return n
	default:
		return len(scalarString(x))
	}
}

// --- order-dependent replay -----------------------------------------------

func newTurnAcc(i int) turnAcc {
	return turnAcc{Turn: Turn{Index: i, FirstStep: -1, LastStep: -1}}
}

func (l *Ledger) turnAt(i int) *turnAcc {
	for len(l.turns) <= i {
		l.turns = append(l.turns, newTurnAcc(len(l.turns)))
	}
	return &l.turns[i]
}

// rebuild recomputes every order-dependent field from the step records.
func (l *Ledger) rebuild() {
	l.turns = []turnAcc{newTurnAcc(0)}
	l.curTurn = 0
	l.pend = pendingCalls{pr: -1}
	l.batch = batchState{pr: math.MinInt}
	for i := range l.metas {
		l.apply(i)
	}
}

// apply folds metas[i] into the order-dependent state; metas[:i] are applied.
func (l *Ledger) apply(i int) {
	m := &l.metas[i]
	if m.kind == kUser {
		l.curTurn++
		l.pend = pendingCalls{pr: -1}
	}
	m.turn = int32(l.curTurn)
	m.pr, m.ord, m.dur = -1, 0, 0
	if i > 0 {
		l.finish(&l.metas[i-1], m)
	}
	t := l.turnAt(l.curTurn)
	t.Steps++
	if t.FirstStep < 0 {
		t.FirstStep = m.index
	}
	t.LastStep = m.index
	if m.at != 0 {
		if t.startMs == 0 || m.at < t.startMs {
			t.startMs = m.at
		}
		t.endMs = max(t.endMs, m.at)
	}
	switch m.kind {
	case kUser:
		if m.ext != nil {
			t.UserInput = m.ext.text
		}
	case kPlanner:
		t.InputTokens += int(m.in)
		t.CacheReadTokens += int(m.cache)
		t.OutputTokens += int(m.out)
		n := 0
		if m.ext != nil {
			n = len(m.ext.calls)
		}
		t.ToolCalls += n
		l.pend = pendingCalls{pr: m.index, n: n}
	case kCheckpoint:
		t.InputTokens += int(m.in)
		t.CacheReadTokens += int(m.cache)
		t.OutputTokens += int(m.out)
		t.Compactions++
		l.pend = pendingCalls{pr: -1}
	case kGeneric:
		if l.pend.next < l.pend.n {
			m.pr, m.ord = l.pend.pr, int16(l.pend.next)
			l.pend.next++
		}
		if m.failed() {
			t.ToolErrors++
		}
		if m.flags&fHasEnd != 0 {
			m.dur = m.end
			l.extendBatch(m)
		}
	}
}

// finish settles the duration of prev now that the step after it is known.
func (l *Ledger) finish(prev, cur *stepMeta) {
	if cur.kind == kUser || prev.at == 0 || cur.at == 0 || cur.at < prev.at {
		return
	}
	gap := clamp32(cur.at - prev.at)
	switch prev.kind {
	case kPlanner:
		// A response's generation ends when its first tool starts. Without
		// tool calls the end is not recorded (the next step may come after
		// an idle period), so no latency is attributed.
		if cur.kind != kGeneric || prev.ext == nil || len(prev.ext.calls) == 0 {
			return
		}
		prev.dur = gap
		l.turnAt(int(prev.turn)).modelMs += int64(gap)
	case kGeneric:
		if prev.flags&fHasEnd == 0 {
			prev.dur = gap
			l.extendBatch(prev)
		}
	default:
		return
	}
	t := l.turnAt(int(prev.turn))
	t.endMs = max(t.endMs, prev.at+int64(prev.dur))
}

// extendBatch adds a settled tool output to its response's wall-clock span.
func (l *Ledger) extendBatch(m *stepMeta) {
	if m.at == 0 {
		return
	}
	start, end := m.at, m.at+int64(m.dur)
	if l.batch.pr != m.pr || m.pr < 0 || l.batch.turn != m.turn {
		l.batch = batchState{pr: m.pr, turn: m.turn, start: start, end: end}
	} else {
		l.batch.start = min(l.batch.start, start)
		l.batch.end = max(l.batch.end, end)
	}
	span := l.batch.end - l.batch.start
	t := l.turnAt(int(m.turn))
	t.toolMs += span - l.batch.counted
	l.batch.counted = span
	t.endMs = max(t.endMs, end)
}

// --- retained text ----------------------------------------------------------

// forget drops retained text for a step index that is being replaced.
func (l *Ledger) forget(idx int) {
	if o, ok := l.outputs[idx]; ok {
		l.outBytes -= len(o.text)
		delete(l.outputs, idx)
	}
	l.errs = dropStep(l.errs, idx, func(e errEntry) int { return e.step })
	l.notes = dropStep(l.notes, idx, func(e noteEntry) int { return e.step })
	l.texts = dropStep(l.texts, idx, func(e noteEntry) int { return e.step })
	if l.plan.step == idx {
		l.plan.step, l.plan.items = -1, nil
	}
	if l.plan.fstep == idx {
		l.plan.fstep, l.plan.focus = -1, ""
	}
}

func dropStep[T any](s []T, idx int, step func(T) int) []T {
	out := s[:0]
	for _, e := range s {
		if step(e) != idx {
			out = append(out, e)
		}
	}
	return out
}

func (l *Ledger) keepOutput(idx int, text string) {
	text = textutil.Truncate(text, maxOutputText)
	l.seq++
	if old, ok := l.outputs[idx]; ok {
		l.outBytes -= len(old.text)
	}
	l.outputs[idx] = outputText{text: text, seq: l.seq}
	l.outBytes += len(text)
	l.outQ = append(l.outQ, seqRef{step: idx, seq: l.seq})
	for len(l.outQ) > 0 && (len(l.outputs) > keepOutputs || l.outBytes > keepOutputBytes) {
		r := l.outQ[0]
		l.outQ = l.outQ[1:]
		if o, ok := l.outputs[r.step]; ok && o.seq == r.seq {
			l.outBytes -= len(o.text)
			delete(l.outputs, r.step)
		}
	}
}

// keepArgs records that call ord of step idx retains its canonical args and
// evicts the oldest retained args beyond keepArgs.
func (l *Ledger) keepArgs(idx, ord int, seq uint64) {
	l.argQ = append(l.argQ, seqRef{step: idx, ord: ord, seq: seq})
	for len(l.argQ) > keepArgs {
		r := l.argQ[0]
		l.argQ = l.argQ[1:]
		if pr := l.meta(r.step); pr != nil && pr.ext != nil && pr.ext.seq == r.seq && r.ord < len(pr.ext.calls) {
			pr.ext.calls[r.ord].args = nil
		}
	}
}

func (l *Ledger) keepError(idx int, at int64, lines []string) {
	l.errs = append(l.errs, errEntry{step: idx, at: at, lines: lines})
	if len(l.errs) > keepErrors {
		l.errs = append(l.errs[:0:0], l.errs[len(l.errs)-keepErrors:]...)
	}
}

func (l *Ledger) keepText(idx int, content string) {
	l.texts = append(l.texts, noteEntry{step: idx, text: clip(content, maxModelText)})
	if len(l.texts) > keepTexts {
		l.texts = append(l.texts[:0:0], l.texts[len(l.texts)-keepTexts:]...)
	}
	for _, n := range extractNotes(content) {
		l.notes = append(l.notes, noteEntry{step: idx, text: n})
	}
	if len(l.notes) > keepNotes {
		l.notes = append(l.notes[:0:0], l.notes[len(l.notes)-keepNotes:]...)
	}
}

// trackPlan keeps the newest plan (update_steps) and focus (update_focus)
// the agent published.
func (l *Ledger) trackPlan(idx int, c ToolCall) {
	switch normToolName(c.Name) {
	case "update_steps", "update_plan", "todo_write", "todowrite":
		if idx < l.plan.step {
			return
		}
		v, ok := c.Arg("steps")
		if !ok {
			if v, ok = c.Arg("todos"); !ok {
				v, ok = c.Arg("plan")
			}
		}
		if !ok {
			return
		}
		var items []planItem
		for _, e := range planList(v) {
			m, ok := e.(map[string]any)
			if !ok {
				if s := scalarString(e); s != "" {
					items = append(items, planItem{title: clip(s, 200)})
				}
				continue
			}
			it := planItem{}
			for k, x := range m {
				switch normKey(k) {
				case "title", "content", "step", "description", "name":
					if it.title == "" {
						it.title = clip(scalarString(x), 200)
					}
				case "status", "state":
					it.status = scalarString(x)
				}
			}
			if it.title != "" {
				items = append(items, it)
			}
			if len(items) >= maxPlanItems {
				break
			}
		}
		l.plan.step, l.plan.items = idx, items
	case "update_focus":
		if idx < l.plan.fstep {
			return
		}
		if f := c.ArgString("focus"); f != "" {
			l.plan.fstep, l.plan.focus = idx, clip(f, 400)
		}
	}
}

func planList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case string:
		if dec, _ := decodeEncoded(x, false); dec != nil {
			if list, ok := dec.([]any); ok {
				return list
			}
		}
	}
	return nil
}

func normToolName(name string) string {
	n := normKeyKeepUnderscore(name)
	for i := len(n) - 1; i >= 0; i-- {
		if n[i] == '/' || n[i] == ':' {
			return n[i+1:]
		}
	}
	return n
}

func normKeyKeepUnderscore(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'A' && c <= 'Z':
			b[i] = c + 'a' - 'A'
		case c == '-':
			b[i] = '_'
		}
	}
	return string(b)
}

// --- turns -----------------------------------------------------------------

// Turn aggregates the steps of one turn (see Ledger for numbering).
type Turn struct {
	Index           int           `json:"index"`
	UserInput       string        `json:"userInput,omitempty"`
	StartedAt       time.Time     `json:"startedAt"`
	EndedAt         time.Time     `json:"endedAt"`
	InputTokens     int           `json:"inputTokens"`     // uncached input, summed over responses and compactions
	CacheReadTokens int           `json:"cacheReadTokens"` // cache reads, summed
	OutputTokens    int           `json:"outputTokens"`
	Steps           int           `json:"steps"`
	ToolCalls       int           `json:"toolCalls"`
	ModelLatency    time.Duration `json:"modelLatency"` // sum of PLANNER_RESPONSE gaps (response start → its first tool output)
	ToolLatency     time.Duration `json:"toolLatency"`  // wall-clock time with at least one tool of a response running

	FirstStep   int `json:"firstStep"`
	LastStep    int `json:"lastStep"`
	ToolErrors  int `json:"toolErrors"`
	Compactions int `json:"compactions,omitempty"`
}

func (a *turnAcc) export() Turn {
	t := a.Turn
	if a.startMs != 0 {
		t.StartedAt = time.UnixMilli(a.startMs).UTC()
	}
	if a.endMs != 0 {
		t.EndedAt = time.UnixMilli(a.endMs).UTC()
	}
	t.ModelLatency = time.Duration(a.modelMs) * time.Millisecond
	t.ToolLatency = time.Duration(a.toolMs) * time.Millisecond
	return t
}

// Turns returns every non-empty turn in order.
func (l *Ledger) Turns() []Turn {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.turnsLocked()
}

func (l *Ledger) turnsLocked() []Turn {
	out := make([]Turn, 0, len(l.turns))
	for i := range l.turns {
		if l.turns[i].Steps > 0 {
			out = append(out, l.turns[i].export())
		}
	}
	return out
}

// TurnOf returns the turn a step belongs to. For an index the ledger has not
// seen it returns the turn of the closest preceding step (0 when none).
func (l *Ledger) TurnOf(stepIdx int) int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	pos, found := l.find(stepIdx)
	if found {
		return int(l.metas[pos].turn)
	}
	if pos > 0 {
		return int(l.metas[pos-1].turn)
	}
	return 0
}
