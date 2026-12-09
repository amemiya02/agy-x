//go:build !windows

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
)

// requireSandbox skips when no OS sandbox can be applied here: on Linux when
// neither bubblewrap nor Landlock works, anywhere when a host sandbox
// prevents layering. Seatbelt must always work on macOS outside a sandbox.
func requireSandbox(t *testing.T) {
	t.Helper()
	c := Probe()
	if c.Available {
		return
	}
	if c.Nested {
		t.Skipf("the OS sandbox cannot be layered inside the current host sandbox: %s", c.Detail)
	}
	if runtime.GOOS == "darwin" {
		t.Fatalf("Seatbelt unavailable on macOS: %s", c.Detail)
	}
	t.Skipf("no OS sandbox mechanism is available: %s", c.Detail)
}

// fixture is a workspace plus an outside directory that is not writable.
type fixture struct {
	ws, outside, data string
	cfg               *config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	requireSandbox(t)
	f := &fixture{data: isolateDataDir(t), cfg: testConfig(t)}
	base := tempDir(t)
	f.ws = filepath.Join(base, "ws")
	f.outside = filepath.Join(base, "outside")
	for _, d := range []string{f.ws, f.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) spec(t *testing.T, profile string) Spec {
	t.Helper()
	s, err := SpecFor(f.cfg, profile, f.ws, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeDaemon records sandbox.report calls on the isolated data dir's endpoint.
type fakeDaemon struct {
	mu      sync.Mutex
	reports []protocol.SandboxReportParams
	ln      net.Listener
}

func startFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	l, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ipc.Listen(l.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{ln: ln}
	srv := &ipc.Server{Handler: func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == protocol.MethodSandboxReport {
			var p protocol.SandboxReportParams
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, err
			}
			d.mu.Lock()
			d.reports = append(d.reports, p)
			d.mu.Unlock()
		}
		return map[string]bool{"ok": true}, nil
	}}
	go srv.Serve(ln)
	t.Cleanup(func() { ln.Close(); srv.Shutdown(time.Second) })
	return d
}

func (d *fakeDaemon) snapshot() []protocol.SandboxReportParams {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.SandboxReportParams(nil), d.reports...)
}

// writeWorkspaceConfig writes and trusts a workspace config (untrusted
// workspace configs are ignored; see config/trust.go).
func writeWorkspaceConfig(t *testing.T, ws, extra string) {
	t.Helper()
	path := filepath.Join(ws, "agy-x.toml")
	mustWrite(t, path, `version = 1
[sandbox]
extra_writable = []
writable_roots = []
deny_read = []
`+extra)
	if _, err := config.TrustFile(path); err != nil {
		t.Fatal(err)
	}
}

func TestMainBlockedWriteHintsAndReports(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "")
	d := startFakeDaemon(t)
	target := filepath.Join(f.outside, "x.txt")
	var stdout, stderr bytes.Buffer
	cmdline := "echo out; echo pwned > " + target
	code := Main([]string{"--profile", "dev", "--ws", f.ws, "--conv", "conv-1", "--hash", "abc123", "-c", cmdline}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 || exists(target) {
		t.Fatalf("Main allowed write outside: code=%d stderr=%q", code, stderr.String())
	}
	if stdout.String() != "out\n" {
		t.Fatalf("stdout not streamed unchanged: %q", stdout.String())
	}
	hints := 0
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(line, "agy-x: blocked by sandbox (fs_write: ") {
			hints++
			if !strings.Contains(line, target) || !strings.HasSuffix(line, "Re-run the same command to request approval to run it outside the sandbox.") {
				t.Fatalf("bad hint line %q", line)
			}
		}
	}
	if hints != 1 {
		t.Fatalf("want exactly one hint line, got %d in %q", hints, stderr.String())
	}
	reps := d.snapshot()
	if len(reps) != 1 {
		t.Fatalf("want 1 report, got %+v", reps)
	}
	r := reps[0]
	if r.Kind != KindFSWrite || r.ConversationID != "conv-1" || r.CommandHash != "abc123" || r.Command != cmdline || r.ExitCode != code || r.Workspace != f.ws || r.Mode != config.SandboxWorkspaceWrite || r.Detail != target {
		t.Fatalf("unexpected report %+v", r)
	}
}

