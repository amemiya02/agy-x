package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// gateWorkspace is a repo whose trusted agy-x.toml defines one cheap,
// portable-enough gate check: no changed .txt file may contain "BAD".
func gateWorkspace(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the test gate check is a POSIX shell command")
	}
	ws := newRepo(t)
	cfg := `version = 1
profile = "dev"

[gate]
enabled = true
max_attempts = 3

[[gate.checks]]
name = "no-bad"
match = ["**/*.txt"]
command = "! grep -Hn BAD {files}"
timeout = "20s"
`
	path := filepath.Join(ws, "agy-x.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.TrustFile(path); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ws, "add", "agy-x.toml")
	gitIn(t, ws, "commit", "-q", "-m", "config")
	return ws
}

func stopOut(t *testing.T, raw json.RawMessage) protocol.StopOutput {
	t.Helper()
	var o protocol.StopOutput
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func turn(conv, ws string, steps int, input string) protocol.HookInput {
	n := steps
	zero := 0
	return protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws, InitialNumSteps: &n, InvocationNum: &zero, LastUserInput: input}
}

// agentWrite writes a file the way the host does: PreToolUse first (which
// lets the turn-start checkpoint finish before anything changes), then the
// write.
func (h *harness) agentWrite(conv, ws, path, content string) {
	h.t.Helper()
	o := h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
		ToolCall: &protocol.ToolCall{ID: "w", Name: "write_to_file", Args: map[string]any{"TargetFile": path, "CodeContent": content}}})
	if o.Decision == protocol.DecisionDeny {
		h.t.Fatalf("write %s denied: %+v", path, o)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func write(h *harness, conv, ws, file string) protocol.PreToolUseOutput {
	return h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
		ToolCall: &protocol.ToolCall{ID: "w", Name: "write_to_file", Args: map[string]any{"TargetFile": file, "CodeContent": "x"}}})
}

func stopIn(conv, ws, reason string) protocol.HookInput {
	return protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws, TerminationReason: reason}
}

