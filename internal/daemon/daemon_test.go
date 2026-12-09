package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// harness runs a daemon in-process against a private data dir.
type harness struct {
	t      *testing.T
	layout *paths.Layout
	cancel context.CancelFunc
	done   chan error
	logs   *bytes.Buffer
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func startDaemon(t *testing.T, opts Options) *harness {
	t.Helper()
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("AGYX_CONFIG", filepath.Join(data, "none.toml"))
	t.Setenv("HOME", t.TempDir()) // isolate global config
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	opts.Layout = l
	opts.Ready = make(chan struct{})
	if opts.LogWriter == nil {
		opts.LogWriter = &syncBuf{}
	}
	h := &harness{t: t, layout: l, cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- Run(ctx, opts) }()
	select {
	case <-opts.Ready:
	case err := <-h.done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon not ready")
	}
	t.Cleanup(h.stop)
	return h
}

func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(10 * time.Second):
		h.t.Error("daemon did not stop")
	}
}

func (h *harness) call(method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return ipc.CallOnce(ctx, h.layout.Endpoint(), method, params, out)
}

func (h *harness) hook(ev protocol.Event, in protocol.HookInput) json.RawMessage {
	h.t.Helper()
	var resp protocol.HookResponse
	if err := h.call(ev.Method(), protocol.HookRequest{Event: ev, Input: in}, &resp); err != nil {
		h.t.Fatalf("%s: %v", ev, err)
	}
	return resp.Output
}

func (h *harness) preTool(in protocol.HookInput) protocol.PreToolUseOutput {
	h.t.Helper()
	var out protocol.PreToolUseOutput
	if err := json.Unmarshal(h.hook(protocol.EventPreToolUse, in), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) tool(name string, args map[string]any) protocol.ToolCallResult {
	h.t.Helper()
	raw, _ := json.Marshal(args)
	var res protocol.ToolCallResult
	if err := h.call(protocol.MethodToolCall, protocol.ToolCallParams{Name: name, Arguments: raw, Client: "test"}, &res); err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	return res
}

func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".env.local\n"), 0o644)
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	return dir
}

func runCmd(name, cmd, conv, ws string) protocol.HookInput {
	return protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
		ToolCall: &protocol.ToolCall{ID: name, Name: "run_command", Args: map[string]any{"CommandLine": cmd, "Cwd": ws}}}
}

func TestSingleInstance(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	err := Run(context.Background(), Options{Layout: h.layout, LogWriter: &syncBuf{}})
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second daemon: %v, want ErrAlreadyRunning", err)
	}
	var p protocol.PingResult
	if err := h.call(protocol.MethodPing, nil, &p); err != nil || p.PID != os.Getpid() {
		t.Fatalf("ping after second start: %+v %v", p, err)
	}
}

func TestStatusAndShutdown(t *testing.T) {
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("HOME", t.TempDir())
	l, _ := paths.ResolveIn(data)
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		done <- Run(context.Background(), Options{Layout: l, Ready: ready, LogWriter: &syncBuf{}, IdleExit: -1})
	}()
	<-ready
	var st protocol.StatusResult
	if err := ipc.CallOnce(context.Background(), l.Endpoint(), protocol.MethodStatus, nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.PID != os.Getpid() || st.DataDir != data || st.Goroutines == 0 {
		t.Fatalf("status: %+v", st)
	}
	if err := ipc.CallOnce(context.Background(), l.Endpoint(), protocol.MethodShutdown, map[string]string{"reason": "test"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timed out")
	}
	if _, err := os.Stat(l.PIDFile); !os.IsNotExist(err) {
		t.Fatal("pid file left behind")
	}
	// The listener closes with the daemon: nothing answers on the endpoint
	// and the unix socket file is gone (a leftover socket made the next
	// start look like a stale daemon to doctor).
	cctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ipc.CallOnce(cctx, l.Endpoint(), protocol.MethodPing, nil, nil); err == nil {
		t.Fatal("the endpoint still answers after shutdown")
	}
	if l.Socket != "" {
		if _, err := os.Lstat(l.Socket); !os.IsNotExist(err) {
			t.Fatalf("socket file left behind: %v", err)
		}
	}
}

func TestIdleExit(t *testing.T) {
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("HOME", t.TempDir())
	l, _ := paths.ResolveIn(data)
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Options{Layout: l, LogWriter: &syncBuf{}, IdleExit: 150 * time.Millisecond, ReapInterval: 30 * time.Millisecond})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("idle daemon did not exit")
	}
}

