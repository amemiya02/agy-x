package transcript

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/config"
)

// section returns the body of a "## title" section of a brief ("" if absent).
func section(brief, title string) string {
	_, rest, ok := strings.Cut(brief, "\n## "+title+"\n")
	if !ok {
		return ""
	}
	body, _, _ := strings.Cut(rest, "\n## ")
	return body
}

func TestCompactBriefFixture(t *testing.T) {
	l := fixtureLedger(t)
	b := l.CompactBrief("")
	if len(b) > BriefCap || !utf8.ValidString(b) {
		t.Fatalf("brief is %d bytes (valid UTF-8 %v)", len(b), utf8.ValidString(b))
	}
	if !strings.HasPrefix(b, "# Handoff brief\nConversation conv-fixture · 27 steps · 2 turns") {
		t.Fatalf("header:\n%s", b)
	}
	if strings.Contains(b, "Focus:") {
		t.Fatal("no intent, no focus line")
	}
	// Sections appear in a fixed order.
	last := -1
	for _, title := range []string{"Goal", "Recent requests", "Decisions & findings", "Files", "Open errors", "Next steps"} {
		i := strings.Index(b, "\n## "+title+"\n")
		if i < 0 || i < last {
			t.Fatalf("section %q missing or out of order:\n%s", title, b)
		}
		last = i
	}

	goal := section(b, "Goal")
	for _, want := range []string{
		"First request (turn 1): Fix the failing TestInvoiceTotals in internal/billing and keep the rounding rules unchanged.",
		"Agent focus (step 2): Fix TestInvoiceTotals rounding in internal/billing",
		"Host compaction summary (step 18): The user asked to fix TestInvoiceTotals;",
	} {
		if !strings.Contains(goal, want) {
			t.Errorf("goal lacks %q:\n%s", want, goal)
		}
	}
	if strings.Contains(b, "<truncated") || strings.Contains(b, "<summary>") || strings.Contains(b, "<USER_REQUEST>") {
		t.Errorf("host markup leaked into the brief:\n%s", b)
	}

	if req := section(b, "Recent requests"); strings.TrimSpace(req) != "- (turn 2) Also run the full test suite and fix anything in internal/api." {
		t.Errorf("recent requests:\n%s", req)
	}

	dec := section(b, "Decisions & findings")
	for _, want := range []string{
		"The root cause is that Total rounds each line item instead of the final sum. (step 6)",
		"switch to the in-memory store for the handler tests. (step 19)",
	} {
		if !strings.Contains(dec, want) {
			t.Errorf("decisions lack %q:\n%s", want, dec)
		}
	}
	// Newest first without an intent.
	if strings.Index(dec, "(step 19)") > strings.Index(dec, "(step 6)") {
		t.Errorf("decisions not newest first:\n%s", dec)
	}

	files := section(b, "Files")
	if !strings.Contains(files, "- Modified (2): "+native("/work/shop/internal/api/memstore.go")+", "+native("/work/shop/internal/billing/invoice.go")) ||
		!strings.Contains(files, "- Read (1): "+native("/work/shop/internal/api/handler.go")) {
		t.Errorf("files:\n%s", files)
	}

	errs := section(b, "Open errors")
	if !strings.Contains(errs, "- `go test ./...` (run_command, exit 1, step 15)") ||
		!strings.Contains(errs, "handler_test.go:88: status = 500, want 201") {
		t.Errorf("open errors lack the failing suite run:\n%s", errs)
	}
	if !strings.Contains(errs, "- host error (step 17)\n    model request failed: RESOURCE_EXHAUSTED") {
		t.Errorf("open errors lack the host error:\n%s", errs)
	}
	// The billing test failed at step 5 and passed again at step 10.
	if strings.Contains(errs, "step 5)") || strings.Contains(errs, "internal/billing") {
		t.Errorf("resolved failure reported as open:\n%s", errs)
	}

	next := section(b, "Next steps")
	want := "- [in_progress] Run the full test suite\n- [pending] Fix failures in internal/api\n- Resolve the failing `go test ./...` (step 15).\n"
	if next != want {
		t.Errorf("next steps:\n%s\nwant:\n%s", next, want)
	}
	if strings.Contains(b, "Fix invoice rounding") {
		t.Error("done plan item listed as a next step")
	}
}

