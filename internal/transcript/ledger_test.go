package transcript

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

var fixtureT0 = time.Date(2026, 11, 3, 9, 15, 0, 0, time.UTC)

func TestLedgerFixtureTurns(t *testing.T) {
	l := fixtureLedger(t)
	turns := l.Turns()
	if len(turns) != 3 {
		t.Fatalf("turns: %+v", turns)
	}
	sec := func(s int) time.Time { return fixtureT0.Add(time.Duration(s) * time.Second) }
	want := []Turn{
		{Index: 0, StartedAt: sec(0), EndedAt: sec(0), Steps: 1, FirstStep: 0, LastStep: 0},
		{Index: 1, UserInput: "Fix the failing TestInvoiceTotals in internal/billing and keep the rounding rules unchanged.",
			StartedAt: sec(2), EndedAt: sec(25), InputTokens: 6700, CacheReadTokens: 19670, OutputTokens: 1165,
			Steps: 11, ToolCalls: 6, ModelLatency: 16 * time.Second, ToolLatency: 7 * time.Second,
			FirstStep: 1, LastStep: 11, ToolErrors: 1},
		{Index: 2, UserInput: "Also run the full test suite and fix anything in internal/api.",
			StartedAt: sec(440), EndedAt: sec(524), InputTokens: 20310, CacheReadTokens: 40600, OutputTokens: 3800,
			Steps: 15, ToolCalls: 6, ModelLatency: 18 * time.Second, ToolLatency: 49 * time.Second,
			FirstStep: 12, LastStep: 26, ToolErrors: 1, Compactions: 1},
	}
	for i := range want {
		if !reflect.DeepEqual(turns[i], want[i]) {
			t.Errorf("turn %d:\n got %+v\nwant %+v", i, turns[i], want[i])
		}
	}
	for idx, turn := range map[int]int{0: 0, 1: 1, 11: 1, 12: 2, 26: 2, 99: 2, -3: 0} {
		if got := l.TurnOf(idx); got != turn {
			t.Errorf("TurnOf(%d) = %d, want %d", idx, got, turn)
		}
	}
	if l.Len() != 27 || l.LastStep() != 26 || l.ConversationID() != "conv-fixture" {
		t.Fatalf("len %d last %d", l.Len(), l.LastStep())
	}
}

func TestLedgerPairsOutputsWithCalls(t *testing.T) {
	l := fixtureLedger(t)
	want := map[int][2]string{
		3: {"update_focus", ""}, 4: {"read_file", native("/work/shop/internal/billing/invoice.go")},
		5: {"run_command", "go test ./internal/billing/..."}, 7: {"edit_file", native("/work/shop/internal/billing/invoice.go")},
		10: {"run_command", "go test ./internal/billing/..."}, 14: {"update_steps", ""}, 15: {"run_command", "go test ./..."},
		20: {"read_file", native("/work/shop/internal/api/handler.go")}, 21: {"write_file", native("/work/shop/internal/api/memstore.go")},
		23: {"run_command", "go test ./internal/api/... -run TestCreateOrder -count=50"}, 25: {"read_file", native("/work/shop/internal/api/handler.go")},
	}
	for idx, w := range want {
		r, ok := l.ToolAt(idx)
		if !ok || r.Name != w[0] || r.Target != w[1] {
			t.Errorf("ToolAt(%d) = %+v, want %v", idx, r, w)
		}
	}
	r, _ := l.ToolAt(5)
	if !r.Failed || r.ExitCode == nil || *r.ExitCode != 1 || r.CallStep != 2 || r.Ordinal != 2 || r.Turn != 1 ||
		!r.StartedAt.Equal(fixtureT0.Add(7*time.Second)) || !r.CompletedAt.Equal(fixtureT0.Add(11*time.Second)) || !r.Retained {
		t.Fatalf("record 5: %+v", r)
	}
	r, _ = l.ToolAt(23)
	if r.Status != StatusRunning || r.Failed || !r.CompletedAt.IsZero() {
		t.Fatalf("running record: %+v", r)
	}
	if _, ok := l.ToolAt(2); ok {
		t.Fatal("ToolAt on a response step")
	}
}

