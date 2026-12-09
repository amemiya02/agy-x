package transcript

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/textutil"
)

func TestXRayFixture(t *testing.T) {
	steps := fixtureSteps(t)
	l := fixtureLedger(t)
	r := l.XRay(XRayOptions{ContextWindow: 100_000})

	if r.ConversationID != "conv-fixture" || r.Steps != 27 || r.Turns != 2 || r.Model != "gemini-test-flash" {
		t.Fatalf("header: %+v", r)
	}
	if r.LastInputTokens != 12090 || r.ContextWindow != 100_000 || math.Abs(r.UsedPct-12.09) > 1e-9 {
		t.Fatalf("context: last %d window %d used %.4f", r.LastInputTokens, r.ContextWindow, r.UsedPct)
	}
	if want := 54170.0 / 78880.0; math.Abs(r.CacheHitRatio-want) > 1e-9 {
		t.Fatalf("cache hit ratio %.6f, want %.6f", r.CacheHitRatio, want)
	}
	wantBusts := []CacheBust{
		{Step: 13, Turn: 2, At: fixtureT0.Add(441 * time.Second), PromptTokens: 7500, CacheReadTokens: 0, PrevPromptTokens: 7310, LostTokens: 7310, Reason: "idle 6m (cache expired)"},
		{Step: 19, Turn: 2, At: fixtureT0.Add(505 * time.Second), PromptTokens: 9400, CacheReadTokens: 0, PrevPromptTokens: 7500, LostTokens: 7500, Reason: "compaction"},
	}
	if !reflect.DeepEqual(r.CacheBusts, wantBusts) {
		t.Fatalf("busts:\n got %+v\nwant %+v", r.CacheBusts, wantBusts)
	}
	if !reflect.DeepEqual(r.Compactions, []int{18}) || r.LiveFrom != 18 {
		t.Fatalf("compactions %v live %d", r.Compactions, r.LiveFrom)
	}

	before := textutil.EstimateTokens(stepByIndex(t, steps, 0).ContentBytes() + stepByIndex(t, steps, 1).ContentBytes())
	wantTotals := Totals{Steps: 27, Responses: 9, UserInputs: 2, ToolCalls: 12, ToolOutputs: 12, ToolErrors: 2, Compactions: 1,
		InputTokens: 27010, CacheReadTokens: 60270, OutputTokens: 4965, ModelLatency: 34 * time.Second, ToolLatency: 56 * time.Second,
		CacheBusts: 2, CacheBustTokens: 14810, BaselineTokens: 5210 - before}
	got := r.Totals
	got.ContentBytes, got.ThinkingBytes, got.ArgsBytes, got.ToolOutputBytes = 0, 0, 0, 0
	if !reflect.DeepEqual(got, wantTotals) {
		t.Fatalf("totals:\n got %+v\nwant %+v", got, wantTotals)
	}
	var outBytes int
	for _, s := range steps {
		if s.Type == TypeGeneric {
			outBytes += s.ContentBytes()
		}
	}
	if r.Totals.ToolOutputBytes != outBytes || r.Totals.ThinkingBytes != len(stepByIndex(t, steps, 2).Thinking) {
		t.Fatalf("byte totals: %+v", r.Totals)
	}

	// Composition covers the live window (from the compaction on).
	cats := map[string]Slice{}
	pct := 0.0
	for i, s := range r.Composition {
		cats[s.Category] = s
		pct += s.Pct
		if i > 0 && s.Tokens > r.Composition[i-1].Tokens {
			t.Fatalf("composition not sorted: %+v", r.Composition)
		}
	}
	if math.Abs(pct-100) > 1e-6 {
		t.Fatalf("composition sums to %.4f%%", pct)
	}
	reads := stepByIndex(t, steps, 20).ContentBytes() + stepByIndex(t, steps, 25).ContentBytes()
	if s := cats["file reads"]; s.Bytes != reads || s.Steps != 2 {
		t.Fatalf("file reads slice: %+v", s)
	}
	if s := cats["compaction"]; s.Bytes != stepByIndex(t, steps, 18).ContentBytes() || s.Steps != 1 {
		t.Fatalf("compaction slice: %+v", s)
	}
	if s := cats["model"]; s.Bytes < 28013+2000 {
		t.Fatalf("model slice must include elided arguments: %+v", s)
	}
	for _, want := range []string{"tool:write_file", "tool:run_command", "system prompt & tools"} {
		if _, ok := cats[want]; !ok {
			t.Fatalf("missing category %q in %+v", want, r.Composition)
		}
	}
	for _, absent := range []string{"user", "thinking", "tool:update_steps", "media"} {
		if _, ok := cats[absent]; ok {
			t.Fatalf("category %q is outside the live window: %+v", absent, r.Composition)
		}
	}

	// Offenders: the truncated whole-file write, the two large reads and the
	// redundant re-read; the verbose suite run predates the compaction.
	kinds := []string{}
	for _, o := range r.Offenders {
		kinds = append(kinds, o.Kind+"@"+itoa(o.Step))
	}
	if !reflect.DeepEqual(kinds, []string{"large_args@19", "large_read@25", "large_read@20"}) {
		t.Fatalf("offenders: %+v", r.Offenders)
	}
	if o := r.Offenders[0]; o.Tool != "write_file" || o.Target != native("/work/shop/internal/api/memstore.go") || o.Tokens < 7000 {
		t.Fatalf("large_args: %+v", o)
	}
	if o := r.Offenders[1]; o.Count != 2 || !strings.Contains(o.Note, "1 of 2 repeated") {
		t.Fatalf("re-read should annotate the large read: %+v", o)
	}
	wantRepeat := Repeat{Kind: "read", Target: native("/work/shop/internal/api/handler.go"), Count: 2, Redundant: 1, Steps: []int{20, 25},
		Bytes: stepByIndex(t, steps, 25).ContentBytes(), Tokens: textutil.EstimateTokens(stepByIndex(t, steps, 25).ContentBytes())}
	if len(r.Repeats) != 1 || !reflect.DeepEqual(r.Repeats[0], wantRepeat) {
		t.Fatalf("repeats: %+v", r.Repeats)
	}

	joined := strings.Join(r.Suggestions, "\n")
	if !strings.Contains(joined, "x_code_outline") || !strings.Contains(joined, "handler.go was read 2 times") {
		t.Fatalf("suggestions: %q", joined)
	}
	for _, unwanted := range []string{"x_context_compact", "cache bust", "MCP"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("unexpected suggestion %q in %q", unwanted, joined)
		}
	}

	// Waterfall.
	if len(r.Waterfall) != 27 {
		t.Fatalf("waterfall items %d", len(r.Waterfall))
	}
	w := map[int]WaterfallItem{}
	for _, it := range r.Waterfall {
		w[it.Step] = it
	}
	if it := w[2]; it.Kind != "model" || it.Tool != "update_focus,read_file,run_command" || it.OffsetMs != 2000 || it.DurationMs != 5000 || it.PromptTokens != 5210 || it.Tokens != 310 {
		t.Fatalf("waterfall model item: %+v", it)
	}
	if it := w[5]; it.Kind != "tool" || it.Tool != "run_command" || it.DurationMs != 4000 || !it.Failed || it.OffsetMs != 7000 {
		t.Fatalf("waterfall tool item: %+v", it)
	}
	if it := w[23]; it.Status != StatusRunning || it.DurationMs != 2000 {
		t.Fatalf("waterfall running item: %+v", it)
	}
	if it := w[18]; it.Kind != "compaction" || it.Tokens != 900 {
		t.Fatalf("waterfall compaction item: %+v", it)
	}
	if small := l.XRay(XRayOptions{WaterfallSteps: 5}); len(small.Waterfall) != 5 || small.Waterfall[0].Step != 22 || small.Waterfall[0].OffsetMs != 0 {
		t.Fatalf("bounded waterfall: %+v", small.Waterfall)
	}
	if len(r.RecentTurns) != 3 {
		t.Fatalf("recent turns %d", len(r.RecentTurns))
	}

	text := r.Text()
	for _, want := range []string{"Context X-Ray: conversation conv-fixture (gemini-test-flash)", "12k / 100k tokens (12.1%)", "Top offenders:", "Suggestions:", "compacted 1×"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Text lacks %q:\n%s", want, text)
		}
	}
	if len(text) > textutil.ModelCap || !utf8.ValidString(text) {
		t.Fatal("Text exceeds the model cap")
	}
	if _, err := json.Marshal(r); err != nil {
		t.Fatal(err)
	}
	// XRay does not mutate the ledger.
	if again := l.XRay(XRayOptions{ContextWindow: 100_000}); !reflect.DeepEqual(again, r) {
		t.Fatal("XRay is not repeatable")
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestXRaySuggestionsSynthetic(t *testing.T) {
	b := newBuilder()
	b.user("Migrate the storage layer.")
	b.tick(time.Second).planner("model-a", 10_000, 790_000, 100, "", call("run_command", "CommandLine", "git status --short"))
	b.tick(time.Second).commandOutput(time.Second, 0, " M store.go\n")
	b.tick(time.Second).planner("model-b", 820_000, 0, 100, "", call("run_command", "CommandLine", "git   status --short"))
	b.tick(time.Second).commandOutput(time.Second, 0, " M store.go\n")
	b.tick(time.Second).planner("model-b", 5_000, 820_000, 100, "", call("run_command", "CommandLine", "go test ./..."))
	b.tick(time.Second).commandOutput(2*time.Second, 1, strings.Repeat("store_test.go:12: mismatch\n", 2000)) // ~54 KiB
	b.tick(time.Second).planner("model-b", 5_000, 830_000, 100, "", call("edit_file", "Path", "/w/store.go", "Target", "a", "Replacement", "b"))
	b.tick(time.Second).output(time.Second, "Applied 1 edit")
	b.tick(time.Second).planner("model-b", 5_000, 840_000, 100, "", call("run_command", "CommandLine", "go test ./..."))
	b.tick(time.Second).commandOutput(time.Second, 0, "ok")
	b.tick(time.Second).planner("model-b", 5_000, 850_000, 100, "", call("read_file", "Path", "/w/store.go"))
	b.tick(time.Second).output(time.Second, "package store")
	b.tick(time.Second).planner("model-b", 5_000, 855_000, 100, "", call("run_command", "CommandLine", "sed -i 's/a/b/' store.go"))
	b.tick(time.Second).commandOutput(time.Second, 0, "")
	b.tick(time.Second).planner("model-b", 5_000, 890_000, 100, "", call("read_file", "Path", "/w/store.go"))
	b.tick(time.Second).output(time.Second, "package store")
	l := NewLedger("syn", config.TranscriptConfig{})
	l.Add(b.steps(t)...)
	mcp := []MCPSchemaCost{{Server: "github", Tools: 90, Bytes: 200_000}, {Server: "fs", Tools: 10, Bytes: 8_000}}
	r := l.XRay(XRayOptions{ContextWindow: 1_000_000, MCPSchemas: mcp})

	if r.UsedPct < 89 || len(r.CacheBusts) != 1 || r.CacheBusts[0].Reason != "model switch (model-a → model-b)" || r.CacheBusts[0].LostTokens != 800_000 {
		t.Fatalf("used %.1f busts %+v", r.UsedPct, r.CacheBusts)
	}
	if len(r.Repeats) != 1 || r.Repeats[0].Kind != "command" || r.Repeats[0].Target != "git status --short" || r.Repeats[0].Redundant != 1 {
		t.Fatalf("repeats (go test across an edit and reads across sed -i are not redundant): %+v", r.Repeats)
	}
	joined := strings.Join(r.Suggestions, "\n")
	for _, want := range []string{"x_context_compact with the current intent now", "Filter verbose command output", "`go test ./...`",
		"MCP tool schemas cost ~52k tokens", "largest: github with 90 tools", "model switch ×1", "`git status --short` was run 2 times"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("suggestions lack %q:\n%s", want, joined)
		}
	}
	found := false
	for _, s := range r.Composition {
		if s.Category == "mcp:github" && s.Tokens == 50_000 && s.Bytes == 200_000 {
			found = true
		}
	}
	if !found {
		t.Fatalf("composition lacks mcp:github: %+v", r.Composition)
	}
	if o := r.Offenders[0]; o.Kind != "verbose_command" || o.Target != "go test ./..." {
		t.Fatalf("offenders: %+v", r.Offenders)
	}

	// A prompt that keeps changing without full busts: low hit ratio.
	lb := newBuilder()
	lb.user("go")
	prompt, prev := 5000, 0
	for i := 0; i < 12; i++ {
		cache := prev * 6 / 10
		lb.tick(time.Second).planner("m", prompt-cache, cache, 10, "")
		prev, prompt = prompt, prompt*3/2
	}
	l2 := NewLedger("syn2", config.TranscriptConfig{})
	l2.Add(lb.steps(t)...)
	r2 := l2.XRay(XRayOptions{})
	if len(r2.CacheBusts) != 0 || r2.CacheHitRatio > 0.45 || !strings.Contains(strings.Join(r2.Suggestions, "\n"), "Prompt-cache hit ratio is 40%") {
		t.Fatalf("hit ratio %.3f busts %d suggestions %q", r2.CacheHitRatio, len(r2.CacheBusts), r2.Suggestions)
	}
}

