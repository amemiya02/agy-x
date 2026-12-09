package transcript

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	defaultTopN      = 10
	defaultWaterfall = 200
	cacheWindow      = 10              // responses in CacheHitRatio
	maxCacheBusts    = 20              // busts listed in a report
	minBustPrompt    = 4096            // shared prefix (tokens) below which a cache miss is noise
	cacheTTL         = 5 * time.Minute // implicit prompt-cache lifetime
	mediaTokens      = 258             // Gemini's base cost of one image
	maxRepeatSteps   = 20
	recentTurns      = 20
)

// XRayOptions tunes XRay.
type XRayOptions struct {
	ContextWindow  int             // tokens (0 = config context_window)
	MCPSchemas     []MCPSchemaCost // optional probe results (server, tools, bytes)
	TopN           int             // offenders and repeats (default 10)
	WaterfallSteps int             // most recent steps in the waterfall (default 200)
}

// MCPSchemaCost is the measured size of one MCP server's tool schemas.
type MCPSchemaCost struct {
	Server string `json:"server"`
	Tools  int    `json:"tools"`
	Bytes  int    `json:"bytes"`
}

// Report is the context X-Ray used by /ctx, x_context_xray and the side panel.
//
// The "live window" is the part of the conversation still in context: the
// steps from the last CHECKPOINT (host compaction) on, or all steps when the
// conversation was never compacted. Composition, Offenders and Repeats cover
// the live window; CacheBusts, Totals and Turns cover the whole conversation.
type Report struct {
	ConversationID  string          `json:"conversationId"`
	Model           string          `json:"model,omitempty"`
	Steps           int             `json:"steps"`
	Turns           int             `json:"turns"`
	LastInputTokens int             `json:"lastInputTokens"` // prompt of the latest response (input + cache reads) = current context size
	ContextWindow   int             `json:"contextWindow"`
	UsedPct         float64         `json:"usedPct"`
	CacheHitRatio   float64         `json:"cacheHitRatio"` // cache_read / prompt over the last 10 responses
	CacheBusts      []CacheBust     `json:"cacheBusts"`
	Composition     []Slice         `json:"composition"`
	Waterfall       []WaterfallItem `json:"waterfall"`
	Offenders       []Offender      `json:"offenders"`
	Repeats         []Repeat        `json:"repeats"`
	Compactions     []int           `json:"compactions"` // CHECKPOINT step indexes
	Suggestions     []string        `json:"suggestions"`
	Totals          Totals          `json:"totals"`

	LiveFrom    int    `json:"liveFrom"` // first step index of the live window
	RecentTurns []Turn `json:"recentTurns"`
}

// CacheBust is a response whose prompt prefix missed the cache.
type CacheBust struct {
	Step             int       `json:"step"`
	Turn             int       `json:"turn"`
	At               time.Time `json:"at"`
	PromptTokens     int       `json:"promptTokens"`
	CacheReadTokens  int       `json:"cacheReadTokens"`
	PrevPromptTokens int       `json:"prevPromptTokens"`
	LostTokens       int       `json:"lostTokens"` // shared prefix that had to be reprocessed
	Reason           string    `json:"reason"`     // compaction | model switch (a → b) | idle Nm (cache expired) | prefix changed
}

// Slice is one composition category.
type Slice struct {
	Category string  `json:"category"`
	Tokens   int     `json:"tokens"` // estimated (textutil.EstimateTokens) unless measured
	Bytes    int     `json:"bytes"`
	Steps    int     `json:"steps"`
	Pct      float64 `json:"pct"`
}