// The Stop gate runs the checks affected by the turn's changes, sends the
// agent back on failure, opens the circuit on a repeated failure with one
// BLOCKER REPORT, then lets the agent stop; a new turn closes the circuit.
func TestPhase3StopGateCircuitBreaker(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := gateWorkspace(t)
	conv := "gate-conv"
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws})

	// A turn that changes nothing: the gate does not run.
	h.hook(protocol.EventPreInvocation, turn(conv, ws, 0, "look around"))
	if o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL"))); o.Decision != "" {
		t.Fatalf("gate blocked a turn without changes: %+v", o)
	}

	// A file that was already dirty before the turn is not this turn's change.
	os.WriteFile(filepath.Join(ws, "old.txt"), []byte("BAD from before\n"), 0o644)
	h.hook(protocol.EventPreInvocation, turn(conv, ws, 10, "write notes"))
	h.agentWrite(conv, ws, filepath.Join(ws, "notes.txt"), "fine\nBAD line\n")
	o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL")))
	if o.Decision != protocol.DecisionContinue || !strings.Contains(o.Reason, "notes.txt:2") {
		t.Fatalf("failing gate did not send the agent back with file:line: %+v", o)
	}
	if strings.Contains(o.Reason, "old.txt") {
		t.Fatalf("gate scoped to changes from before the turn: %s", o.Reason)
	}
	// Other termination reasons never run the gate.
	if o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "ERROR"))); o.Decision != "" {
		t.Fatalf("gate ran for terminationReason ERROR: %+v", o)
	}
	// Same failure again: one final BLOCKER REPORT, then the stop is allowed.
	o = stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL")))
	if o.Decision != protocol.DecisionContinue || !strings.Contains(o.Reason, "BLOCKER REPORT") {
		t.Fatalf("repeated failure did not produce a blocker report: %+v", o)
	}
	if o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL"))); o.Decision != "" {
		t.Fatalf("released circuit still blocks: %+v", o)
	}
	hist := structured(t, h.toolAs("app", "app_gate_history", map[string]any{"workspace": ws, "conversation_id": conv}))
	if hist["circuit"] != "released" {
		t.Fatalf("circuit after blocker: %v", hist["circuit"])
	}

	// A new user turn closes the circuit; the fixed file passes.
	h.hook(protocol.EventPreInvocation, turn(conv, ws, 20, "fix it"))
	waitUntil(t, 5e9, "circuit reset", func() bool {
		return structured(t, h.toolAs("app", "app_gate_history", map[string]any{"workspace": ws, "conversation_id": conv}))["circuit"] == "closed"
	})
	h.agentWrite(conv, ws, filepath.Join(ws, "notes.txt"), "fine\n")
	if o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL"))); o.Decision != "" {
		t.Fatalf("passing gate blocked the stop: %+v", o)
	}
	hist = structured(t, h.toolAs("app", "app_gate_history", map[string]any{"workspace": ws, "conversation_id": conv}))
	runs := hist["runs"].([]any)
	if len(runs) < 3 || runs[0].(map[string]any)["status"] != "pass" {
		t.Fatalf("gate history: %v", runs)
	}

	// x_gate_run on demand, over every check.
	res := h.tool("x_gate_run", map[string]any{"workspace": ws, "all": true})
	if res.IsError || !strings.Contains(resultText(res), "Quality gate: fail") || !strings.Contains(resultText(res), "old.txt:1") {
		t.Fatalf("x_gate_run all: %s", resultText(res))
	}

	// The readonly profile has gate = false.
	h.tool("x_profile", map[string]any{"workspace": ws, "set": "readonly"})
	h.hook(protocol.EventPreInvocation, turn(conv, ws, 30, "again"))
	// File tools are denied under readonly; the file changes anyway (say
	// the user edits it), and the gate still stays off.
	if o := write(h, conv, ws, filepath.Join(ws, "notes.txt")); o.Decision != protocol.DecisionDeny {
		t.Fatalf("readonly allowed a file write: %+v", o)
	}
	os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("BAD\n"), 0o644)
	if o := stopOut(t, h.hook(protocol.EventStop, stopIn(conv, ws, "NO_TOOL_CALL"))); o.Decision != "" {
		t.Fatalf("gate ran under a profile with gate = false: %+v", o)
	}
}