func TestToolOutputForMatching(t *testing.T) {
	l := fixtureLedger(t)
	out, ok := l.ToolOutputFor("run_command", map[string]any{"CommandLine": "go test ./internal/billing/...", "Cwd": "/work/shop"})
	if !ok || !strings.Contains(out, "ok  \texample.com/shop/internal/billing") || strings.HasPrefix(out, "Created At") {
		t.Fatalf("latest billing run: %q %v", out, ok)
	}
	// minStep pins an earlier run.
	if r, ok := l.FindTool("run_command", map[string]any{"CommandLine": "go test ./internal/billing/..."}, 5); !ok || r.Step != 10 {
		t.Fatalf("FindTool minStep 5: %+v", r)
	}
	if _, ok := l.FindTool("run_command", map[string]any{"CommandLine": "go test ./internal/billing/..."}, 11); ok {
		t.Fatal("minStep beyond the last run must not match")
	}
	cases := []struct {
		name string
		tool string
		args map[string]any
		step int // -1 = no match
	}{
		{"numbers vs numeric strings", "read_file", map[string]any{"Path": "/work/shop/internal/billing/invoice.go", "StartLine": "1", "EndLine": 120.0}, 4},
		{"case-insensitive keys and name", "RUN_COMMAND", map[string]any{"commandline": "go test ./...", "wait_ms_before_async": 10000}, 15},
		{"extra hook-only keys ignored", "run_command", map[string]any{"CommandLine": "go test ./...", "BypassSandbox": false}, 15},
		{"structured arg vs encoded", "update_steps", map[string]any{"steps": []any{
			map[string]any{"title": "Run the full test suite", "status": "in_progress"},
			map[string]any{"title": "Fix failures in internal/api", "status": "pending"},
			map[string]any{"title": "Fix invoice rounding", "status": "done"}}}, 14},
		{"structured arg as JSON text", "update_steps", map[string]any{"steps": `[{"status":"in_progress","title":"Run the full test suite"},{"title":"Fix failures in internal/api","status":"pending"},{"title":"Fix invoice rounding","status":"done"}]`}, 14},
		{"truncated value matches by prefix", "write_file", map[string]any{"Path": "/work/shop/internal/api/memstore.go",
			"Content": "package api\n\n// generated fixture\n" + strings.Repeat("x", 2010) + strings.Repeat("y", 30000), "Overwrite": true}, 21},
		{"truncated value mismatch", "write_file", map[string]any{"Path": "/work/shop/internal/api/memstore.go", "Content": "package other"}, -1},
		{"latest of two identical reads", "read_file", map[string]any{"Path": "/work/shop/internal/api/handler.go"}, 25},
		{"value mismatch", "run_command", map[string]any{"CommandLine": "go test ./cmd/..."}, -1},
		{"name mismatch", "view_file", map[string]any{"Path": "/work/shop/internal/api/handler.go"}, -1},
		{"no common keys", "run_command", map[string]any{"Something": "else"}, -1},
		{"empty query vs args", "run_command", nil, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, ok := l.FindTool(c.tool, c.args, -1)
			if c.step < 0 {
				if ok {
					t.Fatalf("unexpected match %+v", r)
				}
				return
			}
			if !ok || r.Step != c.step {
				t.Fatalf("got %+v %v, want step %d", r, ok, c.step)
			}
			if out, ok := l.ToolOutputFor(c.tool, c.args); !ok || out != r.Output {
				t.Fatalf("ToolOutputFor disagrees with FindTool")
			}
		})
	}

	// Calls without arguments match an empty query.
	b := newBuilder()
	b.planner("m", 1, 0, 1, "", tcall{name: "list_tasks"})
	b.output(time.Second, "no tasks")
	l2 := NewLedger("c", config.TranscriptConfig{})
	l2.Add(b.steps(t)...)
	if out, ok := l2.ToolOutputFor("list_tasks", nil); !ok || out != "no tasks" {
		t.Fatalf("no-arg call: %q %v", out, ok)
	}
}