// WaterfallItem is one step on the UI timeline.
type WaterfallItem struct {
	Step         int       `json:"step"`
	Turn         int       `json:"turn"`
	Kind         string    `json:"kind"` // user | model | tool | system | compaction | error | other
	Tool         string    `json:"tool,omitempty"`
	Target       string    `json:"target,omitempty"`
	Status       string    `json:"status,omitempty"`
	Failed       bool      `json:"failed,omitempty"`
	Start        time.Time `json:"start"`
	OffsetMs     int64     `json:"offsetMs"` // from the first item
	DurationMs   int64     `json:"durationMs"`
	Tokens       int       `json:"tokens"`                 // the step's own contribution (output tokens for responses)
	PromptTokens int       `json:"promptTokens,omitempty"` // responses: prompt size
}

// Offender is a step (or group of steps) costing a lot of context.
type Offender struct {
	Step   int    `json:"step"`
	Turn   int    `json:"turn"`
	Kind   string `json:"kind"` // large_read | verbose_command | large_output | large_args | repeated_read | repeated_command
	Tool   string `json:"tool,omitempty"`
	Target string `json:"target,omitempty"`
	Bytes  int    `json:"bytes"`
	Tokens int    `json:"tokens"`
	Count  int    `json:"count,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Repeat is a file read or command run more than once.
type Repeat struct {
	Kind      string `json:"kind"` // read | command
	Target    string `json:"target"`
	Count     int    `json:"count"`
	Redundant int    `json:"redundant"` // repeats with nothing changed in between
	Steps     []int  `json:"steps"`
	Bytes     int    `json:"bytes"`  // size of the redundant outputs
	Tokens    int    `json:"tokens"` // estimated tokens of the redundant outputs
}

// Totals are whole-conversation sums.
type Totals struct {
	Steps           int           `json:"steps"`
	Responses       int           `json:"responses"`
	UserInputs      int           `json:"userInputs"`
	ToolCalls       int           `json:"toolCalls"`
	ToolOutputs     int           `json:"toolOutputs"`
	ToolErrors      int           `json:"toolErrors"`
	Compactions     int           `json:"compactions"`
	InputTokens     int           `json:"inputTokens"`
	CacheReadTokens int           `json:"cacheReadTokens"`
	OutputTokens    int           `json:"outputTokens"`
	ContentBytes    int           `json:"contentBytes"`
	ThinkingBytes   int           `json:"thinkingBytes"`
	ArgsBytes       int           `json:"argsBytes"`
	ToolOutputBytes int           `json:"toolOutputBytes"`
	ModelLatency    time.Duration `json:"modelLatency"`
	ToolLatency     time.Duration `json:"toolLatency"`
	CacheBusts      int           `json:"cacheBusts"`
	CacheBustTokens int           `json:"cacheBustTokens"`
	BaselineTokens  int           `json:"baselineTokens"` // est. fixed prompt overhead: system prompt, rules, tool schemas
}

// XRay builds the context report used by /ctx, x_context_xray and the side panel.
func (l *Ledger) XRay(opts XRayOptions) Report {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if opts.ContextWindow <= 0 {
		opts.ContextWindow = l.cfg.ContextWindow
	}
	if opts.TopN <= 0 {
		opts.TopN = defaultTopN
	}
	if opts.WaterfallSteps <= 0 {
		opts.WaterfallSteps = defaultWaterfall
	}
	r := Report{ConversationID: l.conv, Steps: len(l.metas), Turns: l.curTurn, ContextWindow: opts.ContextWindow,
		CacheBusts: []CacheBust{}, Composition: []Slice{}, Waterfall: []WaterfallItem{}, Offenders: []Offender{},
		Repeats: []Repeat{}, Compactions: []int{}, Suggestions: []string{}}

	live := l.totalsAndCache(&r)
	if live < len(l.metas) {
		r.LiveFrom = l.metas[live].index
	}
	if r.ContextWindow > 0 {
		r.UsedPct = 100 * float64(r.LastInputTokens) / float64(r.ContextWindow)
	}
	turns := l.turnsLocked()
	for _, t := range turns {
		r.Totals.ModelLatency += t.ModelLatency
		r.Totals.ToolLatency += t.ToolLatency
	}
	r.RecentTurns = turns[max(0, len(turns)-recentTurns):]
	r.Composition = l.composition(live, r.LastInputTokens, r.Totals.BaselineTokens, opts.MCPSchemas)
	r.Waterfall = l.waterfall(opts.WaterfallSteps)
	repeats := l.repeats(live)
	r.Offenders = l.offenders(live, repeats, opts.TopN)
	if len(repeats) > opts.TopN {
		repeats = repeats[:opts.TopN]
	}
	r.Repeats = repeats
	r.Suggestions = l.suggest(&r, live, opts.MCPSchemas)
	return r
}

// totalsAndCache fills totals, token and cache figures and returns the
// position where the live window starts.
func (l *Ledger) totalsAndCache(r *Report) int {
	live := 0
	prevPR, lastCkpt, firstPR := -1, -1, -1
	var recent []int // positions of responses with a prompt
	t := &r.Totals
	for i := range l.metas {
		m := &l.metas[i]
		t.Steps++
		t.ContentBytes += int(m.bytes)
		switch m.kind {
		case kUser:
			t.UserInputs++
		case kCheckpoint:
			t.Compactions++
			t.InputTokens += int(m.in)
			t.CacheReadTokens += int(m.cache)
			t.OutputTokens += int(m.out)
			r.Compactions = append(r.Compactions, m.index)
			live, lastCkpt = i, i
		case kGeneric:
			t.ToolOutputs++
			t.ToolOutputBytes += int(m.bytes)
			if m.failed() {
				t.ToolErrors++
			}
		case kPlanner:
			t.Responses++
			t.InputTokens += int(m.in)
			t.CacheReadTokens += int(m.cache)
			t.OutputTokens += int(m.out)
			t.ThinkingBytes += int(m.think)
			t.ArgsBytes += int(m.args)
			if m.ext != nil {
				t.ToolCalls += len(m.ext.calls)
				if m.ext.model != "" {
					r.Model = m.ext.model
				}
			}
			if m.prompt() <= 0 {
				continue
			}
			if firstPR < 0 {
				firstPR = i
			}
			r.LastInputTokens = m.prompt()
			recent = append(recent, i)
			if len(recent) > cacheWindow {
				recent = recent[1:]
			}
			if prevPR >= 0 {
				if b, ok := l.bust(&l.metas[prevPR], m, lastCkpt > prevPR); ok {
					t.CacheBusts++
					t.CacheBustTokens += b.LostTokens
					r.CacheBusts = append(r.CacheBusts, b)
					if len(r.CacheBusts) > maxCacheBusts {
						r.CacheBusts = r.CacheBusts[1:]
					}
				}
			}
			prevPR = i
		}
	}
	var cached, prompt int
	for _, i := range recent {
		cached += int(l.metas[i].cache)
		prompt += l.metas[i].prompt()
	}
	if prompt > 0 {
		r.CacheHitRatio = float64(cached) / float64(prompt)
	}
	if firstPR >= 0 {
		before := 0
		for i := 0; i < firstPR; i++ {
			before += int(l.metas[i].bytes) + int(l.metas[i].args)
		}
		t.BaselineTokens = max(0, l.metas[firstPR].prompt()-textutil.EstimateTokens(before))
	}
	return live
}

// bust reports whether cur missed the prompt cache that prev warmed.
func (l *Ledger) bust(prev, cur *stepMeta, compacted bool) (CacheBust, bool) {
	shared := min(prev.prompt(), cur.prompt())
	if shared < minBustPrompt || int(cur.cache) >= shared/2 {
		return CacheBust{}, false
	}
	b := CacheBust{Step: cur.index, Turn: int(cur.turn), At: cur.time(), PromptTokens: cur.prompt(),
		CacheReadTokens: int(cur.cache), PrevPromptTokens: prev.prompt(), LostTokens: shared - int(cur.cache)}
	prevModel, curModel := "", ""
	if prev.ext != nil {
		prevModel = prev.ext.model
	}
	if cur.ext != nil {
		curModel = cur.ext.model
	}
	idle := time.Duration(0)
	if prev.at != 0 && cur.at != 0 {
		idle = time.Duration(cur.at-prev.at-int64(prev.dur)) * time.Millisecond
	}
	switch {
	case compacted:
		b.Reason = "compaction"
	case prevModel != "" && curModel != "" && prevModel != curModel:
		b.Reason = fmt.Sprintf("model switch (%s → %s)", prevModel, curModel)
	case idle > cacheTTL:
		b.Reason = fmt.Sprintf("idle %s (cache expired)", fmtDur(idle))
	default:
		b.Reason = "prefix changed"
	}
	return b, true
}

// isFileRead reports calls that pull file contents into context.
func isFileRead(c *callMeta) bool {
	if c.class != cRead || c.target == "" {
		return false
	}
	n := strings.ToLower(c.name)
	return strings.Contains(n, "read") || strings.Contains(n, "view") || strings.Contains(n, "file") || strings.Contains(n, "cat")
}

func (l *Ledger) composition(live, prompt, baseline int, mcp []MCPSchemaCost) []Slice {
	cats := map[string]*Slice{}
	add := func(name string, bytes, tokens int) {
		if bytes <= 0 && tokens <= 0 {
			return
		}
		s := cats[name]
		if s == nil {
			s = &Slice{Category: name}
			cats[name] = s
		}
		s.Bytes += bytes
		s.Tokens += tokens
		s.Steps++
	}
	addBytes := func(name string, bytes int) { add(name, bytes, textutil.EstimateTokens(bytes)) }
	for i := live; i < len(l.metas); i++ {
		m := &l.metas[i]
		switch m.kind {
		case kCheckpoint:
			addBytes("compaction", int(m.bytes))
		case kUser:
			addBytes("user", int(m.bytes))
		case kPlanner:
			addBytes("model", int(m.bytes)+int(m.args))
			addBytes("thinking", int(m.think))
		case kGeneric:
			c := l.callOf(m)
			switch {
			case c == nil:
				addBytes("tool:other", int(m.bytes))
			case isFileRead(c):
				addBytes("file reads", int(m.bytes))
			default:
				addBytes("tool:"+c.name, int(m.bytes))
			}
		default:
			addBytes("system/injected", int(m.bytes))
		}
		if m.media > 0 {
			add("media", 0, int(m.media)*mediaTokens)
		}
	}
	mcpTokens := 0
	for _, s := range mcp {
		tk := textutil.EstimateTokens(s.Bytes)
		mcpTokens += tk
		add("mcp:"+s.Server, s.Bytes, tk)
	}
	if fixed := baseline - mcpTokens; fixed > 0 {
		add("system prompt & tools", 0, fixed)
	}
	sum := 0
	for _, s := range cats {
		sum += s.Tokens
	}
	if prompt > sum {
		add("unattributed", 0, prompt-sum)
		sum = prompt
	}
	out := make([]Slice, 0, len(cats))
	for _, s := range cats {
		if sum > 0 {
			s.Pct = 100 * float64(s.Tokens) / float64(sum)
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Category < out[j].Category
	})
	return out
}

func (l *Ledger) waterfall(n int) []WaterfallItem {
	start := max(0, len(l.metas)-n)
	out := make([]WaterfallItem, 0, len(l.metas)-start)
	var origin int64
	for i := start; i < len(l.metas); i++ {
		m := &l.metas[i]
		if origin == 0 && m.at != 0 {
			origin = m.at
		}
		it := WaterfallItem{Step: m.index, Turn: int(m.turn), Kind: m.kind.String(), Status: m.status(),
			Failed: m.failed(), Start: m.time(), DurationMs: int64(m.dur)}
		if m.at != 0 && origin != 0 {
			it.OffsetMs = m.at - origin
		}
		switch m.kind {
		case kPlanner:
			it.Tokens, it.PromptTokens = int(m.out), m.prompt()
			if m.ext != nil && len(m.ext.calls) > 0 {
				names := make([]string, len(m.ext.calls))
				for j := range m.ext.calls {
					names[j] = m.ext.calls[j].name
				}
				it.Tool = strings.Join(names, ",")
			}
		case kGeneric:
			it.Tokens = textutil.EstimateTokens(int(m.bytes))
			if c := l.callOf(m); c != nil {
				it.Tool, it.Target = c.name, c.target
			}
		case kCheckpoint:
			it.Tokens = int(m.out)
		default:
			it.Tokens = textutil.EstimateTokens(int(m.bytes))
		}
		out = append(out, it)
	}
	return out
}

var (
	mutatingRE = lazyre.New(`(?i)(\bgit\s+(?:checkout|switch|reset|restore|stash|pull|merge|rebase|apply|am|cherry-pick|revert|clean|mv|rm|commit)\b|\bsed\s+(?:-[a-z]*i|--in-place)|\bperl\s+-[a-z]*i|(?:^|[;&|(]\s*|\s)(?:mv|cp|rm|touch|patch|mkdir|rmdir|ln|chmod|truncate|tee|install|unzip|tar)\s|\s-w\b|--write\b|--fix\b|\bgo\s+(?:generate|get|mod\s+(?:tidy|download))\b|\b(?:npm|pnpm|yarn|pip|cargo|bun)\s+(?:install|add|remove|update|i|uninstall)\b)`)
	redirectRE = lazyre.New(`(?:^|[^0-9&>=-])>{1,2}\s*([^\s&|;>]+)`)
)

// mutating reports whether a command line may change files.
func mutating(cmd string) bool {
	if mutatingRE.MatchString(cmd) {
		return true
	}
	for _, m := range redirectRE.FindAllStringSubmatch(cmd, -1) {
		if t := m[1]; t != "/dev/null" && !strings.EqualFold(t, "nul") && !strings.HasPrefix(t, "&") {
			return true
		}
	}
	return false
}

type repAcc struct {
	Repeat
	state [2]int
}

// repeats finds files re-read and commands re-run in the live window. A
// repeat is redundant when nothing that could change its result happened in
// between: no write to that file (reads) or no write at all (commands), and
// no command that may modify files.
func (l *Ledger) repeats(live int) []Repeat {
	globalMut, writes := 0, 0
	fileGen := map[string]int{}
	accs := map[string]*repAcc{}
	var order []string
	note := func(kind, key, target string, state [2]int, m *stepMeta) {
		k := kind + "\x00" + key
		a := accs[k]
		if a == nil {
			a = &repAcc{Repeat: Repeat{Kind: kind, Target: target}}
			accs[k] = a
			order = append(order, k)
		} else if a.state == state {
			a.Redundant++
			a.Bytes += int(m.bytes)
			a.Tokens += textutil.EstimateTokens(int(m.bytes))
		}
		a.Count++
		a.state = state
		if len(a.Steps) < maxRepeatSteps {
			a.Steps = append(a.Steps, m.index)
		}
	}
	for i := live; i < len(l.metas); i++ {
		m := &l.metas[i]
		if m.kind != kGeneric {
			continue
		}
		c := l.callOf(m)
		if c == nil {
			continue
		}
		switch {
		case c.class == cWrite:
			if !m.failed() {
				writes++
				for _, p := range c.allPaths() {
					fileGen[p]++
				}
			}
		case c.class == cCommand && c.target != "":
			cmd := oneLine(c.target)
			note("command", cmd, cmd, [2]int{globalMut, writes}, m)
			if mutating(cmd) {
				globalMut++
			}
		case isFileRead(c):
			target := c.target
			if c.rng != "" {
				target += ":" + c.rng
			}
			note("read", target, target, [2]int{globalMut, fileGen[c.target]}, m)
		}
	}
	out := make([]Repeat, 0)
	for _, k := range order {
		if a := accs[k]; a.Redundant > 0 {
			out = append(out, a.Repeat)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Redundant > out[j].Redundant
	})
	return out
}

func (l *Ledger) offenders(live int, repeats []Repeat, topN int) []Offender {
	var out []Offender
	largeRead, verbose := l.cfg.LargeReadBytes, l.cfg.VerboseOutputBytes
	for i := live; i < len(l.metas); i++ {
		m := &l.metas[i]
		switch m.kind {
		case kGeneric:
			b := int(m.bytes)
			c := l.callOf(m)
			o := Offender{Step: m.index, Turn: int(m.turn), Bytes: b, Tokens: textutil.EstimateTokens(b)}
			if c != nil {
				o.Tool, o.Target = c.name, c.target
			}
			switch {
			case c != nil && c.class == cRead && b >= largeRead:
				o.Kind = "large_read"
				o.Note = "whole-file read; use x_code_outline and line ranges"
			case c != nil && c.class == cCommand && b >= verbose:
				o.Kind = "verbose_command"
				o.Note = "verbose output; filter it (tail, grep, quiet flags)"
			case b >= verbose:
				o.Kind = "large_output"
			default:
				continue
			}
			out = append(out, o)
		case kPlanner:
			if m.ext == nil {
				continue
			}
			for j := range m.ext.calls {
				c := &m.ext.calls[j]
				if int(c.size) >= largeRead {
					out = append(out, Offender{Step: m.index, Turn: int(m.turn), Kind: "large_args", Tool: c.name, Target: c.target,
						Bytes: int(c.size), Tokens: textutil.EstimateTokens(int(c.size)), Note: "large arguments; prefer targeted edits over whole-file writes"})
				}
			}
		}
	}
	byStep := map[int]int{}
	for i, o := range out {
		if o.Kind != "large_args" {
			byStep[o.Step] = i
		}
	}
	for _, rp := range repeats {
		note := fmt.Sprintf("%d of %d repeated with nothing changed in between", rp.Redundant, rp.Count)
		last := -1
		if len(rp.Steps) > 0 {
			last = rp.Steps[len(rp.Steps)-1]
		}
		if i, ok := byStep[last]; ok {
			// Already listed as a large output: annotate instead of listing it twice.
			out[i].Count = rp.Count
			out[i].Note += "; " + note
			continue
		}
		kind := "repeated_read"
		if rp.Kind == "command" {
			kind = "repeated_command"
		}
		o := Offender{Step: last, Kind: kind, Target: rp.Target, Tokens: rp.Tokens, Bytes: rp.Bytes, Count: rp.Count, Note: note}
		if m := l.meta(last); m != nil {
			o.Turn = int(m.turn)
			if c := l.callOf(m); c != nil {
				o.Tool = c.name
			}
		}
		out = append(out, o)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Step > out[j].Step
	})
	if len(out) > topN {
		out = out[:topN]
	}
	if out == nil {
		out = []Offender{}
	}
	return out
}

func (l *Ledger) suggest(r *Report, live int, mcp []MCPSchemaCost) []string {
	var out []string
	switch {
	case r.UsedPct >= 85:
		out = append(out, fmt.Sprintf("Context is %.0f%% full (%s of %s tokens): run x_context_compact with the current intent now, before the host compacts on its own.",
			r.UsedPct, fmtTokens(r.LastInputTokens), fmtTokens(r.ContextWindow)))
	case r.UsedPct >= 60:
		out = append(out, fmt.Sprintf("Context is %.0f%% full (%s of %s tokens): plan an x_context_compact at the next milestone.",
			r.UsedPct, fmtTokens(r.LastInputTokens), fmtTokens(r.ContextWindow)))
	}
	var reads, cmds, readBytes, cmdBytes int
	var bigRead, bigCmd Offender
	for i := live; i < len(l.metas); i++ {
		m := &l.metas[i]
		if m.kind != kGeneric {
			continue
		}
		c := l.callOf(m)
		if c == nil {
			continue
		}
		b := int(m.bytes)
		switch {
		case c.class == cRead && b >= l.cfg.LargeReadBytes:
			reads++
			readBytes += b
			if b > bigRead.Bytes {
				bigRead = Offender{Bytes: b, Target: c.target}
			}
		case c.class == cCommand && b >= l.cfg.VerboseOutputBytes:
			cmds++
			cmdBytes += b
			if b > bigCmd.Bytes {
				bigCmd = Offender{Bytes: b, Target: c.target}
			}
		}
	}
	if reads > 0 {
		out = append(out, fmt.Sprintf("Use x_code_outline and read line ranges instead of whole files: %d large file read%s cost ~%s tokens (largest: %s, %s).",
			reads, plural(reads), fmtTokens(textutil.EstimateTokens(readBytes)), shortPath(bigRead.Target, 80), textutil.HumanBytes(int64(bigRead.Bytes))))
	}
	if cmds > 0 {
		out = append(out, fmt.Sprintf("Filter verbose command output (| tail -n 80, grep, -q/--quiet): %d command%s produced ~%s tokens (largest: `%s`, %s).",
			cmds, plural(cmds), fmtTokens(textutil.EstimateTokens(cmdBytes)), clip(oneLine(bigCmd.Target), 80), textutil.HumanBytes(int64(bigCmd.Bytes))))
	}
	for i, rp := range r.Repeats {
		if i == 3 {
			break
		}
		what := "was read"
		if rp.Kind == "command" {
			what = "was run"
		}
		out = append(out, fmt.Sprintf("%s %s %d times (%d with nothing changed in between, ~%s tokens): reuse the earlier result.",
			quoteTarget(rp), what, rp.Count, rp.Redundant, fmtTokens(rp.Tokens)))
	}
	var busts, lost int
	reasons := map[string]int{}
	liveFrom := r.LiveFrom
	for _, b := range r.CacheBusts {
		if b.Reason == "compaction" || b.Step < liveFrom {
			continue
		}
		busts++
		lost += b.LostTokens
		reasons[bustKind(b.Reason)]++
	}
	if busts > 0 {
		out = append(out, fmt.Sprintf("%d prompt-cache bust%s reprocessed ~%s tokens (%s): keep rules, skills and MCP servers stable mid-conversation and avoid idle gaps over %s.",
			busts, plural(busts), fmtTokens(lost), joinCounts(reasons), fmtDur(cacheTTL)))
	} else if r.Totals.Responses >= cacheWindow && r.CacheHitRatio < 0.5 && r.LastInputTokens >= minBustPrompt {
		out = append(out, fmt.Sprintf("Prompt-cache hit ratio is %.0f%% over the last %d responses: the prompt prefix keeps changing (dynamic rules or injected context).",
			100*r.CacheHitRatio, cacheWindow))
	}
	if len(mcp) > 0 {
		total, tools := 0, 0
		biggest := MCPSchemaCost{}
		for _, s := range mcp {
			total += s.Bytes
			tools += s.Tools
			if s.Bytes > biggest.Bytes {
				biggest = s
			}
		}
		tk := textutil.EstimateTokens(total)
		if tk >= 10000 || (r.LastInputTokens > 0 && tk*20 >= r.LastInputTokens) {
			out = append(out, fmt.Sprintf("MCP tool schemas cost ~%s tokens on every request (%d tools; largest: %s with %d tools, ~%s): disable unused servers or tools.",
				fmtTokens(tk), tools, biggest.Server, biggest.Tools, fmtTokens(textutil.EstimateTokens(biggest.Bytes))))
		}
	}
	if r.Totals.Compactions >= 2 && r.UsedPct >= 50 {
		out = append(out, fmt.Sprintf("The host compacted this conversation %d times: start a fresh conversation from an x_context_compact brief to drop stale context.", r.Totals.Compactions))
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func quoteTarget(rp Repeat) string {
	if rp.Kind == "command" {
		return "`" + clip(rp.Target, 80) + "`"
	}
	return shortPath(rp.Target, 80)
}

func bustKind(reason string) string {
	switch {
	case strings.HasPrefix(reason, "model switch"):
		return "model switch"
	case strings.HasPrefix(reason, "idle"):
		return "idle"
	}
	return reason
}

func joinCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s ×%d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// fmtTokens renders a token count compactly (812, 12.4k, 1.2M).
func fmtTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}

func fmtDur(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d >= time.Second:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// Text renders a compact model-facing summary (≤ textutil.ModelCap).
func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Context X-Ray: conversation %s", r.ConversationID)
	if r.Model != "" {
		fmt.Fprintf(&b, " (%s)", r.Model)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "Context: %s / %s tokens (%.1f%%) · %d steps · %d turns", fmtTokens(r.LastInputTokens), fmtTokens(r.ContextWindow), r.UsedPct, r.Steps, r.Turns)
	if len(r.Compactions) > 0 {
		fmt.Fprintf(&b, " · compacted %d× (last at step %d)", len(r.Compactions), r.Compactions[len(r.Compactions)-1])
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "Cache: %.0f%% hit over the last %d responses · %d bust%s (~%s tokens reprocessed)",
		100*r.CacheHitRatio, cacheWindow, r.Totals.CacheBusts, plural(r.Totals.CacheBusts), fmtTokens(r.Totals.CacheBustTokens))
	if n := len(r.CacheBusts); n > 0 {
		last := r.CacheBusts[n-1]
		fmt.Fprintf(&b, "; last at step %d: %s", last.Step, last.Reason)
	}
	b.WriteByte('\n')
	if len(r.Composition) > 0 {
		b.WriteString("\nComposition (est. tokens):\n")
		for i, s := range r.Composition {
			if i == 12 {
				fmt.Fprintf(&b, "  … %d more categories\n", len(r.Composition)-i)
				break
			}
			fmt.Fprintf(&b, "  %-24s %7s  %4.1f%%\n", clip(s.Category, 24), fmtTokens(s.Tokens), s.Pct)
		}
	}
	if len(r.Offenders) > 0 {
		b.WriteString("\nTop offenders:\n")
		for i, o := range r.Offenders {
			fmt.Fprintf(&b, "  %d. step %d %s", i+1, o.Step, o.Kind)
			if o.Tool != "" {
				fmt.Fprintf(&b, " %s", o.Tool)
			}
			if o.Target != "" {
				fmt.Fprintf(&b, " %s", clip(oneLine(o.Target), 100))
			}
			fmt.Fprintf(&b, ": ~%s tokens", fmtTokens(o.Tokens))
			if o.Count > 0 {
				fmt.Fprintf(&b, " (%d×)", o.Count)
			}
			b.WriteByte('\n')
		}
	}
	if len(r.Repeats) > 0 {
		b.WriteString("\nRepeats:\n")
		for _, rp := range r.Repeats {
			fmt.Fprintf(&b, "  %s %s ×%d (%d redundant, ~%s tokens)\n", rp.Kind, clip(oneLine(rp.Target), 100), rp.Count, rp.Redundant, fmtTokens(rp.Tokens))
		}
	}
	t := r.Totals
	fmt.Fprintf(&b, "\nTotals: %d responses · %d tool calls (%d failed) · input %s · cache reads %s · output %s · model %s · tools %s\n",
		t.Responses, t.ToolCalls, t.ToolErrors, fmtTokens(t.InputTokens), fmtTokens(t.CacheReadTokens), fmtTokens(t.OutputTokens),
		fmtDur(t.ModelLatency), fmtDur(t.ToolLatency))
	if len(r.Suggestions) > 0 {
		b.WriteString("\nSuggestions:\n")
		for _, s := range r.Suggestions {
			fmt.Fprintf(&b, "  - %s\n", s)
		}
	}
	return textutil.Truncate(b.String(), textutil.ModelCap)
}