// A worker subagent creates a worktree, is bound to it (its MCP call is
// attributed through its own PreToolUse announcement, even while another
// conversation is more recently active), verifies its change and cannot
// merge it itself; the parent merges and the binding is released.
func TestPhase3WorktreeWorkerFlow(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := gateWorkspace(t)
	parent, worker := "parent-conv", "worker-conv"
	for _, c := range []string{worker, parent} {
		h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: c, WorkspacePaths: []string{ws}, Cwd: ws})
	}
	announce := func(conv, tool string, args map[string]any) {
		raw, _ := json.Marshal(args)
		h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
			ToolCall: &protocol.ToolCall{ID: tool, Name: "mcp_tool", Args: map[string]any{"ServerName": "agy-x_core", "ToolName": tool, "Arguments": string(raw)}}})
	}
	create := map[string]any{"name": "feat-a", "task": "add notes", "workspace": ws}
	announce(worker, "x_worktree_create", create)
	// The parent is now the most recently active conversation.
	h.hook(protocol.EventPreInvocation, turn(parent, ws, 0, "orchestrate"))
	res := h.toolAs("model", "x_worktree_create", create)
	if res.IsError {
		t.Fatal(resultText(res))
	}
	data := structured(t, res)
	wt := data["worktree"].(map[string]any)
	path := wt["Path"].(string)
	if data["bound"] != true || !strings.HasPrefix(path, filepath.Join(ws, ".agy-x", "worktrees")) {
		t.Fatalf("create: %v", data)
	}
	// The worker, not the parent, is bound: its writes to the parent
	// workspace now need approval; the parent's do not.
	write := func(conv, file string) protocol.PreToolUseOutput {
		return h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
			ToolCall: &protocol.ToolCall{ID: "w", Name: "write_to_file", Args: map[string]any{"TargetFile": file, "CodeContent": "x"}}})
	}
	if o := write(worker, filepath.Join(ws, "a.txt")); o.Decision != protocol.DecisionAsk && o.Decision != protocol.DecisionForceAsk {
		t.Fatalf("bound worker writing to the parent workspace: %+v", o)
	}
	if o := write(worker, filepath.Join(path, "notes.txt")); o.Decision == protocol.DecisionAsk || o.Decision == protocol.DecisionDeny {
		t.Fatalf("bound worker writing inside its worktree: %+v", o)
	}
	if o := write(parent, filepath.Join(ws, "a.txt")); o.Decision == protocol.DecisionAsk || o.Decision == protocol.DecisionDeny {
		t.Fatalf("parent was bound to the worker's worktree: %+v", o)
	}

	os.WriteFile(filepath.Join(path, "notes.txt"), []byte("good notes\n"), 0o644)
	list := resultText(h.tool("x_worktree_list", map[string]any{"workspace": ws}))
	if !strings.Contains(list, "feat-a") || !strings.Contains(list, "1 uncommitted") {
		t.Fatalf("list: %s", list)
	}
	diff := resultText(h.tool("x_worktree_diff", map[string]any{"workspace": ws, "name": "feat-a"}))
	if !strings.Contains(diff, "+good notes") {
		t.Fatalf("diff: %s", diff)
	}
	verify := map[string]any{"workspace": ws, "name": "feat-a"}
	announce(worker, "x_worktree_verify", verify)
	res = h.toolAs("model", "x_worktree_verify", verify)
	if res.IsError || !strings.Contains(resultText(res), "pass") {
		t.Fatalf("verify: %s", resultText(res))
	}
	merge := map[string]any{"workspace": ws, "name": "feat-a"}
	announce(worker, "x_worktree_merge", merge)
	if r := h.toolAs("model", "x_worktree_merge", merge); !r.IsError || !strings.Contains(resultText(r), "cannot merge its own") {
		t.Fatalf("worker merged its own worktree: %s", resultText(r))
	}
	announce(parent, "x_worktree_merge", merge)
	res = h.toolAs("model", "x_worktree_merge", merge)
	if res.IsError {
		t.Fatalf("parent merge: %s", resultText(res))
	}
	if b, err := os.ReadFile(filepath.Join(ws, "notes.txt")); err != nil || string(b) != "good notes\n" {
		t.Fatalf("merged file in the workspace: %q %v", b, err)
	}
	if !strings.Contains(resultText(res), "checkpoint") {
		t.Fatalf("merge did not report its safety checkpoint: %s", resultText(res))
	}
	// The worker's binding is released.
	if o := write(worker, filepath.Join(ws, "a.txt")); o.Decision == protocol.DecisionAsk || o.Decision == protocol.DecisionForceAsk {
		t.Fatalf("worker still bound after the merge: %+v", o)
	}
	// Work added after the merge blocks the merged cleanup, and a forced
	// cleanup of the merged worktree still archives it.
	os.WriteFile(filepath.Join(path, "after.txt"), []byte("written after the merge\n"), 0o644)
	if r := h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "all_merged": true}); !r.IsError || !strings.Contains(resultText(r), "uncommitted") {
		t.Fatalf("merged cleanup removed new work: %s", resultText(r))
	}
	res = h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "name": "feat-a", "force": true})
	if res.IsError || !strings.Contains(resultText(res), "archived") {
		t.Fatalf("forced cleanup of a merged worktree with new work: %s", resultText(res))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("worktree dir still present: %v", err)
	}
	if r := h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "all_merged": true}); r.IsError || !strings.Contains(resultText(r), "No merged worktrees") {
		t.Fatalf("cleanup: %s", resultText(r))
	}

	// Forced cleanup of unmerged work snapshots it first.
	h.tool("x_worktree_create", map[string]any{"workspace": ws, "name": "scratch", "bind": false})
	sp := filepath.Join(ws, ".agy-x", "worktrees", "scratch")
	os.WriteFile(filepath.Join(sp, "draft.txt"), []byte("unmerged draft\n"), 0o644)
	if r := h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "name": "scratch"}); !r.IsError {
		t.Fatalf("unmerged worktree removed without force: %s", resultText(r))
	}
	res = h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "name": "scratch", "force": true})
	if res.IsError {
		t.Fatal(resultText(res))
	}
	arch, _ := structured(t, res)["archive"].(map[string]any)
	id, _ := arch["id"].(string)
	if id == "" || !strings.Contains(resultText(res), "archived") {
		t.Fatalf("forced cleanup without an archive: %s", resultText(res))
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("forced cleanup left the directory: %v", err)
	}
	// The archive recreates the worktree exactly: branch tip and files.
	res = h.tool("x_worktree_create", map[string]any{"workspace": ws, "restore": id, "bind": false})
	if res.IsError || !strings.Contains(resultText(res), "Restored worktree scratch") {
		t.Fatalf("restore: %s", resultText(res))
	}
	if b, err := os.ReadFile(filepath.Join(sp, "draft.txt")); err != nil || string(b) != "unmerged draft\n" {
		t.Fatalf("restore did not bring the draft back: %q %v", b, err)
	}
	if list := resultText(h.tool("x_worktree_list", map[string]any{"workspace": ws})); !strings.Contains(list, "scratch") || !strings.Contains(list, "1 uncommitted") {
		t.Fatalf("restored worktree: %s", list)
	}
	if r := h.tool("x_worktree_create", map[string]any{"workspace": ws, "restore": "0123456789"}); !r.IsError {
		t.Fatalf("restore from an unknown archive: %s", resultText(r))
	}
}

