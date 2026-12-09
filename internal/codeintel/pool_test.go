package codeintel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
)

// serverText asks the fake server for its copy of a document ("" and false
// when the document is not open there).
func serverText(t *testing.T, p *Pool, ws, path string) (string, bool) {
	t.Helper()
	tg, err := p.resolveTarget(ws, path)
	if err != nil {
		t.Fatal(err)
	}
	s := p.runningServer(tg)
	if s == nil {
		t.Fatalf("no running server for %s", path)
	}
	s.mu.Lock()
	in := s.inst
	s.mu.Unlock()
	var text *string
	if err := in.conn.Call(context.Background(), "fake/getText", map[string]any{"uri": PathToURI(tg.path)}, &text); err != nil {
		t.Fatal(err)
	}
	if text == nil {
		return "", false
	}
	return *text, true
}

func TestPoolLifecycle(t *testing.T) {
	t.Setenv("AGYX_TEST_SECRET_TOKEN", "do-not-leak")
	h := newFakeHarness(t)
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Join(h.ws, "bin"))
	p := h.pool()
	h.write("fake.mod", "")
	path := h.write("main.fk", "func Alpha() {}\nfunc Beta() {}\n")
	ctx := context.Background()

	if st := p.Status(); len(st) != 0 {
		t.Fatalf("servers before first use: %+v", st)
	}
	syms, engine, err := p.Outline(ctx, h.ws, "main.fk")
	if err != nil {
		t.Fatal(err)
	}
	if engine != "lsp" || len(syms) != 2 || syms[0].Name != "Alpha" || syms[0].Kind != "function" ||
		syms[1].Name != "Beta" || syms[1].Range != (Location{Path: path, Line: 2, Column: 1, EndLine: 2, EndColumn: 15}) {
		t.Fatalf("outline = %s %+v", engine, syms)
	}
	st := p.Status()
	if len(st) != 1 {
		t.Fatalf("status = %+v", st)
	}
	s0 := st[0]
	if s0.State != StateRunning || s0.Language != "fake" || s0.Root != h.ws || s0.PID <= 0 || s0.OpenDocs != 1 ||
		!strings.Contains(s0.Command, fakeLSPFlag) || s0.StartedAt.IsZero() || s0.LastUsed.IsZero() || !proc.Alive(s0.PID) {
		t.Fatalf("status = %+v", s0)
	}

	// The initialize handshake.
	inits := h.messages("initialize")
	if len(inits) != 1 {
		t.Fatalf("initialize sent %d times", len(inits))
	}
	ip := inits[0].Params
	if ip["rootUri"] != PathToURI(h.ws) || ip["processId"] != float64(os.Getpid()) {
		t.Errorf("initialize params = %v", ip)
	}
	if _, ok := ip["initializationOptions"]; ok {
		t.Errorf("unexpected initializationOptions: %v", ip["initializationOptions"])
	}
	caps := ip["capabilities"].(map[string]any)
	if encs := fmt.Sprint(caps["general"].(map[string]any)["positionEncodings"]); encs != "[utf-8 utf-16]" {
		t.Errorf("positionEncodings = %s", encs)
	}
	wsCaps := caps["workspace"].(map[string]any)
	if wsCaps["applyEdit"] != false || wsCaps["configuration"] != true {
		t.Errorf("workspace capabilities = %v", wsCaps)
	}
	if n := len(h.messages("initialized")); n != 1 {
		t.Errorf("initialized sent %d times", n)
	}
	opens := h.messages("textDocument/didOpen")
	if len(opens) != 1 {
		t.Fatalf("didOpen sent %d times", len(opens))
	}
	td := opens[0].Params["textDocument"].(map[string]any)
	if td["uri"] != PathToURI(path) || td["languageId"] != "fake" || td["version"] != float64(1) || td["text"] != "func Alpha() {}\nfunc Beta() {}\n" {
		t.Errorf("didOpen = %v", td)
	}
	// The server ran with a sanitized environment.
	for _, e := range h.entries() {
		if e.Dir != "env" {
			continue
		}
		for _, kv := range e.Env {
			if strings.Contains(kv, "do-not-leak") {
				t.Errorf("secret leaked into server environment: %s", kv)
			}
			if strings.HasPrefix(kv, "PATH=") && strings.Contains(kv, h.ws) {
				t.Errorf("workspace directory on server PATH: %s", kv)
			}
		}
	}

	// A second request reuses the server and the open document.
	if _, _, err := p.Outline(ctx, h.ws, path); err != nil {
		t.Fatal(err)
	}
	if n := len(h.messages("textDocument/didOpen")); n != 1 {
		t.Errorf("didOpen sent %d times", n)
	}

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if proc.Alive(s0.PID) {
		t.Error("server still alive after Close")
	}
	if len(h.messages("shutdown")) != 1 || len(h.messages("exit")) != 1 {
		t.Errorf("shutdown/exit not sent: %d/%d", len(h.messages("shutdown")), len(h.messages("exit")))
	}
	if err := p.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if _, _, err := p.Outline(ctx, h.ws, path); !errors.Is(err, ErrClosed) {
		t.Errorf("Outline after Close = %v", err)
	}
	if _, err := p.Definition(ctx, h.ws, Query{Path: path, Line: 1}); !errors.Is(err, ErrClosed) {
		t.Errorf("Definition after Close = %v", err)
	}
	if _, err := p.Diagnostics(ctx, h.ws, []string{path}, 0); !errors.Is(err, ErrClosed) {
		t.Errorf("Diagnostics after Close = %v", err)
	}
	if _, _, err := p.Rename(ctx, h.ws, Query{Path: path, Line: 1}, "x"); !errors.Is(err, ErrClosed) {
		t.Errorf("Rename after Close = %v", err)
	}
	p.NotifyChanged(h.ws, nil)
	if n := p.Sweep(time.Now().Add(time.Hour)); n != 0 || len(p.Status()) != 0 {
		t.Errorf("Sweep/Status after Close: %d %v", n, p.Status())
	}
	h.assertNoLeaks()
}