func TestCompactBriefIntentFocus(t *testing.T) {
	l := fixtureLedger(t)
	b := l.CompactBrief("  order handler,\n api store  ")
	if !strings.Contains(b, "\nFocus: order handler, api store\n") {
		t.Fatalf("focus line:\n%s", b)
	}
	errs := section(b, "Open errors")
	if !strings.HasPrefix(errs, "- `go test ./...`") {
		t.Fatalf("intent should rank the api failure first:\n%s", errs)
	}

	// Older items that match the intent survive the per-section limits.
	bld := newBuilder()
	bld.user("Modernise the service layer.")
	for i := 0; i < 30; i++ {
		topic := fmt.Sprintf("module%02d", i)
		if i == 2 {
			topic = "ratelimiter"
		}
		bld.tick(time.Minute).planner("m", 100, 1000, 50,
			fmt.Sprintf("We will use the %s adapter because the old one leaks connections.", topic),
			call("edit_file", "Path", fmt.Sprintf("/srv/app/internal/%s/adapter.go", topic), "Target", "a", "Replacement", "b"))
		bld.output(time.Second, "Applied 1 edit.")
	}
	for i := 0; i < 8; i++ {
		bld.tick(time.Minute).user(fmt.Sprintf("Request %d: tidy the %s package.", i, map[bool]string{true: "ratelimiter", false: "logging"}[i == 1]))
	}
	l = NewLedger("conv-intent", config.TranscriptConfig{})
	l.Add(bld.steps(t)...)

	plain := l.CompactBrief("")
	if strings.Contains(section(plain, "Decisions & findings"), "ratelimiter") {
		t.Fatalf("old note should fall outside the 12 newest without an intent:\n%s", plain)
	}
	if strings.Contains(section(plain, "Recent requests"), "Request 1:") {
		t.Fatalf("old request should fall outside the latest three without an intent:\n%s", plain)
	}

	focused := l.CompactBrief("ratelimiter")
	dec := section(focused, "Decisions & findings")
	if !strings.HasPrefix(dec, "- We will use the ratelimiter adapter") {
		t.Fatalf("intent match should rank first:\n%s", dec)
	}
	if n := strings.Count(dec, "\n- "); n != 11 {
		t.Fatalf("decisions capped at 12, got %d:\n%s", n+1, dec)
	}
	if !strings.Contains(section(focused, "Recent requests"), "- (turn 3) Request 1: tidy the ratelimiter package.") {
		t.Fatalf("older matching request missing:\n%s", section(focused, "Recent requests"))
	}
	if !strings.Contains(section(focused, "Files"), "- Modified (30): "+native("/srv/app/internal/ratelimiter/adapter.go")+", ") {
		t.Fatalf("matching file should rank first:\n%s", section(focused, "Files"))
	}
	if !strings.Contains(section(focused, "Files"), ", +15 more") {
		t.Fatalf("modified list capped at 15:\n%s", section(focused, "Files"))
	}
}

