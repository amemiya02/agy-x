package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/daemon"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
)

// isolate points agy-x at a private data directory and home, so no test
// touches the user's installation.
func isolate(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "data")
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv(paths.EnvPluginData, "")
	t.Setenv(paths.EnvPluginRoot, "")
	t.Setenv("AGYX_CONFIG", filepath.Join(root, "none.toml"))
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "home", ".config"))
	return data
}

func find(t *testing.T, r *Report, id string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", id, r.Checks)
	return Check{}
}

func run(t *testing.T, o Options) *Report {
	t.Helper()
	o.NoSpawn = true
	o.PluginRootSet = true
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return Run(ctx, o)
}

// Without --fix doctor creates nothing: not the data directory, not the
// run, log or state directories under it.
func TestCheckOnlyCreatesNothing(t *testing.T) {
	data := isolate(t)
	r := run(t, Options{})
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("doctor created %s (%v)", data, err)
	}
	if c := find(t, r, "datadir"); c.Status != Warn || !strings.Contains(c.Detail, "does not exist yet") {
		t.Fatalf("datadir: %+v", c)
	}
	for _, id := range []string{"runfiles", "daemon", "ipc", "store", "worktrees", "alerts"} {
		if c := find(t, r, id); c.Status != Skip {
			t.Errorf("%s: %+v, want skip without a data directory", id, c)
		}
	}
	if c := find(t, r, "plugin"); c.Status != Warn {
		t.Errorf("plugin outside an install: %+v", c)
	}
	if r.Failed() && find(t, r, "git").Status != Fail && find(t, r, "sandbox").Status != Fail {
		t.Fatalf("unexpected failure: %+v", r.Checks)
	}
}

func TestFixCreatesPrivateDataDir(t *testing.T) {
	data := isolate(t)
	r := run(t, Options{Fix: true})
	c := find(t, r, "datadir")
	if c.Status != OK || !strings.Contains(c.Fixed, "created") {
		t.Fatalf("datadir after fix: %+v", c)
	}
	fi, err := os.Stat(data)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %o, want 0700", fi.Mode().Perm())
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(data, 0o755); err != nil {
			t.Fatal(err)
		}
		if c := find(t, run(t, Options{}), "datadir"); c.Status != Warn || !strings.Contains(c.Detail, "0755") {
			t.Fatalf("open data dir: %+v", c)
		}
		c := find(t, run(t, Options{Fix: true}), "datadir")
		if c.Status != OK || !strings.Contains(c.Fixed, "chmod 0700") {
			t.Fatalf("chmod fix: %+v", c)
		}
	}
}