func TestPoolNavigation(t *testing.T) {
	for _, variant := range []struct {
		name string
		opts []string
	}{
		{"utf-16", []string{"encoding=utf-16"}},
		{"utf-8 documentChanges", []string{"encoding=utf-8", "doc-changes=1"}},
		{"default encoding", []string{"encoding=none"}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			h := newFakeHarness(t)
			p := h.pool(append([]string{"no-diag=1"}, variant.opts...)...)
			line3 := "func main() { Foo(); /* 😀 */ Foo() }"
			mainSrc := "// 😀 𝄞 notes\nfunc Foo() {}\n" + line3 + "\n"
			main := h.write("main.fk", mainSrc)
			other := h.write("pkg/other.fk", "func Bar() { Foo() }\n")
			ctx := context.Background()
			// The fake server indexes open documents only.
			if _, _, err := p.Outline(ctx, h.ws, "pkg/other.fk"); err != nil {
				t.Fatal(err)
			}
			decl := Location{Path: main, Line: 2, Column: 6, EndLine: 2, EndColumn: 9}
			first := strings.Index(line3, "Foo") + 1
			second := strings.LastIndex(line3, "Foo") + 1

			for _, q := range []Query{
				{Path: "main.fk", Line: 3, Symbol: "Foo"},
				{Path: main, Line: 3, Column: second + 1},
				{Path: "main.fk", Line: 3, Symbol: "pkg.Foo"}, // qualified name, last segment on the line
				{Path: "pkg/other.fk", Symbol: "Foo"},         // workspace/symbol
				{Path: "main.fk", Line: 2},                    // first non-blank of the line: "func" → no word "func" decl
			} {
				locs, err := p.Definition(ctx, h.ws, q)
				if q.Line == 2 && q.Symbol == "" {
					// "func" is not declared: the fake returns null.
					if err != nil || len(locs) != 0 {
						t.Errorf("Definition(%+v) = %v, %v", q, locs, err)
					}
					continue
				}
				if err != nil || len(locs) != 1 || locs[0] != decl {
					t.Errorf("Definition(%+v) = %+v, %v; want %+v", q, locs, err, decl)
				}
			}

			refs, err := p.References(ctx, h.ws, Query{Path: "main.fk", Line: 2, Column: 6}, true)
			if err != nil {
				t.Fatal(err)
			}
			want := []Location{
				decl,
				{Path: main, Line: 3, Column: first, EndLine: 3, EndColumn: first + 3},
				{Path: main, Line: 3, Column: second, EndLine: 3, EndColumn: second + 3},
				{Path: other, Line: 1, Column: 14, EndLine: 1, EndColumn: 17},
			}
			if fmt.Sprint(refs) != fmt.Sprint(want) {
				t.Errorf("References =\n%+v\nwant\n%+v", refs, want)
			}
			if rp := h.messages("textDocument/references"); len(rp) == 0 ||
				rp[0].Params["context"].(map[string]any)["includeDeclaration"] != true {
				t.Errorf("includeDeclaration not sent: %+v", rp)
			}

			diff, files, err := p.Rename(ctx, h.ws, Query{Path: "main.fk", Line: 2, Symbol: "Foo"}, "Qux")
			if err != nil {
				t.Fatal(err)
			}
			if files != 2 || !strings.Contains(diff, "--- a/main.fk\n+++ b/main.fk\n") || !strings.Contains(diff, "+++ b/pkg/other.fk\n") {
				t.Fatalf("rename diff (%d files):\n%s", files, diff)
			}
			got := verifyThroughPatcher(t, h.ws, diff)
			if got["main.fk"] != strings.ReplaceAll(mainSrc, "Foo", "Qux") || got["pkg/other.fk"] != "func Bar() { Qux() }\n" {
				t.Errorf("rename result = %q", got)
			}
			if data, _ := os.ReadFile(main); string(data) != mainSrc {
				t.Error("Rename wrote to disk")
			}

			// Errors.
			h.write("kw.fk", "keyword here\n")
			if _, _, err := p.Rename(ctx, h.ws, Query{Path: "kw.fk", Line: 1, Symbol: "keyword"}, "x"); err == nil || !strings.Contains(err.Error(), "cannot be renamed") {
				t.Errorf("rename of a keyword = %v", err)
			}
			for _, bad := range []string{"", "  ", "a\nb"} {
				if _, _, err := p.Rename(ctx, h.ws, Query{Path: "main.fk", Line: 2, Symbol: "Foo"}, bad); err == nil {
					t.Errorf("rename to %q accepted", bad)
				}
			}
			if _, err := p.Definition(ctx, h.ws, Query{Path: "main.fk", Line: 1, Symbol: "Nope"}); !errors.Is(err, ErrNotFound) {
				t.Errorf("missing symbol on line = %v", err)
			}
			if _, err := p.Definition(ctx, h.ws, Query{Path: "main.fk", Symbol: "Missing"}); !errors.Is(err, ErrNotFound) {
				t.Errorf("missing workspace symbol = %v", err)
			}
			if _, err := p.Definition(ctx, h.ws, Query{Path: "main.fk", Line: 99}); err == nil || !strings.Contains(err.Error(), "past the end") {
				t.Errorf("line past end = %v", err)
			}
			if _, err := p.Definition(ctx, h.ws, Query{Path: "main.fk"}); err == nil {
				t.Error("empty query accepted")
			}
			if _, err := p.Definition(ctx, h.ws, Query{Path: "nope.fk", Line: 1}); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("missing file = %v", err)
			}
		})
	}
}

func TestPoolRenameStaleVersion(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1", "doc-changes=1", "version-skew=1")
	h.write("a.fk", "func Foo() {}\n")
	_, _, err := p.Rename(context.Background(), h.ws, Query{Path: "a.fk", Line: 1, Symbol: "Foo"}, "Bar")
	if err == nil || !strings.Contains(err.Error(), "is current") {
		t.Fatalf("stale rename = %v", err)
	}
}