func TestCompactBriefSizeCap(t *testing.T) {
	cjk := strings.Repeat("修复订单处理器中的并发问题并保持接口稳定。", 40) // 3-byte runes
	emoji := strings.Repeat("🚀 deploy ", 30)
	bld := newBuilder()
	for turn := 0; turn < 25; turn++ {
		bld.tick(time.Minute).user(fmt.Sprintf("第%d轮：%s %s", turn, cjk, emoji))
		var plan []map[string]any
		for i := 0; i < 24; i++ {
			plan = append(plan, map[string]any{"title": fmt.Sprintf("步骤 %d %s", i, cjk[:600]), "status": "pending"})
		}
		bld.planner("m", 1000, 50000, 400,
			"The root cause is that "+cjk+". We will use 分段锁 instead of a global mutex because "+emoji+".",
			call("update_steps", "steps", plan))
		bld.output(time.Second, "ok")
		for f := 0; f < 6; f++ {
			path := fmt.Sprintf("/工作区/服务/内部/模块%02d/处理器_%02d_%s.go", turn, f, strings.Repeat("长", 40))
			cmd := fmt.Sprintf("go test ./模块%02d/%d/... -run '%s'", turn, f, strings.Repeat("测试", 60))
			bld.tick(time.Second).planner("m", 1000, 50000, 200, "", call("edit_file", "Path", path, "Target", "x", "Replacement", "y"),
				call("run_command", "CommandLine", cmd, "Cwd", "/工作区"))
			bld.output(time.Second, "Applied 1 edit.")
			bld.commandOutput(time.Second, 2, strings.Repeat("--- FAIL: Test并发 "+cjk[:300]+"\nerror: "+cjk[:500]+"\n", 6))
		}
		bld.emit(map[string]any{"source": SourceSystem, "type": TypeCheckpoint, "content": "<summary>\n" + cjk + cjk + "\n</summary>"})
	}
	l := NewLedger("conv-big", config.TranscriptConfig{})
	l.Add(bld.steps(t)...)

	for _, intent := range []string{"", "并发 处理器", strings.Repeat("意图", 400)} {
		b := l.CompactBrief(intent)
		if len(b) > BriefCap {
			t.Fatalf("intent %q: brief is %d bytes > %d", clip(intent, 20), len(b), BriefCap)
		}
		if !utf8.ValidString(b) {
			t.Fatalf("intent %q: invalid UTF-8", clip(intent, 20))
		}
		if !strings.HasPrefix(b, "# Handoff brief\n") || !strings.Contains(b, "\n## Goal\nFirst request (turn 1): 第0轮：") {
			t.Fatalf("intent %q: header or goal dropped:\n%s", clip(intent, 20), clip(b, 2000))
		}
		// Trimming drops whole lines, so the hard-cut marker never shows.
		if strings.Contains(b, "more bytes]") || !strings.HasSuffix(b, "\n") {
			t.Fatalf("intent %q: brief was hard-cut instead of trimmed", clip(intent, 20))
		}
		if len(b) < BriefCap-1024 {
			t.Fatalf("intent %q: brief is only %d bytes; the fixture should overflow the cap", clip(intent, 20), len(b))
		}
		if !strings.Contains(b, "## Open errors\n- `go test ./模块24/") {
			t.Fatalf("intent %q: newest open error dropped:\n%s", clip(intent, 20), clip(b, 6000))
		}
	}
}

func TestCompactBriefSparseLedgers(t *testing.T) {
	empty := NewLedger("conv-empty", config.TranscriptConfig{})
	b := empty.CompactBrief("anything")
	if b != "# Handoff brief\nConversation conv-empty · 0 steps · 0 turns\nFocus: anything\n" {
		t.Fatalf("empty brief:\n%q", b)
	}

	bld := newBuilder()
	bld.user("Rename the Widget type to Gadget across the repo.")
	bld.tick(time.Second).planner("m", 500, 0, 40, "Looking at the code base.")
	l := NewLedger("conv-sparse", config.TranscriptConfig{ContextWindow: 1000})
	l.Add(bld.steps(t)...)
	b = l.CompactBrief("")
	if !strings.Contains(b, "context 500 tokens (50% of 1.0k)") {
		t.Errorf("context stats:\n%s", b)
	}
	if section(b, "Next steps") != "- Continue the latest request: Rename the Widget type to Gadget across the repo.\n" {
		t.Errorf("fallback next step:\n%s", b)
	}
	for _, absent := range []string{"Recent requests", "Decisions & findings", "Files", "Open errors"} {
		if strings.Contains(b, "## "+absent) {
			t.Errorf("empty section %q rendered:\n%s", absent, b)
		}
	}

	// Without a plan, next steps come from the latest model prose.
	bld.tick(time.Second).planner("m", 600, 0, 40, "Renamed the type in 14 files. Next, I will update the docs and the changelog.")
	l.Add(bld.steps(t)...)
	if got := section(l.CompactBrief(""), "Next steps"); got != "- Next, I will update the docs and the changelog.\n" {
		t.Errorf("prose next steps:\n%s", got)
	}
}

func TestUnwrapAndElide(t *testing.T) {
	for in, want := range map[string]string{
		"<summary>\nbody\n</summary>": "body",
		"  <summary>body</summary>  ": "body",
		"<summary>body</other>":       "<summary>body</other>",
		"<a b>x</a b>":                "<a b>x</a b>",
		"<>x</>":                      "<>x</>",
		"plain":                       "plain",
		"<summary></summary>":         "",
		"<x>":                         "<x>",
		"<checkpoint_summary>s</checkpoint_summary>": "s",
	} {
		if got := unwrapTag(in); got != want {
			t.Errorf("unwrapTag(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"head\n<truncated 120 bytes>\ntail":             "head\n…\ntail",
		"a <truncated 5 bytes> b <truncated 7 bytes> c": "a … b … c",
		"<truncated x bytes>":                           "<truncated x bytes>",
		"no markers":                                    "no markers",
	} {
		if got := elideMarkers(in); got != want {
			t.Errorf("elideMarkers(%q) = %q, want %q", in, got, want)
		}
	}
}