func TestRecentErrors(t *testing.T) {
	l := fixtureLedger(t)
	errs := l.RecentErrors(10)
	if len(errs) != 3 || errs[0].Step != 17 || errs[1].Step != 15 || errs[2].Step != 5 {
		t.Fatalf("errors: %+v", errs)
	}
	if errs[0].Tool != "" || !strings.Contains(strings.Join(errs[0].Lines, "\n"), "RESOURCE_EXHAUSTED") || errs[0].Turn != 2 {
		t.Fatalf("host error: %+v", errs[0])
	}
	e := errs[1]
	if e.Tool != "run_command" || e.Target != "go test ./..." || e.ExitCode == nil || *e.ExitCode != 1 ||
		!strings.Contains(strings.Join(e.Lines, "\n"), "handler_test.go:88: status = 500, want 201") ||
		!e.At.Equal(fixtureT0.Add(445*time.Second)) {
		t.Fatalf("suite failure: %+v", e)
	}
	if !strings.Contains(strings.Join(errs[2].Lines, "\n"), "invoice_test.go:42") {
		t.Fatalf("billing failure: %+v", errs[2])
	}
	if got := l.RecentErrors(1); len(got) != 1 || got[0].Step != 17 {
		t.Fatalf("RecentErrors(1): %+v", got)
	}
	if got := l.RecentErrors(0); len(got) != 3 {
		t.Fatalf("RecentErrors(0): %d", len(got))
	}
}

func ledgerState(l *Ledger) (any, any, any, any) {
	return l.Turns(), l.XRay(XRayOptions{ContextWindow: 100_000}), l.CompactBrief("api"), l.RecentErrors(0)
}

func TestLedgerIncrementalEqualsBatchAndOrderIndependent(t *testing.T) {
	steps := fixtureSteps(t)
	batch := fixtureLedger(t)
	bt, bx, bb, be := ledgerState(batch)

	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 20; trial++ {
		l := NewLedger("conv-fixture", config.TranscriptConfig{})
		for i := 0; i < len(steps); {
			n := 1 + rng.Intn(5)
			l.Add(steps[i:min(i+n, len(steps))]...)
			i += n
		}
		lt, lx, lb, le := ledgerState(l)
		if !reflect.DeepEqual(bt, lt) || !reflect.DeepEqual(bx, lx) || bb != lb || !reflect.DeepEqual(be, le) {
			t.Fatalf("trial %d: chunked ingestion differs from batch", trial)
		}
	}

	// Reverse and shuffled arrival must converge to the same state.
	for _, order := range [][]Step{reversed(steps), shuffled(steps, rng), shuffled(steps, rng)} {
		l := NewLedger("conv-fixture", config.TranscriptConfig{})
		for _, s := range order {
			l.Add(s)
		}
		lt, lx, lb, le := ledgerState(l)
		if !reflect.DeepEqual(bt, lt) || !reflect.DeepEqual(bx, lx) || bb != lb || !reflect.DeepEqual(be, le) {
			t.Fatalf("out-of-order ingestion differs:\n%+v\n%+v", bt, lt)
		}
	}
}

func reversed(s []Step) []Step {
	out := make([]Step, len(s))
	for i := range s {
		out[len(s)-1-i] = s[i]
	}
	return out
}