func TestXRayEmptyAndTopN(t *testing.T) {
	l := NewLedger("empty", config.TranscriptConfig{})
	r := l.XRay(XRayOptions{})
	if r.Steps != 0 || r.ContextWindow != DefaultContextWindow || r.UsedPct != 0 || len(r.Composition) != 0 || r.Waterfall == nil || r.Suggestions == nil {
		t.Fatalf("empty report: %+v", r)
	}
	if text := r.Text(); !strings.Contains(text, "0 steps") {
		t.Fatalf("empty text: %s", text)
	}
	raw, err := json.Marshal(r)
	if err != nil || strings.Contains(string(raw), "null") {
		t.Fatalf("empty report JSON should use empty lists: %s %v", raw, err)
	}

	b := newBuilder()
	b.user("read everything")
	for i := 0; i < 30; i++ {
		b.planner("m", 100, 0, 1, "", call("read_file", "Path", "/w/f"+itoa(i)+".go"))
		b.output(time.Second, strings.Repeat("x", 20_000+i))
	}
	l.Add(b.steps(t)...)
	r = l.XRay(XRayOptions{TopN: 3})
	if len(r.Offenders) != 3 || r.Offenders[0].Target != native("/w/f29.go") {
		t.Fatalf("topN offenders: %+v", r.Offenders)
	}
	r = l.XRay(XRayOptions{})
	if len(r.Offenders) != defaultTopN {
		t.Fatalf("default topN: %d", len(r.Offenders))
	}
}

func TestMutatingCommands(t *testing.T) {
	yes := []string{"git checkout main", "sed -i 's/a/b/' x.go", "gofmt -w .", "prettier --write src", "echo x > out.txt",
		"cat a >> b.log", "rm -rf build", "npm install", "go generate ./...", "eslint --fix .", "cd x && mv a b", "tee log.txt"}
	no := []string{"git status", "go test ./... 2>&1", "ls -la", "grep -rn foo . >/dev/null", "go vet ./...", "cat a.go", "echo a -> b"}
	for _, c := range yes {
		if !mutating(c) {
			t.Errorf("%q should be mutating", c)
		}
	}
	for _, c := range no {
		if mutating(c) {
			t.Errorf("%q should not be mutating", c)
		}
	}
}