func TestPreToolUsePolicy(t *testing.T) {
	ws := newRepo(t)
	h := startDaemon(t, Options{IdleExit: -1})
	conv := "c-policy"
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}})

	out := h.preTool(runCmd("t1", "git push --force origin main", conv, ws))
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("force push: %+v", out)
	}
	out = h.preTool(runCmd("t2", "ls -la", conv, ws))
	if c := sandbox.Probe(); !c.Available {
		// Dev fails open by asking where no sandbox is usable (Windows).
		if out.Decision != protocol.DecisionAsk || out.Overwrite != nil {
			t.Fatalf("ls without a usable sandbox (%s) should ask in dev: %+v", c.Detail, out)
		}
	} else {
		if out.Decision != protocol.DecisionAllow || out.Overwrite == nil {
			t.Fatalf("ls should be allowed and sandbox-wrapped in dev: %+v", out)
		}
		if cl, _ := out.Overwrite["CommandLine"].(string); !strings.Contains(cl, " sbx ") {
			t.Fatalf("overwrite does not wrap: %q", cl)
		}
	}
	out = h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws},
		ToolCall: &protocol.ToolCall{ID: "t3", Name: "view_file", Args: map[string]any{"AbsolutePath": filepath.Join(ws, ".env")}}})
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf(".env read: %+v", out)
	}
	out = h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws},
		ToolCall: &protocol.ToolCall{ID: "t4", Name: "write_file", Args: map[string]any{"Path": filepath.Join(ws, ".git", "hooks", "pre-commit"), "Content": "x"}}})
	if out.Decision != protocol.DecisionDeny {
		t.Fatalf(".git/hooks write: %+v", out)
	}
	// Audit rows are written asynchronously; the UI pages through them.
	deadline := time.Now().Add(5 * time.Second)
	for {
		res := h.tool("app_policy_audit", map[string]any{"conversation_id": conv})
		b, _ := json.Marshal(res.StructuredContent)
		if strings.Count(string(b), `"tool"`) >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit rows missing: %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestProfileHotSwitch(t *testing.T) {
	ws := newRepo(t)
	h := startDaemon(t, Options{IdleExit: -1})
	var pr protocol.ProfileResult
	if err := h.call(protocol.MethodProfileSet, protocol.ProfileParams{Workspace: ws, Profile: "ci"}, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Profile != "ci" || pr.Source != "session" {
		t.Fatalf("profile.set: %+v", pr)
	}
	if p, ok := state.Profile(h.layout.State, ws); !ok || p != "ci" {
		t.Fatalf("state mirror: %q %v", p, ok)
	}
	out := h.preTool(runCmd("t1", "git push -f", "c-ci", ws))
	if out.Decision != protocol.DecisionDeny {
		t.Fatalf("ci must deny force_ask: %+v", out)
	}
	if err := h.call(protocol.MethodProfileSet, protocol.ProfileParams{Workspace: ws, Profile: "bogus"}, &pr); err == nil {
		t.Fatal("unknown profile accepted")
	}
	if err := h.call(protocol.MethodProfileSet, protocol.ProfileParams{Workspace: ws}, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Source == "session" {
		t.Fatalf("override not cleared: %+v", pr)
	}
	if _, ok := state.Profile(h.layout.State, ws); ok {
		t.Fatal("state mirror not cleared")
	}
}

func TestEscalationLoop(t *testing.T) {
	if c := sandbox.Probe(); !c.Available {
		t.Skipf("escalation starts from a sandboxed run; no usable sandbox here: %s", c.Detail)
	}
	ws := newRepo(t)
	h := startDaemon(t, Options{IdleExit: -1})
	conv := "c-esc"
	cmd := "curl -sS https://example.com"
	first := h.preTool(runCmd("t1", cmd, conv, ws))
	if first.Decision != protocol.DecisionAllow || first.Overwrite == nil {
		t.Fatalf("first run should be sandboxed silently: %+v", first)
	}
	// The sbx runner reports a network denial for this command.
	var hash string
	{
		var res protocol.ToolCallResult
		raw, _ := json.Marshal(map[string]any{"command": cmd, "workspace": ws})
		if err := h.call(protocol.MethodToolCall, protocol.ToolCallParams{Name: "x_policy_explain", Arguments: raw}, &res); err != nil {
			t.Fatal(err)
		}
		env, _ := json.Marshal(res.StructuredContent)
		var e struct {
			Data struct {
				CommandHash string
			}
		}
		json.Unmarshal(env, &e)
		hash = e.Data.CommandHash
	}
	if hash == "" {
		t.Fatal("no command hash")
	}
	if err := h.call(protocol.MethodSandboxReport, protocol.SandboxReportParams{ConversationID: conv, Workspace: ws, CommandHash: hash, Command: cmd, ExitCode: 6, Kind: "network", Detail: "Could not resolve host: example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	second := h.preTool(runCmd("t2", cmd, conv, ws))
	if second.Decision != protocol.DecisionAsk || second.Overwrite != nil {
		t.Fatalf("retry should ask to run unsandboxed: %+v", second)
	}
	h.hook(protocol.EventPostToolUse, runCmd("t2", cmd, conv, ws))
	third := h.preTool(runCmd("t3", cmd, conv, ws))
	if third.Decision != protocol.DecisionAllow || third.Overwrite == nil {
		t.Fatalf("escalation must be one-shot: %+v", third)
	}
}

func TestCheckpointRewindThroughHooks(t *testing.T) {
	ws := newRepo(t)
	h := startDaemon(t, Options{IdleExit: -1})
	conv := "c-rewind"
	two := 2
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}})
	h.hook(protocol.EventPreInvocation, protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, InitialNumSteps: &two, LastUserInput: "edit a.txt"})
	// Gitignored file: only the pre-write capture can preserve it.
	secret := filepath.Join(ws, ".env.local")
	os.WriteFile(secret, []byte("TOKEN=1\n"), 0o600)
	// The turn-1 snapshot has the same tree as the session-start one, so
	// Shadow Git dedupes it; the conversation's turn start points at it.
	waitFor(t, func() bool {
		res := h.tool("x_checkpoint_list", map[string]any{"workspace": ws})
		return !res.IsError && strings.Contains(res.Content[0].Text, "session start")
	})
	h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws},
		ToolCall: &protocol.ToolCall{ID: "w1", Name: "write_file", Args: map[string]any{"Path": secret, "Content": "TOKEN=2\n"}}})
	time.Sleep(100 * time.Millisecond) // async blob attachment
	os.WriteFile(secret, []byte("TOKEN=2\n"), 0o600)
	os.WriteFile(filepath.Join(ws, "a.txt"), []byte("two\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "new.txt"), []byte("new\n"), 0o644)

	// No checkpoint id: rewind to the start of the current turn.
	rw := h.tool("x_rewind", map[string]any{"workspace": ws})
	if rw.IsError {
		t.Fatalf("rewind: %s", rw.Content[0].Text)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "a.txt")); string(got) != "one\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("new.txt not removed")
	}
	if got, _ := os.ReadFile(secret); string(got) != "TOKEN=1\n" {
		t.Fatalf("ignored file not restored losslessly: %q", got)
	}
	if !strings.Contains(rw.Content[0].Text, "Undo with x_rewind") {
		t.Fatalf("rewind result lacks undo hint: %s", rw.Content[0].Text)
	}
	// The undo id (safety checkpoint) restores the pre-rewind state exactly.
	var card struct {
		Data rewindCard `json:"data"`
	}
	b, _ := json.Marshal(rw.StructuredContent)
	json.Unmarshal(b, &card)
	if card.Data.SafetyID == "" {
		t.Fatalf("no safety checkpoint: %s", b)
	}
	undo := h.tool("x_rewind", map[string]any{"workspace": ws, "checkpoint_id": card.Data.SafetyID[:10]})
	if undo.IsError {
		t.Fatalf("undo: %s", undo.Content[0].Text)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "a.txt")); string(got) != "two\n" {
		t.Fatalf("undo: a.txt = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "new.txt")); string(got) != "new\n" {
		t.Fatalf("undo: new.txt = %q", got)
	}
	if got, _ := os.ReadFile(secret); string(got) != "TOKEN=2\n" {
		t.Fatalf("undo: ignored file = %q", got)
	}
}