func shuffled(s []Step, rng *rand.Rand) []Step {
	out := append([]Step(nil), s...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func TestLedgerReplacesReemittedStep(t *testing.T) {
	steps := fixtureSteps(t)
	l := fixtureLedger(t)
	edited := stepByIndex(t, steps, 12)
	edited.Content = "<USER_REQUEST>\nRun only the api tests.\n</USER_REQUEST>"
	edited.CreatedAt = edited.CreatedAt.Add(30 * time.Second)
	l.Add(edited)
	if l.Len() != 27 {
		t.Fatalf("replacement changed the step count: %d", l.Len())
	}
	turns := l.Turns()
	if turns[2].UserInput != "Run only the api tests." || !turns[2].StartedAt.Equal(fixtureT0.Add(441*time.Second)) || turns[2].Steps != 15 {
		t.Fatalf("turn after replacement: %+v", turns[2])
	}
	// A replaced tool output drops its old retained text.
	out := stepByIndex(t, steps, 10)
	out.Content = "Created At: 2026-11-03T09:15:22Z\nCompleted At: 2026-11-03T09:15:23Z\nCommand exited with code 0.\n\nCommand output: \nre-emitted\n"
	l.Add(out)
	if r, ok := l.ToolAt(10); !ok || !strings.Contains(r.Output, "re-emitted") || r.Name != "run_command" {
		t.Fatalf("replaced output: %+v", r)
	}
	if got := l.Turns()[1].ToolLatency; got != 5*time.Second {
		t.Fatalf("tool latency after replacement = %v, want 5s", got)
	}

	l.Reset()
	if l.Len() != 0 || len(l.Turns()) != 0 || l.LastStep() != -1 {
		t.Fatal("reset left state behind")
	}
	if _, ok := l.ToolOutputFor("run_command", map[string]any{"CommandLine": "go test ./..."}); ok {
		t.Fatal("reset left outputs behind")
	}
}

func TestLedgerRetentionBounded(t *testing.T) {
	b := newBuilder()
	body := strings.Repeat("output line with some realistic width to fill the buffer\n", 150) // ~8.5 KiB
	const n = 3000
	for i := 0; i < n; i++ {
		b.tick(time.Second)
		content := ""
		if i%3 == 0 {
			content = "I will use the cached client because the API rate limits us."
		}
		b.planner("m", 100, 1000, 10, content, call("run_command", "CommandLine", "task "+strings.Repeat("x", i%7)+string(rune('a'+i%26)), "Seq", i))
		if i%10 == 0 {
			b.commandOutput(time.Second, 2, "boom.go:1: error "+strings.Repeat("e", i%5))
		} else {
			b.commandOutput(time.Second, 0, body)
		}
	}
	l := NewLedger("big", config.TranscriptConfig{})
	l.Add(b.steps(t)...)

	l.mu.RLock()
	outputs, outBytes, errs, notes, texts := len(l.outputs), l.outBytes, len(l.errs), len(l.notes), len(l.texts)
	argsKept := 0
	for i := range l.metas {
		if m := &l.metas[i]; m.ext != nil {
			for _, c := range m.ext.calls {
				if c.args != nil {
					argsKept++
				}
			}
		}
	}
	l.mu.RUnlock()
	if outputs > keepOutputs || outBytes > keepOutputBytes || argsKept > keepArgs || errs > keepErrors || notes > keepNotes || texts > keepTexts {
		t.Fatalf("retention exceeded: outputs %d bytes %d args %d errs %d notes %d texts %d", outputs, outBytes, argsKept, errs, notes, texts)
	}
	if outputs == 0 || argsKept == 0 || errs != keepErrors {
		t.Fatalf("nothing retained: outputs %d args %d errs %d", outputs, argsKept, errs)
	}
	first, ok := l.ToolAt(1)
	if !ok || first.Retained || first.Output != "" || first.Name != "run_command" || first.Bytes == 0 {
		t.Fatalf("old record: %+v", first)
	}
	if _, ok := l.FindTool("run_command", map[string]any{"Seq": 0}, -1); ok {
		t.Fatal("evicted output must not be found")
	}
	if r, ok := l.FindTool("run_command", map[string]any{"Seq": n - 1}, -1); !ok || r.Step != 2*n-1 {
		t.Fatalf("latest output not found: %+v", r)
	}
	// Totals still cover every step.
	if x := l.XRay(XRayOptions{}); x.Totals.ToolOutputs != n || x.Totals.ToolErrors != n/10 {
		t.Fatalf("totals: %+v", x.Totals)
	}
}

func TestLedgerUnpairedAndUnknownSteps(t *testing.T) {
	b := newBuilder()
	b.emit(map[string]any{"source": SourceSystem, "type": "BROWSER_SNAPSHOT", "status": "WEIRD", "content": "snapshot"})
	b.output(time.Second, "orphan output without a response")
	b.user("go")
	b.planner("m", 10, 0, 1, "", call("read_file", "Path", "/a.go"), call("read_file", "Path", "/b.go"))
	b.output(time.Second, "a")
	b.user("interrupt before the second output")
	b.output(time.Second, "late output")
	l := NewLedger("c", config.TranscriptConfig{})
	l.Add(b.steps(t)...)
	if r, ok := l.ToolAt(1); !ok || r.Name != "" || r.CallStep != -1 {
		t.Fatalf("orphan: %+v", r)
	}
	if r, ok := l.ToolAt(4); !ok || r.Name != "read_file" || r.Target != native("/a.go") {
		t.Fatalf("paired: %+v", r)
	}
	if r, ok := l.ToolAt(6); !ok || r.Name != "" {
		t.Fatalf("a new user turn must cancel pending calls: %+v", r)
	}
	x := l.XRay(XRayOptions{})
	if x.Waterfall[0].Kind != "other" || x.Waterfall[0].Status != "WEIRD" {
		t.Fatalf("unknown step: %+v", x.Waterfall[0])
	}
}
