package daemon

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
)

// envFakeMCP turns the test binary into a minimal stdio MCP server.
const envFakeMCP = "AGYX_TEST_FAKE_MCP"

func TestMain(m *testing.M) {
	if os.Getenv(envFakeMCP) == "1" {
		fakeMCPServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeMCPServer answers initialize and a two-page tools/list.
func fakeMCPServer() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	out := json.NewEncoder(os.Stdout)
	tool := func(name string) map[string]any {
		return map[string]any{"name": name, "description": strings.Repeat("d", 100), "inputSchema": map[string]any{"type": "object"}}
	}
	for in.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		var res any
		switch req.Method {
		case "initialize":
			// Exercise the server→client request path before answering.
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "roots/list"})
			res = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		case "tools/list":
			if req.Params.Cursor == "" {
				res = map[string]any{"tools": []any{tool("a"), tool("b")}, "nextCursor": "p2"}
			} else {
				res = map[string]any{"tools": []any{tool("c")}}
			}
		default:
			if strings.HasPrefix(string(req.ID), `"srv`) {
				continue
			}
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "nope"}})
			continue
		}
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}
}

// --- synthetic transcripts ---------------------------------------------------

type tx struct {
	t    *testing.T
	path string
	n    int
	at   time.Time
}

func newTranscript(t *testing.T) *tx {
	dir := filepath.Join(t.TempDir(), "brain", "conv", ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &tx{t: t, path: filepath.Join(dir, "transcript.jsonl"), at: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
}

func (x *tx) add(fields map[string]any) int {
	x.t.Helper()
	x.at = x.at.Add(1500 * time.Millisecond)
	line := map[string]any{"step_index": x.n, "status": "DONE", "created_at": x.at.Format(time.RFC3339Nano)}
	for k, v := range fields {
		line[k] = v
	}
	b, _ := json.Marshal(line)
	f, err := os.OpenFile(x.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		x.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		x.t.Fatal(err)
	}
	x.n++
	return x.n - 1
}

func (x *tx) user(text string) int {
	return x.add(map[string]any{"source": "USER_EXPLICIT", "type": "USER_INPUT", "content": text})
}

func (x *tx) plan(in, cached, out int, content string, calls ...map[string]any) int {
	f := map[string]any{"source": "MODEL", "type": "PLANNER_RESPONSE", "content": content, "model": "test-model-pro",
		"input_tokens": in, "cache_read_tokens": cached, "output_tokens": out}
	if len(calls) > 0 {
		f["tool_calls"] = calls
	}
	return x.add(f)
}

func (x *tx) output(content string) int {
	return x.add(map[string]any{"source": "SYSTEM", "type": "GENERIC", "content": content})
}

func call(name string, args map[string]any) map[string]any {
	return map[string]any{"name": name, "args": args}
}

// writeFailFixTurn appends a realistic turn: a failing test, a read, an
// edit and a passing re-run.
func writeFailFixTurn(x *tx, ws string) {
	x.user("The calc tests fail. Fix them. From now on, always run go vet before committing.")
	x.plan(12000, 0, 300, "Running the tests first.", call("run_command", map[string]any{"CommandLine": "go test ./...", "Cwd": ws}))
	x.output("--- FAIL: TestAdd (0.00s)\n    calc_test.go:9: Add(1, 2) = 4, want 3\nFAIL\nFAIL\texample.com/m\t0.002s\nExit code: 1")
	x.plan(14000, 11500, 200, "Reading the implementation.", call("view_file", map[string]any{"AbsolutePath": filepath.Join(ws, "calc.go")}))
	x.output("package calc\n\nfunc Add(a, b int) int { return a + b + 1 }\n")
	x.plan(15000, 13500, 250, "Fixing the off-by-one.", call("edit_file", map[string]any{"Path": filepath.Join(ws, "calc.go"), "Target": "a + b + 1", "Replacement": "a + b"}))
	x.output("Edited calc.go")
	x.plan(15500, 14500, 150, "Re-running the tests.", call("run_command", map[string]any{"CommandLine": "go test ./...", "Cwd": ws}))
	x.output("ok  \texample.com/m\t0.003s\nExit code: 0")
	x.plan(16000, 15000, 120, "The off-by-one in Add is fixed and the tests pass.")
}

func waitUntil(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func resultText(r protocol.ToolCallResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func structured(t *testing.T, r protocol.ToolCallResult) map[string]any {
	t.Helper()
	b, _ := json.Marshal(r.StructuredContent)
	var env struct {
		Data  map[string]any `json:"data"`
		Error string         `json:"error"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	return env.Data
}

func injectSteps(t *testing.T, raw json.RawMessage) []protocol.InjectStep {
	t.Helper()
	var out protocol.InjectOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.InjectSteps
}

func stepTexts(steps []protocol.InjectStep) []string {
	var out []string
	for _, s := range steps {
		switch {
		case s.SystemMessage != nil:
			md, _ := s.SystemMessage.Metadata["user_markdown"].(string)
			out = append(out, s.SystemMessage.SystemMessage+"\n"+md)
		case s.UserMessage != nil:
			out = append(out, *s.UserMessage)
		}
	}
	return out
}

func anyContains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func session(conv, ws, transcript string) protocol.HookInput {
	return protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws, TranscriptPath: transcript}
}

// --- tests ---------------------------------------------------------------------------

func TestPhase2TranscriptXRayPagesAndAnalytics(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	x := newTranscript(t)
	writeFailFixTurn(x, ws)
	in := session("conv-x", ws, x.path)
	h.hook(protocol.EventSessionStart, in)
	in.ToolCall = &protocol.ToolCall{ID: "t1", Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "Cwd": ws}}
	h.hook(protocol.EventPostToolUse, in)

	res := h.tool("x_context_xray", map[string]any{"workspace": ws})
	if res.IsError {
		t.Fatalf("xray: %s", resultText(res))
	}
	text := resultText(res)
	if len(text) == 0 || len(text) > 32<<10 {
		t.Fatalf("xray text size %d", len(text))
	}
	rep := structured(t, res)
	if steps, _ := rep["Steps"].(float64); int(steps) != x.n {
		if steps2, _ := rep["steps"].(float64); int(steps2) != x.n {
			t.Fatalf("xray steps: %v (want %d)", rep, x.n)
		}
	}
	// agy-x's own tool-schema cost is always reported.
	if !strings.Contains(text, "agy-x") {
		t.Fatalf("xray text lacks agy-x schema cost:\n%s", text)
	}

	var page map[string]any
	waitUntil(t, 5*time.Second, "persisted transcript steps", func() bool {
		r := h.tool("app_transcript_page", map[string]any{"workspace": ws, "limit": 5})
		page = structured(t, r)
		total, _ := page["total"].(float64)
		return int(total) == x.n
	})
	if steps, _ := page["steps"].([]any); len(steps) != 5 || page["nextCursor"] == "" {
		t.Fatalf("page: %v", page)
	}
	r2 := h.tool("app_transcript_page", map[string]any{"workspace": ws, "limit": 500, "cursor": page["nextCursor"]})
	if steps, _ := structured(t, r2)["steps"].([]any); len(steps) != x.n-5 {
		t.Fatalf("second page has %d steps, want %d", len(steps), x.n-5)
	}

	waitUntil(t, 5*time.Second, "analytics totals", func() bool {
		an := structured(t, h.tool("app_analytics", map[string]any{"workspace": ws, "days": 3650}))
		tot, _ := an["totals"].(map[string]any)
		in, _ := tot["inputTokens"].(float64)
		return in > 0
	})
}

func TestPhase2CompactionBriefRestoredOnce(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	x := newTranscript(t)
	writeFailFixTurn(x, ws)
	in := session("conv-c", ws, x.path)
	h.hook(protocol.EventSessionStart, in)

	res := h.tool("x_context_compact", map[string]any{"workspace": ws, "intent": "finish the calc package"})
	if res.IsError {
		t.Fatalf("compact: %s", resultText(res))
	}
	brief, _ := structured(t, res)["brief"].(string)
	if brief == "" || len(brief) > 6<<10 || !strings.Contains(resultText(res), "re-injects") {
		t.Fatalf("brief (%d bytes): %q", len(brief), resultText(res))
	}

	// The host compacts the conversation, then a new turn starts.
	x.add(map[string]any{"source": "SYSTEM", "type": "CHECKPOINT", "content": "Conversation summary: calc fixed."})
	x.user("Now add a Sub function.")
	turn := in
	n := x.n
	turn.InitialNumSteps = &n
	turn.LastUserInput = "Now add a Sub function."
	steps := stepTexts(injectSteps(t, h.hook(protocol.EventPreInvocation, turn)))
	if !anyContains(steps, "Working brief restored") || !anyContains(steps, brief[:min(len(brief), 60)]) {
		t.Fatalf("brief not restored after compaction: %q", steps)
	}
	// Later invocations of the same turn do not repeat it.
	one := 1
	again := in
	again.InvocationNum = &one
	if steps := stepTexts(injectSteps(t, h.hook(protocol.EventPreInvocation, again))); anyContains(steps, "Working brief restored") {
		t.Fatalf("brief restored twice: %q", steps)
	}
}

func TestPhase2BridgeAndUntrustedNotice(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	if err := os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("# Team rules\nUse tabs in Makefiles.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("Native instructions the host loads itself.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "agy-x.toml"), []byte("version = 1\n[memory]\nenabled = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	x := newTranscript(t)
	x.user("hello")
	in := session("conv-b", ws, x.path)
	raw := h.hook(protocol.EventSessionStart, in)
	steps := stepTexts(injectSteps(t, raw))
	if !anyContains(steps, "Use tabs in Makefiles.") {
		t.Fatalf("CLAUDE.md not bridged: %q", steps)
	}
	if anyContains(steps, "Native instructions the host loads itself.") {
		t.Fatalf("AGENTS.md is native and must not be injected: %q", steps)
	}
	if !anyContains(steps, "agy-x ignored") {
		t.Fatalf("no untrusted-config notice: %q", steps)
	}
	// Same conversation again: nothing repeated.
	if steps := stepTexts(injectSteps(t, h.hook(protocol.EventSessionStart, in))); anyContains(steps, "Use tabs") || anyContains(steps, "agy-x ignored") {
		t.Fatalf("injections repeated: %q", steps)
	}
	// Trusting the file removes the notice for new conversations.
	if _, err := config.TrustFile(filepath.Join(ws, "agy-x.toml")); err != nil {
		t.Fatal(err)
	}
	if steps := stepTexts(injectSteps(t, h.hook(protocol.EventSessionStart, session("conv-b2", ws, x.path)))); anyContains(steps, "agy-x ignored") {
		t.Fatalf("notice after trust: %q", steps)
	}
}

func TestPhase2MemoryLifecycle(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	res := h.tool("x_memory_remember", map[string]any{"workspace": ws, "content": "Always run go vet ./... before committing in this repository.", "kind": "convention"})
	if res.IsError {
		t.Fatalf("remember: %s", resultText(res))
	}
	found := h.tool("x_memory_search", map[string]any{"workspace": ws, "query": "go vet committing"})
	if found.IsError || !strings.Contains(resultText(found), "go vet") {
		t.Fatalf("search: %s", resultText(found))
	}
	bad := h.tool("x_memory_remember", map[string]any{"workspace": ws, "content": "x", "kind": "architecture"})
	if !bad.IsError {
		t.Fatalf("unknown kind accepted: %s", resultText(bad))
	}

	// A new conversation asking about committing gets the memory injected.
	// Injection is fail-open within memoryBudget: on a starved machine (the
	// whole suite under -race) one lookup can miss it and inject nothing, so
	// a miss is retried with a fresh conversation rather than failing.
	x := newTranscript(t)
	x.user("How should I commit this change?")
	var in protocol.HookInput
	for attempt := 1; ; attempt++ {
		in = session(fmt.Sprintf("conv-m%d", attempt), ws, x.path)
		in.LastUserInput = "How should I commit this change? go vet"
		start := time.Now()
		steps := stepTexts(injectSteps(t, h.hook(protocol.EventSessionStart, in)))
		if anyContains(steps, "go vet") {
			break
		}
		if attempt == 3 {
			t.Fatalf("memory not injected in %d attempts: %q", attempt, steps)
		}
		t.Logf("attempt %d: no memory injected after %v (budget %v); retrying", attempt, time.Since(start), memoryBudget)
	}

	// Stop mines the finished turn for candidates.
	writeFailFixTurn(x, ws)
	h.hook(protocol.EventStop, in)
	waitUntil(t, 10*time.Second, "staged memory candidates", func() bool {
		st := structured(t, h.tool("app_memory_list", map[string]any{"workspace": ws, "status": "all"}))
		counts, _ := st["counts"].(map[string]any)
		staged, _ := counts["staged"].(float64)
		mems, _ := st["memories"].([]any)
		return staged > 0 || len(mems) > 1
	})
}

func writeGoModule(t *testing.T, ws string) {
	t.Helper()
	files := map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.22\n",
		"calc.go": "package calc\n\n// Add returns a+b.\nfunc Add(a, b int) int { return a + b }\n\ntype Acc struct{ total int }\n\nfunc (c *Acc) Push(v int) { c.total = Add(c.total, v) }\n",
		"use.go":  "package calc\n\nfunc Twice(v int) int { return Add(v, v) }\n",
		".env":    "TOKEN=secret\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPhase2CodeIntelTools(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	writeGoModule(t, ws)
	outside := filepath.Join(t.TempDir(), "o.go")
	if err := os.WriteFile(outside, []byte("package o\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := h.tool("x_code_outline", map[string]any{"workspace": ws, "path": "calc.go"})
	if res.IsError || !strings.Contains(resultText(res), "Add") || !strings.Contains(resultText(res), "Push") {
		t.Fatalf("outline: %s", resultText(res))
	}
	for _, p := range []string{outside, "../" + filepath.Base(filepath.Dir(outside)) + "/o.go", ".env"} {
		if r := h.tool("x_code_outline", map[string]any{"workspace": ws, "path": p}); !r.IsError {
			t.Fatalf("outline of %s allowed: %s", p, resultText(r))
		}
	}

	if _, err := exec.LookPath("gopls"); err != nil {
		t.Log("gopls not installed: skipping language-server checks")
		return
	}
	def := h.tool("x_find_definition", map[string]any{"workspace": ws, "path": "use.go", "line": 3, "symbol": "Add"})
	if def.IsError || !strings.Contains(resultText(def), "calc.go:4") {
		t.Fatalf("definition: %s", resultText(def))
	}
	// Symbol only: the first declaration in the file is the query position.
	if bySym := h.tool("x_find_definition", map[string]any{"workspace": ws, "path": "calc.go", "symbol": "Add"}); bySym.IsError || !strings.Contains(resultText(bySym), "calc.go:4") {
		t.Fatalf("definition by symbol: %s", resultText(bySym))
	}
	if r := h.tool("x_find_definition", map[string]any{"workspace": ws, "path": "calc.go"}); !r.IsError {
		t.Fatalf("definition without line or symbol accepted: %s", resultText(r))
	}
	refs := h.tool("x_find_references", map[string]any{"workspace": ws, "path": "calc.go", "symbol": "Add", "include_declaration": true})
	if refs.IsError || !strings.Contains(resultText(refs), "use.go:3") {
		t.Fatalf("references: %s", resultText(refs))
	}
	ren := h.tool("x_semantic_rename", map[string]any{"workspace": ws, "path": "calc.go", "line": 4, "symbol": "Add", "new_name": "Sum"})
	if ren.IsError || !strings.Contains(resultText(ren), "Undo with x_rewind") {
		t.Fatalf("rename: %s", resultText(ren))
	}
	for _, f := range []string{"calc.go", "use.go"} {
		b, _ := os.ReadFile(filepath.Join(ws, f))
		if strings.Contains(string(b), "Add(") || !strings.Contains(string(b), "Sum(") {
			t.Fatalf("%s not renamed:\n%s", f, b)
		}
	}
	// Introduce an error: diagnostics come back from the server.
	if err := os.WriteFile(filepath.Join(ws, "broken.go"), []byte("package calc\n\nfunc Broken() int { return \"s\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A loaded machine may need more than one call: until gopls has checked
	// the new file the tool says so instead of reporting it clean.
	var diag protocol.ToolCallResult
	waitUntil(t, 60*time.Second, "diagnostics for broken.go", func() bool {
		diag = h.tool("x_get_diagnostics", map[string]any{"workspace": ws, "paths": []string{"broken.go"}})
		if txt := resultText(diag); diag.IsError || strings.Contains(txt, "none reported") {
			t.Fatalf("diagnostics: %s", txt)
		}
		return strings.Contains(resultText(diag), "broken.go:3")
	})
	lsp := structured(t, h.tool("app_lsp_status", map[string]any{"workspace": ws}))
	if servers, _ := lsp["servers"].([]any); len(servers) == 0 {
		t.Fatalf("lsp status: %v", lsp)
	}
}

func TestPhase2MCPSchemaProbe(t *testing.T) {
	hostDir := t.TempDir()
	t.Setenv(EnvHostConfigDir, hostDir)
	cfgJSON := fmt.Sprintf(`{"mcpServers":{"fake":{"command":%q,"args":["-test.run=^$"],"env":{%q:"1"}},"remote":{"serverUrl":"https://example.invalid/mcp"}}}`, os.Args[0], envFakeMCP)
	if err := os.WriteFile(filepath.Join(hostDir, "mcp_config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	x := newTranscript(t)
	writeFailFixTurn(x, ws)
	h.hook(protocol.EventSessionStart, session("conv-p", ws, x.path))

	// Probing is off by default: the report says how to enable it.
	text := resultText(h.tool("x_context_xray", map[string]any{"workspace": ws}))
	if !strings.Contains(text, "probe_mcp = true") {
		t.Fatalf("no probe hint:\n%s", text)
	}
	// Enable it globally (AGYX_CONFIG points at the global config file).
	if err := os.WriteFile(os.Getenv("AGYX_CONFIG"), []byte("version = 1\n[transcript]\nprobe_mcp = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.tool("x_context_xray", map[string]any{"workspace": ws, "probe_mcp": true})
	text = resultText(res)
	if res.IsError || !strings.Contains(text, "fake") || !strings.Contains(text, "remote MCP servers not measured: remote") {
		t.Fatalf("probe result:\n%s", text)
	}
	db, err := sql.Open("sqlite", "file:"+h.layout.DB+"?_pragma=busy_timeout(5000)&_pragma=query_only(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var tools int
	waitUntil(t, 5*time.Second, "probe cache row", func() bool {
		return db.QueryRow(`SELECT tools FROM mcp_probe_cache WHERE server='user#fake'`).Scan(&tools) == nil
	})
	if tools != 3 {
		t.Fatalf("probe cache: tools=%d", tools)
	}
}

func TestPhase2BTW(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	writeGoModule(t, ws)
	x := newTranscript(t)
	writeFailFixTurn(x, ws)
	h.hook(protocol.EventSessionStart, session("conv-btw", ws, x.path))
	res := h.tool("x_btw", map[string]any{"workspace": ws, "question": "what is uncommitted on this branch, and what does calc.go define?"})
	if res.IsError {
		t.Fatalf("btw: %s", resultText(res))
	}
	text := resultText(res)
	if !strings.Contains(text, "branch main") || !strings.Contains(text, "calc.go") || len(text) > 4<<10 {
		t.Fatalf("btw text:\n%s", text)
	}
	if secs, _ := structured(t, res)["sections"].([]any); len(secs) < 2 {
		t.Fatalf("btw sections: %v", secs)
	}
	errs := resultText(h.tool("x_btw", map[string]any{"workspace": ws, "question": "why did the test fail earlier?"}))
	if !strings.Contains(errs, "FAIL") && !strings.Contains(errs, "want 3") {
		t.Fatalf("btw errors:\n%s", errs)
	}
}