func TestPatchApplyTool(t *testing.T) {
	ws := newRepo(t)
	h := startDaemon(t, Options{IdleExit: -1})
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: "c-patch", WorkspacePaths: []string{ws}})
	patch := "*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+uno\n*** Add File: b.txt\n+bee\n*** End Patch\n"
	res := h.tool("x_patch_apply", map[string]any{"workspace": ws, "patch": patch})
	if res.IsError {
		t.Fatalf("patch: %s", res.Content[0].Text)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "a.txt")); string(got) != "uno\n" {
		t.Fatalf("a.txt = %q", got)
	}
	escape := "*** Begin Patch\n*** Add File: ../escape.txt\n+x\n*** End Patch\n"
	res = h.tool("x_patch_apply", map[string]any{"workspace": ws, "patch": escape})
	if !res.IsError {
		t.Fatalf("traversal accepted: %s", res.Content[0].Text)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ws), "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("file written outside the workspace")
	}
	bad := "*** Begin Patch\n*** Update File: a.txt\n@@\n-does not exist\n+x\n*** End Patch\n"
	res = h.tool("x_patch_apply", map[string]any{"workspace": ws, "patch": bad})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "nothing was written") {
		t.Fatalf("bad hunk: %+v", res)
	}
}

func TestUIStatePersistence(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	res := h.tool("app_ui_state", map[string]any{"key": "sidepanel:tab", "value": map[string]any{"tab": "xray"}})
	if res.IsError {
		t.Fatal(res.Content[0].Text)
	}
	res = h.tool("app_ui_state", map[string]any{"key": "sidepanel:tab"})
	b, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(b), `"tab":"xray"`) {
		t.Fatalf("ui state not persisted: %s", b)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestDamagedDatabaseIsQuarantinedAtStart(t *testing.T) {
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("AGYX_CONFIG", filepath.Join(data, "none.toml"))
	t.Setenv("HOME", t.TempDir())
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	junk := bytes.Repeat([]byte("not a database "), 5000)
	if err := os.WriteFile(l.DB, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- Run(ctx, Options{Layout: l, Ready: ready, LogWriter: &syncBuf{}, IdleExit: -1}) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon did not start over a damaged database: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon not ready")
	}
	defer func() {
		cancel()
		<-done
	}()
	var st protocol.StatusResult
	if err := ipc.CallOnce(context.Background(), l.Endpoint(), protocol.MethodStatus, nil, &st); err != nil {
		t.Fatal(err)
	}
	moved := store.Quarantined(l.DB)
	if len(moved) != 1 {
		t.Fatalf("quarantined files: %v", moved)
	}
	if b, err := os.ReadFile(moved[0]); err != nil || !bytes.Equal(b, junk) {
		t.Fatalf("the damaged bytes were not kept: %v", err)
	}
	if err := store.CheckHeader(l.DB); err != nil {
		t.Fatalf("new database: %v", err)
	}
	alerts, _ := state.Alerts(l.State, 10)
	if len(alerts) == 0 || !strings.Contains(alerts[len(alerts)-1].Message, moved[0]) {
		t.Fatalf("no alert naming the quarantined file: %+v", alerts)
	}
}

// Damage past the schema passes the open and surfaces on the first read of
// the table. That start fails, but it moves the file aside so the next one
// gets an empty database (before this, every start failed the same way).
func TestDatabaseDamagedPastItsSchemaIsQuarantined(t *testing.T) {
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("AGYX_CONFIG", filepath.Join(data, "none.toml"))
	t.Setenv("HOME", t.TempDir())
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, l.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 50; i++ {
			if _, err := tx.Exec(`INSERT INTO workspaces(root, active_profile, created_at, updated_at) VALUES(?,?,?,?)`,
				fmt.Sprintf("/w/%03d/%s", i, strings.Repeat("x", 60)), "strict", 1, 1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var root, pageSize int64
	if err := st.DB().QueryRow(`SELECT rootpage FROM sqlite_master WHERE type='table' AND name='workspaces'`).Scan(&root); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if root <= 1 {
		t.Fatalf("workspaces root page %d", root)
	}
	f, err := os.OpenFile(l.DB, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xA5}, int(pageSize)), (root-1)*pageSize); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := store.CheckHeader(l.DB); err != nil {
		t.Fatalf("the header was damaged too: %v", err)
	}

	start := func() (ready bool, stop func(), err error) {
		ctx, cancel := context.WithCancel(context.Background())
		readyCh := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- Run(ctx, Options{Layout: l, Ready: readyCh, LogWriter: &syncBuf{}, IdleExit: -1}) }()
		select {
		case <-readyCh:
			return true, func() { cancel(); <-done }, nil
		case err := <-done:
			cancel()
			return false, func() {}, err
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("daemon neither ready nor failed")
		}
		return false, nil, nil
	}
	ready, stop, err := start()
	if !ready {
		if !store.IsCorrupt(err) {
			t.Fatalf("first start failed for another reason: %v", err)
		}
		if ready, stop, err = start(); !ready {
			t.Fatalf("the second start failed too: %v", err)
		}
	}
	defer stop()
	if moved := store.Quarantined(l.DB); len(moved) != 1 {
		t.Fatalf("quarantined files: %v", moved)
	}
	var stat protocol.StatusResult
	if err := ipc.CallOnce(context.Background(), l.Endpoint(), protocol.MethodStatus, nil, &stat); err != nil {
		t.Fatal(err)
	}
	alerts, _ := state.Alerts(l.State, 10)
	if len(alerts) == 0 || !strings.Contains(alerts[len(alerts)-1].Message, "the database was damaged") {
		t.Fatalf("no alert: %+v", alerts)
	}
}