func TestPoolServerToClientRequests(t *testing.T) {
	h := newFakeHarness(t)
	cfg := h.server([]string{".fk"}, "ask-config=1", "no-diag=1")
	cfg.InitOptions = map[string]any{"fake": map[string]any{"nested": map[string]any{"x": 1}}, "top": true}
	p := NewPool(testConfig(map[string]config.LSPServer{"fake": cfg}), nil)
	shortenTimings(p)
	defer p.Close()
	h.write("a.fk", "func A() {}\n")
	if _, _, err := p.Outline(context.Background(), h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(h.messages("initialize")[0].Params["initializationOptions"]); got != "map[fake:map[nested:map[x:1]] top:true]" {
		t.Errorf("initializationOptions = %s", got)
	}
	resp := map[string]logEntry{}
	for _, e := range h.entries() {
		if e.Dir == "resp" {
			resp[e.Method] = e
		}
	}
	check := func(method, wantResult, wantErr string) {
		t.Helper()
		e, ok := resp[method]
		if !ok {
			t.Errorf("%s: no response", method)
			return
		}
		if string(e.Result) != wantResult || !strings.Contains(string(e.Error), wantErr) {
			t.Errorf("%s: result %s error %s; want %s / %s", method, e.Result, e.Error, wantResult, wantErr)
		}
	}
	check("workspace/configuration", `[{"nested":{"x":1}},{"x":1},null,{"fake":{"nested":{"x":1}},"top":true}]`, "null")
	check("window/workDoneProgress/create", "null", "null")
	check("client/registerCapability", "null", "null")
	check("workspace/applyEdit", `{"applied":false,"failureReason":"agy-x applies edits only through its patcher"}`, "null")
	check("fake/unknownMethod", "null", `"code":-32601`)
}

func TestPoolCancellation(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("hang=textDocument/definition", "no-diag=1")
	h.write("a.fk", "func A() {}\nfunc B() { A() }\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Definition(ctx, h.ws, Query{Path: "a.fk", Line: 2, Symbol: "A"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Definition = %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("cancellation took %s", el)
	}
	waitFor(t, 5*time.Second, "$/cancelRequest", func() bool { return len(h.messages("$/cancelRequest")) == 1 })
	defs := h.messages("textDocument/definition")
	cancelID := h.messages("$/cancelRequest")[0].Params["id"]
	if len(defs) != 1 || string(defs[0].ID) != fmt.Sprint(cancelID) {
		t.Fatalf("cancelled id %v, definition requests %+v", cancelID, defs)
	}
	// The connection and server stay usable.
	refs, err := p.References(context.Background(), h.ws, Query{Path: "a.fk", Line: 2, Symbol: "A"}, true)
	if err != nil || len(refs) != 2 {
		t.Fatalf("References after cancel = %v, %v", refs, err)
	}
	if stateOf(p) != StateRunning {
		t.Fatalf("state = %s", stateOf(p))
	}
}

func startsOf(h *fakeHarness) int {
	n := 0
	for _, e := range h.entries() {
		if e.Dir == "env" && e.Start > n {
			n = e.Start
		}
	}
	return n
}

func TestPoolRestartWithBackoff(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("crash-running=2", "crash-delay=150ms", "no-diag=1")
	path := h.write("a.fk", "func A() {}\n")
	ctx := context.Background()
	if _, _, err := p.Outline(ctx, h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, "third instance", func() bool {
		return startsOf(h) >= 3 && stateOf(p) == StateRunning && len(p.Status()) == 1 && p.Status()[0].PID > 0
	})
	// Give the third instance time to (not) crash.
	time.Sleep(400 * time.Millisecond)
	if startsOf(h) != 3 || stateOf(p) != StateRunning {
		t.Fatalf("starts = %d, state = %s", startsOf(h), stateOf(p))
	}
	// The open document was re-opened in every new instance.
	reopened := map[int]bool{}
	for _, e := range h.messages("textDocument/didOpen") {
		if e.Params["textDocument"].(map[string]any)["uri"] == PathToURI(path) {
			reopened[e.Start] = true
		}
	}
	if !reopened[1] || !reopened[2] || !reopened[3] {
		t.Errorf("didOpen per start = %v", reopened)
	}
	if text, ok := serverText(t, p, h.ws, "a.fk"); !ok || text != "func A() {}\n" {
		t.Errorf("server text after restart = %q, %v", text, ok)
	}
	syms, engine, err := p.Outline(ctx, h.ws, "a.fk")
	if err != nil || engine != "lsp" || len(syms) != 1 {
		t.Fatalf("Outline after restarts = %v %s %v", syms, engine, err)
	}
	s := p.Status()[0]
	p.mu.Lock()
	srv := p.servers[serverKey{"fake", h.ws}]
	p.mu.Unlock()
	srv.mu.Lock()
	crashes := len(srv.crashes)
	srv.mu.Unlock()
	if crashes != 2 || s.State != StateRunning {
		t.Errorf("crashes = %d, status = %+v", crashes, s)
	}
	p.Close()
	h.assertNoLeaks()
}

func TestPoolFailsAfterRepeatedCrashes(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("crash-starts=100", "no-diag=1")
	p.t.crashWindow = 5 * time.Second
	h.write("a.fk", "func A() {}\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, err := p.Outline(ctx, h.ws, "a.fk")
	if err == nil || !strings.Contains(err.Error(), "not restarting") || !strings.Contains(err.Error(), "crashing during initialize") {
		t.Fatalf("Outline = %v", err)
	}
	if n := startsOf(h); n != p.t.maxRestarts+1 {
		t.Fatalf("starts = %d, want %d", n, p.t.maxRestarts+1)
	}
	if stateOf(p) != StateFailed {
		t.Fatalf("state = %s", stateOf(p))
	}
	// Failed servers fail fast without new spawns.
	start := time.Now()
	if _, err := p.Definition(ctx, h.ws, Query{Path: "a.fk", Line: 1}); err == nil || !strings.Contains(err.Error(), "not restarting") {
		t.Fatalf("Definition on failed server = %v", err)
	}
	if el := time.Since(start); el > time.Second || startsOf(h) != p.t.maxRestarts+1 {
		t.Fatalf("failed server was retried (%s, %d starts)", el, startsOf(h))
	}
	// Sweep keeps the failed slot inside the crash window and forgets it
	// afterwards (failed slots do not count as evictions).
	if n := p.Sweep(time.Now()); n != 0 || stateOf(p) != StateFailed {
		t.Fatalf("Sweep inside window: %d %s", n, stateOf(p))
	}
	if n := p.Sweep(time.Now().Add(p.t.crashWindow + time.Second)); n != 0 || len(p.Status()) != 0 {
		t.Fatalf("Sweep after window: %d %v", n, p.Status())
	}
	p.Close()
	h.assertNoLeaks()
}

func TestPoolSpawnFailure(t *testing.T) {
	ws := canonTempDir(t)
	writeFiles(t, ws, map[string]string{"a.fk": "x\n", "b.fq": "y\n"})
	p := NewPool(testConfig(map[string]config.LSPServer{
		"missing-abs":  {Command: []string{filepath.Join(ws, "no-such-server")}, Extensions: []string{".fk"}},
		"missing-bare": {Command: []string{"no-such-language-server-xyz"}, Extensions: []string{"fq"}},
		"disabled":     {Command: []string{"whatever"}, Extensions: []string{".fd"}, Disabled: true},
	}), nil)
	defer p.Close()
	ctx := context.Background()
	if _, _, err := p.Outline(ctx, ws, "a.fk"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("absolute missing server = %v", err)
	}
	if _, err := p.Definition(ctx, ws, Query{Path: "b.fq", Line: 1}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bare missing server = %v", err)
	}
	st := p.Status()
	if len(st) != 2 || st[0].State != StateFailed || st[1].State != StateFailed || st[0].PID != 0 ||
		!strings.Contains(st[0].Command, "no-such-server") || !strings.Contains(st[1].Command, "no-such-language-server-xyz") {
		t.Errorf("status = %+v", st)
	}
	writeFiles(t, ws, map[string]string{"c.fd": "z\n"})
	if _, err := p.Definition(ctx, ws, Query{Path: "c.fd", Line: 1}); !errors.Is(err, ErrNoServer) {
		t.Errorf("disabled server = %v", err)
	}
}

func TestPoolIdleEviction(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	h.write("a.fk", "func A() {}\nfunc B() { A() }\n")
	ctx := context.Background()
	if _, _, err := p.Outline(ctx, h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	pid := p.Status()[0].PID
	if n := p.Sweep(time.Now()); n != 0 || stateOf(p) != StateRunning {
		t.Fatalf("Sweep of a fresh server evicted %d", n)
	}
	if n := p.Sweep(time.Now().Add(DefaultIdleTTL + time.Minute)); n != 1 || len(p.Status()) != 0 {
		t.Fatalf("Sweep of idle server = %d, status %v", n, p.Status())
	}
	waitFor(t, 10*time.Second, "evicted server to exit", func() bool { return !proc.Alive(pid) })
	if len(h.messages("shutdown")) != 1 || len(h.messages("exit")) != 1 {
		t.Errorf("eviction did not shut down cleanly")
	}
	// The next request starts a fresh server.
	if _, _, err := p.Outline(ctx, h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	if st := p.Status(); len(st) != 1 || st[0].PID == pid || startsOf(h) != 2 {
		t.Fatalf("status after respawn = %+v", st)
	}

	// A configured idle_ttl is honoured.
	p.cfg.IdleTTL = config.Duration{Duration: time.Minute}
	if n := p.Sweep(time.Now().Add(2 * time.Minute)); n != 1 {
		t.Fatalf("Sweep with idle_ttl=1m evicted %d", n)
	}
	p.Close()
	h.assertNoLeaks()
}

func TestPoolBusyServerNotEvicted(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("hang=textDocument/definition", "no-diag=1")
	h.write("a.fk", "func A() {}\nfunc B() { A() }\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Definition(ctx, h.ws, Query{Path: "a.fk", Line: 2, Symbol: "A"})
		done <- err
	}()
	waitFor(t, 10*time.Second, "definition request", func() bool { return len(h.messages("textDocument/definition")) == 1 })
	if n := p.Sweep(time.Now().Add(DefaultIdleTTL + time.Hour)); n != 0 {
		t.Fatalf("busy server evicted")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Definition = %v", err)
	}
	if n := p.Sweep(time.Now().Add(DefaultIdleTTL + time.Hour)); n != 1 {
		t.Fatalf("idle server not evicted: %d", n)
	}
}

func TestPoolMaxServersLRU(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	p.cfg.MaxServers = 2
	for _, d := range []string{"a", "b", "c"} {
		h.write(d+"/fake.mod", "")
		h.write(d+"/x.fk", "func X() {}\n")
	}
	ctx := context.Background()
	pids := map[string]int{}
	outline := func(d string) {
		t.Helper()
		if _, _, err := p.Outline(ctx, h.ws, d+"/x.fk"); err != nil {
			t.Fatal(err)
		}
		for _, s := range p.Status() {
			pids[filepath.Base(s.Root)] = s.PID
		}
	}
	outline("a")
	outline("b")
	time.Sleep(5 * time.Millisecond)
	outline("a") // a becomes the most recently used
	outline("c") // evicts b
	var roots []string
	for _, s := range p.Status() {
		roots = append(roots, filepath.Base(s.Root)+":"+s.State)
	}
	if strings.Join(roots, ",") != "a:running,c:running" {
		t.Fatalf("servers = %v", roots)
	}
	waitFor(t, 10*time.Second, "LRU server to exit", func() bool { return !proc.Alive(pids["b"]) })
	if !proc.Alive(pids["a"]) || !proc.Alive(pids["c"]) {
		t.Fatal("wrong server evicted")
	}
	p.Close()
	h.assertNoLeaks()
}

func TestPoolDiagnosticsSettle(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("diag-delay=50ms", "diag-burst=3", "diag-gap=100ms")
	path := h.write("a.fk", "ok\n😀 x ERROR\n")
	ctx := context.Background()
	start := time.Now()
	ds, err := p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// Bursts at ~50, 150, 250 ms after didOpen, then 300 ms of quiet.
	if el := time.Since(start); el < 500*time.Millisecond {
		t.Errorf("returned after %s, before the publications settled", el)
	}
	want := Diagnostic{Path: path, Range: Location{Path: path, Line: 2, Column: 8, EndLine: 2, EndColumn: 13},
		Severity: "error", Source: "fake", Code: "42", Message: "bad thing #3"}
	if len(ds) != 1 || ds[0] != want {
		t.Fatalf("diagnostics = %+v\nwant %+v", ds, want)
	}

	// After an edit only publications for the new version count.
	if err := os.WriteFile(path, []byte("ok\n😀 x ERROR\nERROR again\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ds, err = p.Diagnostics(ctx, h.ws, []string{path}, 300*time.Millisecond)
	if err != nil || len(ds) != 2 || ds[1].Range.Line != 3 || ds[0].Message != "bad thing #3" || ds[1].Message != "bad thing #3" {
		t.Fatalf("diagnostics after edit = %+v, %v", ds, err)
	}
	// settle 0 returns the cache at once; no paths returns everything cached
	// under the workspace.
	start = time.Now()
	ds, err = p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 0)
	if err != nil || len(ds) != 2 || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("cached diagnostics = %+v, %v (%s)", ds, err, time.Since(start))
	}
	ds, err = p.Diagnostics(ctx, h.ws, nil, 0)
	if err != nil || len(ds) != 2 || ds[0].Path != path {
		t.Fatalf("workspace diagnostics = %+v, %v", ds, err)
	}
	if st := p.Status(); st[0].Diagnostics != 2 {
		t.Errorf("Status.Diagnostics = %d", st[0].Diagnostics)
	}
	// Files without a server are skipped; files outside are refused.
	h.write("notes.txt", "ERROR\n")
	if ds, err := p.Diagnostics(ctx, h.ws, []string{"notes.txt"}, 100*time.Millisecond); err != nil || len(ds) != 0 {
		t.Errorf("no-server file: %v %v", ds, err)
	}
	if _, err := p.Diagnostics(ctx, h.ws, []string{"../x.fk"}, 0); !errors.Is(err, ErrOutsideWorkspace) {
		t.Errorf("outside path: %v", err)
	}
	// A deleted file is reported as an error.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deleted file: %v", err)
	}
}

func TestPoolDiagnosticsSilentServer(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	h.write("a.fk", "ERROR\n")
	start := time.Now()
	ds, err := p.Diagnostics(context.Background(), h.ws, []string{"a.fk"}, 100*time.Millisecond)
	// No publication is not "no problems": the file is reported as pending.
	var pe *PendingDiagnosticsError
	if !errors.Is(err, ErrDiagnosticsPending) || !errors.As(err, &pe) || len(pe.Paths) != 1 || len(ds) != 0 {
		t.Fatalf("diagnostics = %v, %v", ds, err)
	}
	// Bounded by the freshness cap (4·settle + 1 s), not hanging.
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("silent server waited %s", el)
	}
}

// A publication slower than the freshness cap leaves the file pending: the
// previous content's diagnostics are not reported as current. Once the
// server has published, the same content is served normally.
func TestPoolDiagnosticsLatePublicationPending(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("diag-delay=50ms")
	path := h.write("a.fk", "ok\n")
	h.write("b.fk", "ERROR b\n")
	ctx := context.Background()
	if ds, err := p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 100*time.Millisecond); err != nil || len(ds) != 0 {
		t.Fatalf("clean file = %v, %v", ds, err)
	}
	p.Close()

	// A slow server: an edit that introduces an error is published after
	// the cap (4·100ms + 1s).
	slow := h.pool("diag-delay=2500ms")
	if _, err := slow.Diagnostics(ctx, h.ws, []string{"a.fk"}, 100*time.Millisecond); !errors.Is(err, ErrDiagnosticsPending) {
		t.Fatalf("cold slow server: %v", err)
	}
	waitFor(t, 10*time.Second, "first publication", func() bool {
		ds, err := slow.Diagnostics(ctx, h.ws, []string{"a.fk"}, 0)
		return err == nil && len(ds) == 0
	})
	if err := os.WriteFile(path, []byte("ok\nERROR now\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ds, err := slow.Diagnostics(ctx, h.ws, []string{"a.fk", "b.fk"}, 100*time.Millisecond)
	var pe *PendingDiagnosticsError
	if !errors.As(err, &pe) || len(pe.Paths) == 0 {
		t.Fatalf("edited file not pending: %v, %v", ds, err)
	}
	for _, d := range ds {
		if d.Path == path {
			t.Fatalf("stale diagnostics reported for the edited file: %+v", ds)
		}
	}
	waitFor(t, 10*time.Second, "publication for the edit", func() bool {
		ds, err := slow.Diagnostics(ctx, h.ws, []string{"a.fk"}, 0)
		return err == nil && len(ds) == 1 && ds[0].Range.Line == 2
	})
}

func TestPoolDiagnosticsColdStartDeadline(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("init-delay=1500ms")
	h.write("a.fk", "ERROR\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 800*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Diagnostics = %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("deadline overrun: %s", el)
	}
	if stateOf(p) != StateStarting {
		t.Fatalf("state = %s, want the server still starting", stateOf(p))
	}
	waitFor(t, 15*time.Second, "server to finish starting", func() bool { return stateOf(p) == StateRunning })
	ctx2, cancel2 := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel2()
	ds, err := p.Diagnostics(ctx2, h.ws, []string{"a.fk"}, 200*time.Millisecond)
	if err != nil || len(ds) != 1 {
		t.Fatalf("warm Diagnostics = %v, %v", ds, err)
	}
}

func TestPoolPullDiagnostics(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("pull=1")
	path := h.write("a.fk", "x ERROR y\n")
	ds, err := p.Diagnostics(context.Background(), h.ws, []string{"a.fk"}, 500*time.Millisecond)
	if err != nil || len(ds) != 1 || ds[0].Range != (Location{Path: path, Line: 1, Column: 3, EndLine: 1, EndColumn: 8}) {
		t.Fatalf("pull diagnostics = %+v, %v", ds, err)
	}
	if n := len(h.messages("textDocument/diagnostic")); n != 1 {
		t.Errorf("textDocument/diagnostic sent %d times", n)
	}
	ds, err = p.Diagnostics(context.Background(), h.ws, nil, 0)
	if err != nil || len(ds) != 1 {
		t.Fatalf("cached pull diagnostics = %+v, %v", ds, err)
	}
}

func TestPoolNotifyChanged(t *testing.T) {
	for _, enc := range []string{"utf-16", "utf-8"} {
		t.Run(enc, func(t *testing.T) {
			h := newFakeHarness(t)
			p := h.pool("encoding="+enc, "no-diag=1")
			v1 := "line one\n😀 two 𝄞\nthree\nfour\n"
			path := h.write("a.fk", v1)
			ctx := context.Background()
			if _, _, err := p.Outline(ctx, h.ws, "a.fk"); err != nil {
				t.Fatal(err)
			}

			// Explicit path: forced comparison, minimal line-range edit.
			v2 := "line one\n😀 TWO 𝄞 changed\nthree\nfour\n"
			h.write("a.fk", v2)
			p.NotifyChanged(h.ws, []string{"a.fk"})
			if text, _ := serverText(t, p, h.ws, "a.fk"); text != v2 {
				t.Fatalf("server text = %q", text)
			}
			changes := h.messages("textDocument/didChange")
			if len(changes) != 1 {
				t.Fatalf("didChange sent %d times", len(changes))
			}
			c := changes[0].Params
			if v := c["textDocument"].(map[string]any)["version"]; v != float64(2) {
				t.Errorf("version = %v", v)
			}
			cc := c["contentChanges"].([]any)[0].(map[string]any)
			if fmt.Sprint(cc["range"]) != "map[end:map[character:0 line:2] start:map[character:0 line:1]]" || cc["text"] != "😀 TWO 𝄞 changed\n" {
				t.Errorf("change = %v", cc)
			}
			watched := h.messages("workspace/didChangeWatchedFiles")
			if len(watched) != 1 || fmt.Sprint(watched[0].Params["changes"]) != fmt.Sprintf("[map[type:2 uri:%s]]", PathToURI(path)) {
				t.Errorf("didChangeWatchedFiles = %+v", watched)
			}

			// No paths: stat-based resync of open documents.
			v3 := v2 + "five 😀\n"
			h.write("a.fk", v3)
			p.NotifyChanged(h.ws, nil)
			if text, _ := serverText(t, p, h.ws, "a.fk"); text != v3 {
				t.Fatalf("server text after nil-path notify = %q", text)
			}
			// Same size, different content and mtime.
			v4 := strings.Replace(v3, "three", "THREE", 1)
			h.write("a.fk", v4)
			future := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(path, future, future); err != nil {
				t.Fatal(err)
			}
			p.NotifyChanged(h.ws, nil)
			if text, _ := serverText(t, p, h.ws, "a.fk"); text != v4 {
				t.Fatalf("server text after same-size edit = %q", text)
			}
			// Nothing changed: nothing is sent.
			n := len(h.messages("textDocument/didChange"))
			p.NotifyChanged(h.ws, nil)
			p.NotifyChanged(h.ws, []string{})
			serverText(t, p, h.ws, "a.fk") // round trip: the server has seen everything sent before
			if m := len(h.messages("textDocument/didChange")); m != n {
				t.Errorf("didChange sent for unchanged file (%d → %d)", n, m)
			}
			if m := len(h.messages("workspace/didChangeWatchedFiles")); m != 1 {
				t.Errorf("didChangeWatchedFiles sent without paths (%d)", m)
			}
			// Unopened files only get a watched-file event; paths outside
			// the workspace are ignored.
			h.write("b.fk", "func B() {}\n")
			p.NotifyChanged(h.ws, []string{filepath.Join(h.dir, "elsewhere.fk"), "b.fk"})
			if _, open := serverText(t, p, h.ws, "b.fk"); open {
				t.Error("NotifyChanged opened an unopened file")
			}
			// Deletion closes the document.
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			p.NotifyChanged(h.ws, []string{path})
			serverText(t, p, h.ws, "b.fk") // round trip: the server has processed the notifications
			if len(h.messages("textDocument/didClose")) != 1 || p.Status()[0].OpenDocs != 0 {
				t.Errorf("deleted document not closed: %d didClose, %+v", len(h.messages("textDocument/didClose")), p.Status())
			}
			watched = h.messages("workspace/didChangeWatchedFiles")
			if len(watched) != 3 {
				t.Fatalf("didChangeWatchedFiles sent %d times", len(watched))
			}
			if got := fmt.Sprint(watched[1].Params["changes"]); got != fmt.Sprintf("[map[type:2 uri:%s]]", PathToURI(filepath.Join(h.ws, "b.fk"))) {
				t.Errorf("change event = %s", got)
			}
			if got := fmt.Sprint(watched[2].Params["changes"]); got != fmt.Sprintf("[map[type:3 uri:%s]]", PathToURI(path)) {
				t.Errorf("deletion event = %s", got)
			}
		})
	}
}

func TestPoolNotifyChangedFullSync(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("sync=1", "no-diag=1")
	h.write("a.fk", "one\ntwo\n")
	if _, _, err := p.Outline(context.Background(), h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	h.write("a.fk", "one\n2\nthree\n")
	p.NotifyChanged(h.ws, []string{"a.fk"})
	if text, _ := serverText(t, p, h.ws, "a.fk"); text != "one\n2\nthree\n" {
		t.Fatalf("server text = %q", text)
	}
	cc := h.messages("textDocument/didChange")[0].Params["contentChanges"].([]any)[0].(map[string]any)
	if _, ok := cc["range"]; ok || cc["text"] != "one\n2\nthree\n" {
		t.Errorf("full-sync change = %v", cc)
	}
}

func TestPoolWorktreeWorkspaces(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	// A git worktree lives outside the main workspace and is used as its own
	// workspace root.
	wt := filepath.Join(h.dir, "worktrees", "feature")
	writeFiles(t, wt, map[string]string{"a.fk": "func A() {}\nfunc B() { A() }\n"})
	h.write("a.fk", "func A() {}\nfunc B() { A() }\n")
	ctx := context.Background()
	if _, _, err := p.Outline(ctx, h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	locs, err := p.Definition(ctx, wt, Query{Path: "a.fk", Line: 2, Symbol: "A"})
	if err != nil || len(locs) != 1 || locs[0].Path != filepath.Join(wt, "a.fk") {
		t.Fatalf("worktree Definition = %+v, %v", locs, err)
	}
	if st := p.Status(); len(st) != 2 {
		t.Fatalf("expected one server per workspace: %+v", st)
	}
	// NotifyChanged on the worktree touches only its server.
	writeFiles(t, wt, map[string]string{"a.fk": "func A() {}\nfunc C() { A() }\n"})
	p.NotifyChanged(wt, nil)
	if text, _ := serverText(t, p, wt, "a.fk"); text != "func A() {}\nfunc C() { A() }\n" {
		t.Fatalf("worktree server text = %q", text)
	}
	if text, _ := serverText(t, p, h.ws, "a.fk"); text != "func A() {}\nfunc B() { A() }\n" {
		t.Fatalf("main server text = %q", text)
	}
	// A symlinked spelling of the workspace is preserved in results.
	link := filepath.Join(h.dir, "link")
	if err := os.Symlink(wt, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	locs, err = p.Definition(ctx, link, Query{Path: filepath.Join(link, "a.fk"), Line: 2, Symbol: "A"})
	if err != nil || len(locs) != 1 || locs[0].Path != filepath.Join(link, "a.fk") {
		t.Fatalf("Definition via symlinked workspace = %+v, %v", locs, err)
	}
	ds, err := p.Diagnostics(ctx, link, nil, 0)
	if err != nil || len(ds) != 0 {
		t.Fatalf("Diagnostics via link = %v, %v", ds, err)
	}
	p.NotifyChanged(link, nil)
}

func TestPoolPathValidation(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	outside := filepath.Join(h.dir, "outside.fk")
	if err := os.WriteFile(outside, []byte("func O() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, path := range []string{"../outside.fk", outside} {
		if _, _, err := p.Outline(ctx, h.ws, path); !errors.Is(err, ErrOutsideWorkspace) {
			t.Errorf("Outline(%q) = %v", path, err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(h.ws, "link.fk")); err == nil {
		if _, err := p.Definition(ctx, h.ws, Query{Path: "link.fk", Line: 1}); !errors.Is(err, ErrOutsideWorkspace) {
			t.Errorf("symlink escaping the workspace = %v", err)
		}
	}
	if _, _, err := p.Outline(ctx, "relative/ws", "a.fk"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative workspace = %v", err)
	}
	if _, _, err := p.Outline(ctx, h.ws, ""); err == nil {
		t.Error("empty path accepted")
	}
	if err := os.Mkdir(filepath.Join(h.ws, "dir.fk"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Outline(ctx, h.ws, "dir.fk"); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory = %v", err)
	}
	h.write("x.unknown", "?")
	if _, _, err := p.Outline(ctx, h.ws, "x.unknown"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("unknown type outline = %v", err)
	}
	if _, err := p.Definition(ctx, h.ws, Query{Path: "x.unknown", Line: 1}); !errors.Is(err, ErrNoServer) {
		t.Errorf("unknown type definition = %v", err)
	}
	if st := p.Status(); len(st) != 0 {
		t.Errorf("servers spawned for rejected paths: %+v", st)
	}
	// Documents above the size limit are refused.
	p.t.maxDocBytes = 64
	h.write("big.fk", strings.Repeat("x", 100))
	if _, _, err := p.Outline(ctx, h.ws, "big.fk"); err == nil || !strings.Contains(err.Error(), "document limit") {
		t.Errorf("big document = %v", err)
	}
}

func TestPoolDisabled(t *testing.T) {
	h := newFakeHarness(t)
	cfg := testConfig(map[string]config.LSPServer{"fake": h.server([]string{".fk"})})
	cfg.Enabled = false
	p := NewPool(cfg, nil)
	defer p.Close()
	h.write("a.go", "package a\n\nfunc A() {}\n")
	h.write("a.fk", "func A() {}\n")
	ctx := context.Background()
	if syms, engine, err := p.Outline(ctx, h.ws, "a.go"); err != nil || engine != "treesitter" || len(syms) != 1 {
		t.Errorf("tree-sitter outline while disabled = %v %s %v", syms, engine, err)
	}
	if _, _, err := p.Outline(ctx, h.ws, "a.fk"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("LSP-only outline while disabled = %v", err)
	}
	if _, err := p.Definition(ctx, h.ws, Query{Path: "a.fk", Line: 1}); !errors.Is(err, ErrDisabled) {
		t.Errorf("Definition while disabled = %v", err)
	}
	if _, err := p.Diagnostics(ctx, h.ws, []string{"a.fk"}, 0); !errors.Is(err, ErrDisabled) {
		t.Errorf("Diagnostics while disabled = %v", err)
	}
	if len(p.Status()) != 0 || len(h.serverPIDs()) != 0 {
		t.Error("server spawned while disabled")
	}
}

func TestPoolOutlinePrefersRunningServer(t *testing.T) {
	h := newFakeHarness(t)
	p := NewPool(testConfig(map[string]config.LSPServer{"fake": h.server([]string{".go"}, "no-diag=1")}), nil)
	shortenTimings(p)
	defer p.Close()
	h.write("main.go", "package main\n\nfunc helper() {}\n\nfunc main() { helper() }\n")
	ctx := context.Background()
	syms, engine, err := p.Outline(ctx, h.ws, "main.go")
	if err != nil || engine != "treesitter" || len(syms) != 2 {
		t.Fatalf("cold outline = %v %s %v", syms, engine, err)
	}
	if len(p.Status()) != 0 {
		t.Fatal("outline spawned a server")
	}
	// Symbol-only queries resolve through tree-sitter in .go files.
	locs, err := p.Definition(ctx, h.ws, Query{Path: "main.go", Symbol: "helper"})
	if err != nil || len(locs) != 1 || locs[0].Line != 3 || locs[0].Column != 6 {
		t.Fatalf("Definition = %+v, %v", locs, err)
	}
	if len(h.messages("workspace/symbol")) != 0 {
		t.Error("workspace/symbol used although tree-sitter knows the declaration")
	}
	syms, engine, err = p.Outline(ctx, h.ws, "main.go")
	if err != nil || engine != "lsp" {
		t.Fatalf("warm outline = %v %s %v", syms, engine, err)
	}
}

// TestPoolRustAnalyzerFlavor runs the fake server under the name
// rust-analyzer: the safety defaults must reach the server and requests must
// wait until it reports quiescence.
func TestPoolRustAnalyzerFlavor(t *testing.T) {
	h := newFakeHarness(t)
	bin := filepath.Join(h.dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ra := filepath.Join(bin, "rust-analyzer"+exeSuffix())
	if err := os.Symlink(testExe(t), ra); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cfg := h.server([]string{".fk"}, "ra-status=1", "no-diag=1", "ask-config=1")
	cfg.Command[0] = ra
	cfg.InitOptions = map[string]any{"cargo": map[string]any{"features": "all"}}
	p := NewPool(testConfig(map[string]config.LSPServer{"rust": cfg}), nil)
	shortenTimings(p)
	defer p.Close()
	h.write("lib.fk", "func A() {}\n")
	start := time.Now()
	if _, _, err := p.Outline(context.Background(), h.ws, "lib.fk"); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 300*time.Millisecond {
		t.Errorf("request did not wait for quiescence (%s)", el)
	}
	got := fmt.Sprint(h.messages("initialize")[0].Params["initializationOptions"])
	want := "map[cargo:map[buildScripts:map[enable:false] features:all] checkOnSave:false procMacro:map[enable:false]]"
	if got != want {
		t.Errorf("initializationOptions = %s\nwant %s", got, want)
	}
	// workspace/configuration for the "rust-analyzer" section returns the
	// hardened options too (the fake asks for "fake", "fake.nested", ...).
	for _, e := range h.entries() {
		if e.Dir == "resp" && e.Method == "workspace/configuration" && !strings.Contains(string(e.Result), `"buildScripts":{"enable":false}`) {
			t.Errorf("configuration answer lacks the safety defaults: %s", e.Result)
		}
	}
}

func TestWaitQuiescent(t *testing.T) {
	in := &instance{diagWake: make(chan struct{}), exited: make(chan struct{}), started: time.Now()}
	ctx := context.Background()
	if err := in.waitQuiescent(ctx, time.Second, time.Minute); err != nil {
		t.Fatal("server without status must not wait:", err)
	}
	in.diagMu.Lock()
	in.statusSeen, in.quiescent = true, false
	in.diagMu.Unlock()
	go func() {
		time.Sleep(100 * time.Millisecond)
		in.diagMu.Lock()
		in.quiescent = true
		in.wakeLocked()
		in.diagMu.Unlock()
	}()
	start := time.Now()
	if err := in.waitQuiescent(ctx, 5*time.Second, time.Minute); err != nil || time.Since(start) < 90*time.Millisecond {
		t.Fatalf("waitQuiescent = %v after %s", err, time.Since(start))
	}
	in.diagMu.Lock()
	in.quiescent = false
	in.diagMu.Unlock()
	// Bounded by max, by ctx and by the process exiting.
	if err := in.waitQuiescent(ctx, 50*time.Millisecond, time.Minute); err != nil {
		t.Fatalf("max bound = %v", err)
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := in.waitQuiescent(cctx, time.Minute, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ctx bound = %v", err)
	}
	close(in.exited)
	if err := in.waitQuiescent(ctx, time.Minute, time.Minute); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("exit bound = %v", err)
	}
	// A server expected to report status but silent past the grace period
	// stops being waited for.
	in2 := &instance{diagWake: make(chan struct{}), exited: make(chan struct{}), expectStatus: true, started: time.Now().Add(-statusGrace)}
	if err := in2.waitQuiescent(ctx, time.Minute, time.Minute); err != nil || in2.expectStatus {
		t.Fatalf("silent status server = %v (expect %v)", err, in2.expectStatus)
	}
}

func TestWaitQuiescentProgress(t *testing.T) {
	in := &instance{diagWake: make(chan struct{}), exited: make(chan struct{}), started: time.Now()}
	ctx := context.Background()
	note := func(kind string) {
		in.handleNotification("$/progress", []byte(`{"token":"t1","value":{"kind":"`+kind+`"}}`))
	}
	in.srv = &server{pool: NewPool(testConfig(nil), nil)}
	note("begin")
	go func() {
		time.Sleep(100 * time.Millisecond)
		in.handleNotification("$/progress", []byte(`{"token":"t1","value":{"kind":"report","percentage":50}}`))
		time.Sleep(50 * time.Millisecond)
		note("end")
	}()
	start := time.Now()
	if err := in.waitQuiescent(ctx, 5*time.Second, time.Minute); err != nil || time.Since(start) < 140*time.Millisecond {
		t.Fatalf("waitQuiescent = %v after %s", err, time.Since(start))
	}
	// A progress that never ends is waited for at most progressWait after
	// its begin, once.
	note("begin")
	start = time.Now()
	if err := in.waitQuiescent(ctx, 5*time.Second, 200*time.Millisecond); err != nil || time.Since(start) < 190*time.Millisecond || time.Since(start) > 2*time.Second {
		t.Fatalf("stuck progress: %v after %s", err, time.Since(start))
	}
	start = time.Now()
	if err := in.waitQuiescent(ctx, 5*time.Second, 200*time.Millisecond); err != nil || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("stale progress waited again: %v after %s", err, time.Since(start))
	}
	// Malformed notifications are ignored.
	in.handleNotification("$/progress", []byte(`{"value":{"kind":"begin"}}`))
	in.handleNotification("$/progress", []byte(`not json`))
	if err := in.waitQuiescent(ctx, time.Second, time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestPoolWaitsForLoadingProgress(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("progress=500ms", "no-diag=1")
	h.write("a.fk", "func A() {}\n")
	start := time.Now()
	if _, _, err := p.Outline(context.Background(), h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 500*time.Millisecond {
		t.Errorf("request answered during project loading (%s)", el)
	}
	if e := h.messages("textDocument/documentSymbol"); len(e) != 1 {
		t.Fatalf("documentSymbol sent %d times", len(e))
	}

	h2 := newFakeHarness(t)
	p2 := h2.pool("progress=stuck", "no-diag=1")
	p2.t.progressWait = 300 * time.Millisecond
	h2.write("a.fk", "func A() {}\n")
	start = time.Now()
	if _, _, err := p2.Outline(context.Background(), h2.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 300*time.Millisecond || el > 5*time.Second {
		t.Errorf("stuck progress delayed the first request by %s", el)
	}
	start = time.Now()
	if _, _, err := p2.Outline(context.Background(), h2.ws, "a.fk"); err != nil || time.Since(start) > 200*time.Millisecond {
		t.Errorf("stuck progress delayed a later request: %v %s", err, time.Since(start))
	}
}

func TestPoolTypeScriptFlavorNeedsTrustedTSServer(t *testing.T) {
	h := newFakeHarness(t)
	bin := filepath.Join(h.dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	tsls := filepath.Join(bin, "typescript-language-server"+exeSuffix())
	if err := os.Symlink(testExe(t), tsls); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The workspace ships its own TypeScript: it must not be used.
	h.write("node_modules/typescript/lib/tsserver.js", "")
	h.write("a.fk", "func A() {}\n")
	cfg := h.server([]string{".fk"}, "no-diag=1")
	cfg.Command[0] = tsls
	p := NewPool(testConfig(map[string]config.LSPServer{"ts": cfg}), nil)
	shortenTimings(p)
	defer p.Close()
	_, _, err := p.Outline(context.Background(), h.ws, "a.fk")
	if err == nil || !strings.Contains(err.Error(), "tsserver.path") {
		t.Fatalf("server started without a trusted tsserver: %v", err)
	}
	if len(h.serverPIDs()) != 0 || stateOf(p) != StateFailed {
		t.Fatalf("spawned anyway: %v %s", h.serverPIDs(), stateOf(p))
	}
	// With an explicit trusted path it starts and receives it.
	trusted := filepath.Join(h.dir, "trusted", "tsserver.js")
	writeFiles(t, filepath.Dir(trusted), map[string]string{"tsserver.js": ""})
	cfg.InitOptions = map[string]any{"tsserver": map[string]any{"path": trusted}}
	p2 := NewPool(testConfig(map[string]config.LSPServer{"ts": cfg}), nil)
	shortenTimings(p2)
	defer p2.Close()
	if _, _, err := p2.Outline(context.Background(), h.ws, "a.fk"); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(h.messages("initialize")[0].Params["initializationOptions"]); got != "map[tsserver:map[path:"+trusted+" useSyntaxServer:never]]" {
		t.Errorf("initializationOptions = %s", got)
	}
}

func TestPoolMaxOpenDocuments(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("no-diag=1")
	p.t.maxOpenDocs = 2
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		name := "f" + strconv.Itoa(i) + ".fk"
		h.write(name, "func F"+strconv.Itoa(i)+"() {}\n")
		if _, _, err := p.Outline(ctx, h.ws, name); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	closes := h.messages("textDocument/didClose")
	if len(closes) != 1 || closes[0].Params["textDocument"].(map[string]any)["uri"] != PathToURI(filepath.Join(h.ws, "f1.fk")) {
		t.Fatalf("didClose = %+v", closes)
	}
	if st := p.Status(); st[0].OpenDocs != 2 {
		t.Fatalf("OpenDocs = %d", st[0].OpenDocs)
	}
	// The closed document is re-opened on demand.
	if _, _, err := p.Outline(ctx, h.ws, "f1.fk"); err != nil {
		t.Fatal(err)
	}
	if text, ok := serverText(t, p, h.ws, "f1.fk"); !ok || text != "func F1() {}\n" {
		t.Fatalf("reopened text = %q %v", text, ok)
	}
}

// TestPoolProcessTreeKill: a server that ignores shutdown and SIGTERM and has
// a child process is killed with its whole tree.
func TestPoolProcessTreeKill(t *testing.T) {
	for _, stubborn := range []bool{true, false} {
		t.Run(fmt.Sprintf("stubborn=%v", stubborn), func(t *testing.T) {
			h := newFakeHarness(t)
			childFile := filepath.Join(h.dir, "child.pid")
			opts := []string{"child=" + childFile, "no-diag=1"}
			if stubborn {
				opts = append(opts, "ignore-shutdown=1")
			}
			p := h.pool(opts...)
			h.write("a.fk", "func A() {}\n")
			if _, _, err := p.Outline(context.Background(), h.ws, "a.fk"); err != nil {
				t.Fatal(err)
			}
			var child int
			waitFor(t, 10*time.Second, "child pid", func() bool {
				b, err := os.ReadFile(childFile)
				if err != nil {
					return false
				}
				child, err = strconv.Atoi(strings.TrimSpace(string(b)))
				return err == nil && child > 0
			})
			if !proc.Alive(child) {
				t.Fatal("child not running")
			}
			start := time.Now()
			p.Close()
			if el := time.Since(start); el > 15*time.Second {
				t.Errorf("Close took %s", el)
			}
			h.assertNoLeaks(child)
		})
	}
}

func TestPoolConcurrentUse(t *testing.T) {
	h := newFakeHarness(t)
	p := h.pool("diag-delay=5ms")
	for i := 0; i < 3; i++ {
		h.write(fmt.Sprintf("f%d.fk", i), fmt.Sprintf("func F%d() {}\nfunc G%d() { F%d() }\nERROR\n", i, i, i))
	}
	h.write("x.go", "package x\n\nfunc X() {}\n")
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 1000)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := 0; it < 15; it++ {
				i := (g + it) % 3
				name := fmt.Sprintf("f%d.fk", i)
				var err error
				switch it % 6 {
				case 0:
					_, _, err = p.Outline(ctx, h.ws, name)
				case 1:
					_, err = p.Definition(ctx, h.ws, Query{Path: name, Line: 2, Symbol: fmt.Sprintf("F%d", i)})
				case 2:
					_, err = p.References(ctx, h.ws, Query{Path: name, Line: 1, Column: 6}, true)
				case 3:
					_, err = p.Diagnostics(ctx, h.ws, []string{name}, 20*time.Millisecond)
				case 4:
					p.NotifyChanged(h.ws, nil)
					p.NotifyChanged(h.ws, []string{name})
					_ = p.Status()
					p.Sweep(time.Now())
				case 5:
					_, _, err = p.Outline(ctx, h.ws, "x.go")
				}
				if err != nil {
					errs <- fmt.Errorf("goroutine %d iteration %d: %w", g, it, err)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if startsOf(h) != 1 {
		t.Errorf("%d servers started for one root", startsOf(h))
	}
	p.Close()
	h.assertNoLeaks()
}