// deadPID returns the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestStaleRunFilesAreFoundAndRemoved(t *testing.T) {
	data := isolate(t)
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.PIDFile, []byte(fmt.Sprint(deadPID(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := find(t, run(t, Options{}), "runfiles")
	if c.Status != Warn || !strings.Contains(c.Detail, l.PIDFile) {
		t.Fatalf("stale pid: %+v", c)
	}
	if _, err := os.Stat(l.PIDFile); err != nil {
		t.Fatalf("check-only run removed the pid file: %v", err)
	}
	c = find(t, run(t, Options{Fix: true}), "runfiles")
	if c.Status != OK || !strings.Contains(c.Fixed, l.PIDFile) {
		t.Fatalf("after fix: %+v", c)
	}
	if _, err := os.Stat(l.PIDFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pid file still there: %v", err)
	}
}

func writePlugin(t *testing.T, root string, hooks string) {
	t.Helper()
	for _, d := range []string{".antigravity-plugin", "bin"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		".antigravity-plugin/plugin.json": `{"name":"agy-x","version":"` + strings.TrimPrefix(buildinfo.Version, "v") + `"}`,
		"hooks.json":                      hooks,
		"mcp_config.json":                 `{"mcpServers":{"core":{"command":"./bin/agy-x","args":["mcp-server"]}}}`,
		"bin/agy-x" + exeSuffix():         "binary",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func goodHooks() string {
	ev := map[string]any{}
	for _, e := range hookEvents {
		cmd := map[string]any{"type": "command", "command": `"bin/agy-x" hook ` + e}
		if e == "PreToolUse" || e == "PostToolUse" {
			ev[e] = []any{map[string]any{"matcher": "*", "hooks": []any{cmd}}}
		} else {
			ev[e] = []any{cmd}
		}
	}
	b, _ := json.Marshal(map[string]any{"agy-x": ev})
	return string(b)
}

func TestPluginLayout(t *testing.T) {
	isolate(t)
	root := t.TempDir()
	writePlugin(t, root, goodHooks())
	exe := filepath.Join(root, "bin", "agy-x"+exeSuffix())
	if c := find(t, run(t, Options{PluginRoot: root, Exe: exe}), "plugin"); c.Status != OK {
		t.Fatalf("good layout: %+v", c)
	}
	// A plugin whose Stop hook runs something else.
	bad := strings.Replace(goodHooks(), `\"bin/agy-x\" hook Stop`, `other-tool hook Stop`, 1)
	writePlugin(t, root, bad)
	c := find(t, run(t, Options{PluginRoot: root, Exe: exe}), "plugin")
	if c.Status != Fail || !strings.Contains(c.Detail, "hook Stop") {
		t.Fatalf("bad Stop hook: %+v", c)
	}
	// A different binary than the plugin's.
	writePlugin(t, root, goodHooks())
	other, _ := os.Executable()
	if c := find(t, run(t, Options{PluginRoot: root, Exe: other}), "plugin"); c.Status != Warn || !strings.Contains(c.Detail, "not the binary") {
		t.Fatalf("other binary: %+v", c)
	}
}

func TestHookCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd, ev string
		ok      bool
	}{
		{`"bin/agy-x" hook Stop`, "Stop", true},
		{`./bin/agy-x hook Stop`, "Stop", true},
		{`"C:\plugins\agy-x\bin\agy-x.exe" hook Stop`, "Stop", runtime.GOOS == "windows"},
		{`/opt/agy-x/bin/agy-x hook PreToolUse`, "PreToolUse", true},
		{`bin/agy-x hook Stop`, "PreToolUse", false},
		{`bin/agy-x-evil hook Stop`, "Stop", false},
		{`bin/agy-x`, "Stop", false},
	} {
		if got := hookCommand(tc.cmd, tc.ev); got != tc.ok {
			t.Errorf("hookCommand(%q, %s) = %v, want %v", tc.cmd, tc.ev, got, tc.ok)
		}
	}
}

func TestPipeSDDL(t *testing.T) {
	const me = "S-1-5-21-1-2-3-1001"
	for _, tc := range []struct {
		sddl string
		ok   bool
		why  string
	}{
		{"D:P(A;;FA;;;" + me + ")", true, ""},
		{"O:" + me + "D:P(A;;GA;;;" + me + ")", true, ""},
		{"D:P(D;;FA;;;WD)(A;;FA;;;" + me + ")", true, ""},
		{"D:P(A;;FA;;;" + me + ")S:(ML;;NW;;;LW)", true, ""},
		{"D:(A;;FA;;;" + me + ")", false, "not protected"},
		{"D:P(A;;FA;;;" + me + ")(A;;FR;;;WD)", false, "also allows WD"},
		{"D:P(A;;FA;;;BA)", false, "also allows BA"},
		{"D:P(A;;FA;;;LA)", true, ""}, // the user's own account under its alias
		{"D:P", false, "empty DACL"},
		{"O:BA", false, "no DACL"},
		{"D:P(D;;FA;;;WD)", false, "allows nobody"},
	} {
		err := checkPipeSDDL(tc.sddl, func(who string) bool { return who == me || who == "LA" })
		if (err == nil) != tc.ok || (err != nil && !strings.Contains(err.Error(), tc.why)) {
			t.Errorf("checkPipeSDDL(%q) = %v, want ok=%v (%s)", tc.sddl, err, tc.ok, tc.why)
		}
	}
}

type harness struct {
	layout *paths.Layout
	cancel context.CancelFunc
	done   chan error
}

// startDaemon runs an in-process daemon on the isolated data directory.
func startDaemon(t *testing.T, data string) *harness {
	t.Helper()
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	h := &harness{layout: l, cancel: cancel, done: make(chan error, 1)}
	go func() {
		h.done <- daemon.Run(ctx, daemon.Options{Layout: l, Ready: ready, LogWriter: io.Discard, IdleExit: -1})
	}()
	select {
	case <-ready:
	case err := <-h.done:
		t.Fatalf("daemon exited: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("daemon not ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(15 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	return h
}

func (h *harness) tool(t *testing.T, name string, args map[string]any) protocol.ToolCallResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	var res protocol.ToolCallResult
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := ipc.CallOnce(ctx, h.layout.Endpoint(), protocol.MethodToolCall, protocol.ToolCallParams{Name: name, Arguments: raw, Client: "test"}, &res); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s: %+v", name, res.Content)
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
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("-c", "commit.gpgSign=false", "commit", "-q", "-m", "init")
	return dir
}

// With a running daemon: the daemon, endpoint and database checks pass; a
// damaged memory index fails the database check and --fix rebuilds it; a
// worktree whose directory was deleted by hand is reported and --fix drops
// its record.
func TestDaemonSideChecksAndFixes(t *testing.T) {
	data := isolate(t)
	h := startDaemon(t, data)
	ws := newRepo(t)
	opts := Options{Workspace: ws, DataDir: data}

	r := run(t, opts)
	for _, id := range []string{"daemon", "store", "worktrees"} {
		if c := find(t, r, id); c.Status != OK {
			t.Fatalf("%s: %+v", id, c)
		}
	}
	if c := find(t, r, "ipc"); c.Status != OK {
		t.Fatalf("ipc: %+v", c)
	}
	if c := find(t, r, "runfiles"); c.Status != OK {
		t.Fatalf("runfiles with a live daemon: %+v", c)
	}

	// Damage the memory search index (its segments) behind the daemon.
	h.tool(t, "x_memory_remember", map[string]any{"workspace": ws, "content": "Run go vet before committing in this repository.", "kind": "convention"})
	h.tool(t, "x_memory_remember", map[string]any{"workspace": ws, "content": "The a.txt file lists numbers one per line.", "kind": "fact"})
	ctx := context.Background()
	st, err := store.Open(ctx, h.layout.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Exec(ctx, "DELETE FROM memories_fts_data WHERE id > 10"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	c := find(t, run(t, opts), "store")
	if c.Status != Fail || !strings.Contains(c.Detail, "memory search index") || !strings.Contains(c.Hint, "--fix") {
		t.Fatalf("damaged index: %+v", c)
	}
	opts.Fix = true
	c = find(t, run(t, opts), "store")
	if c.Status != OK || !strings.Contains(c.Fixed, "rebuilt") {
		t.Fatalf("after fix: %+v", c)
	}
	opts.Fix = false

	// A worktree removed by hand.
	h.tool(t, "x_worktree_create", map[string]any{"workspace": ws, "name": "gone", "bind": false})
	wt := filepath.Join(ws, ".agy-x", "worktrees", "gone")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	c = find(t, run(t, opts), "worktrees")
	if c.Status != Warn || !strings.Contains(c.Detail, "gone") {
		t.Fatalf("stale worktree: %+v", c)
	}
	opts.Fix = true
	c = find(t, run(t, opts), "worktrees")
	if !strings.Contains(c.Fixed, "gone") {
		t.Fatalf("worktree fix: %+v", c)
	}
	// The branch is kept (it may hold work) and is now reported as an
	// unrecorded branch, for the user to delete by hand.
	if c.Status != Warn || !strings.Contains(c.Detail, "branch without a live worktree record") {
		t.Fatalf("after dropping the record: %+v", c)
	}
	if strings.Contains(c.Detail, "records whose directory is gone") {
		t.Fatalf("record still stale: %+v", c)
	}
}

func TestReportFailedAndWrite(t *testing.T) {
	r := &Report{Version: "v", DataDir: "/d", Checks: []Check{
		{ID: "a", Title: "A", Status: OK, Detail: "fine"},
		{ID: "b", Title: "B", Status: Fail, Detail: "broken", Hint: "do x", Fixed: "tried y"},
	}}
	if !r.Failed() {
		t.Fatal("Failed() = false")
	}
	var b strings.Builder
	r.Write(&b)
	for _, want := range []string{"ok    A", "fail  B", "hint: do x", "fixed: tried y", "1 ok, 0 warn, 1 fail, 0 skipped"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
	r.Checks = r.Checks[:1]
	if r.Failed() {
		t.Fatal("Failed() = true with only ok checks")
	}
}