// Regression test: a ClassWrite PreToolUse with an in-flight turn checkpoint
// must wait for turnCkpt at most once (not once inside capturePreWrite and
// again in onPreToolUse, which doubled the wait past PreToolUse's budget).
func TestPreToolUseWriteWaitsForTurnCheckpointAtMostOnce(t *testing.T) {
	g, err := vcs.FindGit()
	if err != nil {
		t.Skip("git not installed")
	}
	ws := newRepo(t)
	target := filepath.Join(ws, "README.md")
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("AGYX_CONFIG", filepath.Join(data, "none.toml"))
	t.Setenv("HOME", t.TempDir())
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), l.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const wait = 250 * time.Millisecond
	d := &Daemon{
		layout:         l,
		log:            slog.New(slog.DiscardHandler),
		store:          st,
		cfgs:           config.NewCache(),
		convs:          newRegistry(),
		checkpointWait: wait,
		sub: subsystems{
			git:           g,
			engines:       map[string]*policy.Engine{},
			shadows:       map[string]*vcs.Shadow{},
			shadowBackoff: map[string]time.Time{},
		},
	}
	d.profiles = newProfiles(d)
	// Open the shadow repo once before timing so git init is not in the bound.
	if d.shadow(context.Background(), ws) == nil {
		t.Fatal("shadow unavailable")
	}
	in := &protocol.HookInput{
		ConversationID: "c-wait-once",
		WorkspacePaths: []string{ws},
		Cwd:            ws,
		ToolCall: &protocol.ToolCall{
			ID:   "t-write",
			Name: "replace_file_content",
			Args: map[string]any{"TargetFile": target},
		},
	}
	c, _ := d.convs.observe(in, protocol.EventPreToolUse, ws)
	blocked := make(chan struct{})
	defer close(blocked)
	d.convs.update(c.ID, func(cv *conversation) { cv.turnCkpt = blocked })

	start := time.Now()
	d.onPreToolUse(context.Background(), in, c, ws)
	took := time.Since(start)
	if took < wait-30*time.Millisecond {
		t.Fatalf("did not wait for the in-flight checkpoint: %v (want ~%v)", took, wait)
	}
	if took >= wait*2-50*time.Millisecond {
		t.Fatalf("waited %v for an in-flight checkpoint (bound ~%v; double wait?)", took, wait)
	}
}
