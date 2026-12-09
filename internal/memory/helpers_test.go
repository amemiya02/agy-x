package memory

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/transcript"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// absPath makes a slash path absolute on this platform: /work/proj stays as
// it is on POSIX and is C:\work\proj on Windows, where a path without a drive
// is not absolute.
func absPath(p string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(p)
	}
	return p
}

// --- transcript fixtures --------------------------------------------------------

type stepBuilder struct {
	steps []transcript.Step
	t0    time.Time
}

func newSteps() *stepBuilder {
	return &stepBuilder{t0: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
}

func (b *stepBuilder) add(st transcript.Step) int {
	st.Index = len(b.steps)
	st.CreatedAt = b.t0.Add(time.Duration(st.Index) * time.Second)
	if st.Status == "" {
		st.Status = "DONE"
	}
	b.steps = append(b.steps, st)
	return st.Index
}

func (b *stepBuilder) user(text string) int {
	return b.add(transcript.Step{Source: transcript.SourceUser, Type: transcript.TypeUserInput,
		Content: "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-01T19:00:00+09:00.\n</ADDITIONAL_METADATA>"})
}

type out struct {
	content, status, err string
}

// call adds a PLANNER_RESPONSE with one tool call and its GENERIC output.
func (b *stepBuilder) call(name string, args map[string]any, o out) {
	b.add(transcript.Step{Source: transcript.SourceModel, Type: transcript.TypePlannerResponse,
		ToolCalls: []transcript.ToolCall{{Name: name, Args: args}}})
	b.add(transcript.Step{Source: transcript.SourceModel, Type: transcript.TypeGeneric, Content: o.content, Status: o.status, Error: o.err})
}

func cmdResult(code int, output string) out {
	c := "Created At: 2026-12-01T19:00:00+09:00\nCompleted At: 2026-12-01T19:00:01+09:00\n" +
		fmt.Sprintf("Command exited with code %d.\n\n", code)
	if output == "" {
		c += "No output from the command."
	} else {
		c += "Command output:\n" + output
	}
	return out{content: c}
}

func okResult() out {
	return out{content: "Created At: 2026-12-01T19:00:00+09:00\nCompleted At: 2026-12-01T19:00:01+09:00\nThe edit was applied."}
}

func (b *stepBuilder) run(cmd string, code int, output string) {
	b.call("run_command", map[string]any{"CommandLine": cmd, "WaitMsBeforeAsync": 5000, "toolSummary": "run"}, cmdResult(code, output))
}

func (b *stepBuilder) edit(path, target, replacement string) {
	b.call("edit_file", map[string]any{"Path": path, "Target": target, "Replacement": replacement}, okResult())
}

// --- service fixtures -----------------------------------------------------------

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t     testing.TB
	st    *store.Store
	svc   *Service
	clock *fakeClock
	cfg   config.MemoryConfig
	ctx   context.Context
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEnv(t testing.TB, git *vcs.Git) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mem.db"), store.Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clock := &fakeClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	svc := New(st, git, quietLogger())
	svc.SetClock(clock.Now)
	cfg := config.Defaults().Memory
	cfg.Enabled = true
	return &env{t: t, st: st, svc: svc, clock: clock, cfg: cfg, ctx: ctx}
}

func (e *env) stage(cands ...Candidate) int {
	e.t.Helper()
	n, err := e.svc.Stage(e.ctx, cands)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) govern(ws string) GovernReport {
	e.t.Helper()
	rep, err := e.svc.Govern(e.ctx, e.cfg, ws)
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func (e *env) list(ws string) []Memory {
	e.t.Helper()
	ms, err := e.svc.List(e.ctx, ws, "all", "", 0, 500)
	if err != nil {
		e.t.Fatal(err)
	}
	return ms
}

func (e *env) get(id int64) Memory {
	e.t.Helper()
	r, err := getMemory(e.ctx, e.st.DB(), id)
	if err != nil {
		e.t.Fatalf("get #%d: %v", id, err)
	}
	return r.Memory
}

func (e *env) auditActions(id int64) []string {
	e.t.Helper()
	entries, err := e.svc.Audit(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, a := range entries {
		out = append(out, a.Action)
	}
	return out
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.DB().QueryRowContext(e.ctx, query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// remember stores content as an active memory through the governed path.
func (e *env) remember(ws string, kind Kind, content, scope string) Memory {
	e.t.Helper()
	m, err := e.svc.Remember(e.ctx, e.cfg, ws, kind, content, scope)
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

// promote stages one candidate and governs it into a memory.
func (e *env) promote(c Candidate) Memory {
	e.t.Helper()
	if e.stage(c) != 1 {
		e.t.Fatalf("candidate not staged: %+v", c)
	}
	e.govern(c.Workspace)
	for _, m := range e.list(c.Workspace) {
		if m.Content == Sanitize(c.Content, MaxContentBytes) {
			return m
		}
	}
	e.t.Fatalf("candidate not promoted: %+v", c)
	return Memory{}
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