// A forced cleanup of a worktree whose directory is already gone still pins
// the branch's commits before deleting the branch; the pin expires on its
// own clock.
func TestPhase3ForcedCleanupPinsCommits(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := gateWorkspace(t)
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: "c", WorkspacePaths: []string{ws}, Cwd: ws})
	cr := h.tool("x_worktree_create", map[string]any{"workspace": ws, "name": "lost", "bind": false})
	if cr.IsError {
		t.Fatal(resultText(cr))
	}
	branch, _ := structured(t, cr)["worktree"].(map[string]any)["Branch"].(string)
	sp := filepath.Join(ws, ".agy-x", "worktrees", "lost")
	os.WriteFile(filepath.Join(sp, "work.txt"), []byte("committed work\n"), 0o644)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(sp, "add", "work.txt")
	git(sp, "commit", "-q", "-m", "work")
	tip := git(sp, "rev-parse", "HEAD")
	if err := os.RemoveAll(sp); err != nil {
		t.Fatal(err)
	}
	res := h.tool("x_worktree_cleanup", map[string]any{"workspace": ws, "name": "lost", "force": true})
	if res.IsError {
		t.Fatal(resultText(res))
	}
	pinned, _ := structured(t, res)["pinned"].(map[string]any)
	ref, _ := pinned["ref"].(string)
	if pinned["tip"] != tip || !strings.HasPrefix(ref, worktreeArchiveRef) || !strings.Contains(resultText(res), "kept as") {
		t.Fatalf("forced cleanup of a missing directory did not pin %s: %s %v", tip, resultText(res), pinned)
	}
	if got := git(ws, "rev-parse", ref); got != tip {
		t.Fatalf("pin %s = %s, want %s", ref, got, tip)
	}
	if out, err := exec.Command("git", "-C", ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).CombinedOutput(); branch == "" || err == nil {
		t.Fatalf("branch survived the forced cleanup: %s", out)
	}

	g, err := vcs.FindGit()
	if err != nil {
		t.Skip(err)
	}
	d := &Daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), sub: subsystems{git: g}}
	ctx := context.Background()
	if err := d.pruneWorktreeArchiveRefs(ctx, ws, time.Now().Add(vcs.ArchiveRetention)); err != nil {
		t.Fatal(err)
	}
	if got := git(ws, "for-each-ref", "--format=%(refname)", ref); got != ref {
		t.Fatalf("pin dropped before its archive expired: %q", got)
	}
	if err := d.pruneWorktreeArchiveRefs(ctx, ws, time.Now().Add(worktreePinRetention+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := git(ws, "for-each-ref", "--format=%(refname)", ref); got != "" {
		t.Fatalf("expired pin kept: %q", got)
	}
}