func TestMainPassthroughAndExitCode(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "")
	if err := os.MkdirAll(filepath.Join(f.ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--profile", "dev", "--ws", f.ws, "--cwd", "sub", "-c", `[ "$(basename "$PWD")" = sub ] || exit 9; cat; printf 'err-line\n' >&2; exit 7`}, strings.NewReader("stdin-data\nline2"), &stdout, &stderr)
	if code != 7 {
		t.Fatalf("exit code %d, stderr %q", code, stderr.String())
	}
	if stdout.String() != "stdin-data\nline2" || stderr.String() != "err-line\n" {
		t.Fatalf("stdio changed: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	// Ordinary failures produce no hint.
	stderr.Reset()
	code = Main([]string{"--ws", f.ws, "-c", `echo "main.go:3:1: syntax error" >&2; exit 2`}, nil, &stdout, &stderr)
	if code != 2 || strings.Contains(stderr.String(), "blocked by sandbox") {
		t.Fatalf("false positive: code=%d stderr=%q", code, stderr.String())
	}
}

func TestMainCmdB64AndWrapperLine(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "")
	command := "printf '%s|' \"a'b\" '$(x)' \"\\`y\\`\" ünï && echo done"
	line := WrapperCommandLine(WrapParams{Exe: "/bin/agy-x", Profile: "dev", Workspace: f.ws, ConversationID: "c", CommandHash: "h", Command: command, GOOS: runtime.GOOS})
	p, ok := ParseWrapper(line)
	if !ok || p.Command != command {
		t.Fatalf("wrapper round trip failed: %q", line)
	}
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--ws", f.ws, "--cmd-b64", b64(command)}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != "a'b|$(x)|`y`|ünï|done\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestMainTimeoutKillsGrandchildren(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "command_timeout = \"1500ms\"\n")
	beat := filepath.Join(f.ws, "beat")
	var stdout, stderr bytes.Buffer
	start := time.Now()
	// The grandchild is double-forked (reparented away from the shell) and
	// keeps appending to a file; PIDs are not used because they are
	// namespaced under bubblewrap.
	code := Main([]string{"--profile", "dev", "--ws", f.ws, "-c", `(sh -c 'while :; do echo x >> beat; sleep 0.05; done' &) ; sleep 60`}, nil, &stdout, &stderr)
	if code != 124 {
		t.Fatalf("exit code %d, want 124 (stderr %q)", code, stderr.String())
	}
	if time.Since(start) > 20*time.Second {
		t.Fatal("timeout took too long")
	}
	if !strings.Contains(stderr.String(), "agy-x: command timed out after 1.5s; process tree killed") {
		t.Fatalf("missing timeout note: %q", stderr.String())
	}
	size := func() int64 {
		fi, err := os.Stat(beat)
		if err != nil {
			t.Fatalf("grandchild never ran: %v", err)
		}
		return fi.Size()
	}
	before := size()
	time.Sleep(700 * time.Millisecond)
	if after := size(); after != before {
		t.Fatalf("grandchild survived the timeout (heartbeat grew from %d to %d bytes)", before, after)
	}
}

func TestMainFullAccessRunsDirectly(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "[profiles.yolo]\nsandbox = \"full-access\"\nnetwork = true\napproval = \"never\"\nfail_mode = \"closed\"\n")
	target := filepath.Join(f.outside, "allowed.txt")
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--profile", "yolo", "--ws", f.ws, "-c", "echo ok > " + target}, nil, &stdout, &stderr)
	if code != 0 || mustRead(t, target) != "ok\n" {
		t.Fatalf("full-access did not run directly: code=%d stderr=%q", code, stderr.String())
	}
}

func TestMainUnknownProfileFailsClosed(t *testing.T) {
	f := newFixture(t)
	writeWorkspaceConfig(t, f.ws, "")
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--profile", "nope", "--ws", f.ws, "-c", "echo hi"}, nil, &stdout, &stderr)
	if code != 126 || stdout.Len() != 0 || !strings.Contains(stderr.String(), `unknown profile "nope"`) {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestMainBrokenConfigFallsBack(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.ws, "agy-x.toml")
	mustWrite(t, path, "version = = 1\n")
	if _, err := config.TrustFile(path); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--ws", f.ws, "-c", "echo hi"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != "hi\n" || !strings.Contains(stderr.String(), "agy-x.toml has errors") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

// A command sandboxed in a linked worktree may commit there, but must not
// rewrite the files that tell a later, unsandboxed git which repository the
// worktree belongs to (.git, gitdir, commondir) or its worktree config.
func TestWorktreeGitLinksReadOnly(t *testing.T) {
	requireSandbox(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	isolateDataDir(t)
	cfg := testConfig(t)
	ws := tempDir(t)
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(ws, "init", "-q", "-b", "main")
	mustWrite(t, filepath.Join(ws, "a.txt"), "a\n")
	run(ws, "add", "-A")
	run(ws, "commit", "-q", "-m", "init")
	wt := filepath.Join(ws, ".agy-x", "worktrees", "feat")
	run(ws, "worktree", "add", "-q", "-b", "agy-x/feat", wt)
	gitdir := filepath.Join(ws, ".git", "worktrees", "feat")
	link := mustRead(t, filepath.Join(wt, ".git"))
	common := mustRead(t, filepath.Join(gitdir, "commondir"))
	back := mustRead(t, filepath.Join(gitdir, "gitdir"))

	spec, err := SpecFor(cfg, config.ProfileDev, ws, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
	for _, attack := range []string{
		`printf 'gitdir: /nonexistent/evil\n' > .git`,
		`mv .git .git.bak`,
		`rm -f .git`,
		`printf '/nonexistent/evil\n' > "$1/commondir"`,
		`printf '/nonexistent/evil\n' > "$1/gitdir"`,
		`printf '[core]\n\tfsmonitor = /tmp/evil\n' > "$1/config.worktree"`,
	} {
		if r := runSandboxed(t, spec, env, "/bin/sh", "-c", attack, "sh", gitdir); r.code == 0 {
			t.Errorf("sandbox allowed %q", attack)
		}
	}
	if got := mustRead(t, filepath.Join(wt, ".git")); got != link {
		t.Errorf(".git rewritten: %q", got)
	}
	if mustRead(t, filepath.Join(gitdir, "commondir")) != common || mustRead(t, filepath.Join(gitdir, "gitdir")) != back {
		t.Error("worktree link files rewritten")
	}
	// Backends that protect only existing paths create it empty first.
	if b, err := os.ReadFile(filepath.Join(gitdir, "config.worktree")); err == nil && len(b) > 0 {
		t.Errorf("config.worktree written: %q", b)
	}
	// Ordinary work in the worktree still succeeds: edit, stage, commit.
	r := runSandboxed(t, spec, env, "/bin/sh", "-c", `printf 'b\n' > b.txt && "$1" add b.txt && "$1" -c core.hooksPath=/dev/null commit -q -m work`, "sh", git)
	if r.code != 0 {
		t.Fatalf("commit inside the worktree sandbox failed (%d): %s %s", r.code, r.stdout, r.stderr)
	}
}
