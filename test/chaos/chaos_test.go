// Package chaos breaks the daemon on purpose and checks, through the real
// binary as the host runs it, that agy-x keeps its promises: every hook
// exits 0 with a valid answer, fail-open profiles still apply the policy,
// fail-closed profiles deny, a killed daemon is replaced, a hung one
// cannot stretch PreToolUse past its budget, nothing a dead daemon started
// keeps running, a damaged database does not block the daemon, and a
// cold-start storm ends with exactly one daemon.
package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

var agyx string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agyx-chaos-bin-")
	if err != nil {
		panic(err)
	}
	agyx = filepath.Join(dir, "agy-x")
	if runtime.GOOS == "windows" {
		agyx += ".exe"
	}
	build := exec.Command("go", "build", "-trimpath", "-o", agyx, "github.com/amemiya02/agy-x/cmd/agy-x")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build agy-x: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t      *testing.T
	data   string
	home   string
	ws     string
	global string // global config file (AGYX_CONFIG)
	// budget, when set, overrides the PreToolUse budget (ms). Tests that
	// measure the real budget leave it empty.
	budget string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, data: t.TempDir(), home: t.TempDir(), budget: "3000"}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.ws = ws
	e.global = filepath.Join(e.data, "global.toml")
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e.git("init", "-q")
	os.WriteFile(filepath.Join(ws, "a.txt"), []byte("a\n"), 0o644)
	e.git("add", "-A")
	e.git("commit", "-q", "-m", "init")
	t.Cleanup(e.shutdown)
	return e
}

func (e *env) git(args ...string) {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = e.ws
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (e *env) environ() []string {
	out := append(os.Environ(), "AGYX_DATA_DIR="+e.data, "HOME="+e.home, "USERPROFILE="+e.home, "AGYX_CONFIG="+e.global)
	if e.budget != "" {
		out = append(out, "AGYX_PRETOOL_BUDGET_MS="+e.budget)
	} else {
		out = append(out, "AGYX_PRETOOL_BUDGET_MS=")
	}
	return out
}

func (e *env) shutdown() {
	if pid := e.pid(); pid > 0 {
		resume(pid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, agyx, "ctl", "shutdown")
	cmd.Env = e.environ()
	_ = cmd.Run()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(e.data, "run", "daemon.pid")); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Last resort: a daemon that ignores shutdown must not outlive the test.
	if pid := e.pid(); pid > 0 {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
}

// pid returns the running daemon's pid from its pid file, or 0.
func (e *env) pid() int {
	b, err := os.ReadFile(filepath.Join(e.data, "run", "daemon.pid"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// waitPID waits for a daemon pid other than not.
func (e *env) waitPID(not int) int {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p := e.pid(); p > 0 && p != not {
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("no daemon (other than %d) wrote its pid", not)
	return 0
}

func (e *env) input(extra map[string]any) []byte {
	m := map[string]any{"conversationId": "chaos", "workspacePaths": []string{e.ws}, "cwd": e.ws}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// hook runs `agy-x hook <event>` the way the host does. It fails the test
// unless the process exits 0 with one JSON object on stdout.
func (e *env) hook(event string, stdin []byte) (json.RawMessage, time.Duration) {
	e.t.Helper()
	cmd := exec.Command(agyx, "hook", event)
	cmd.Env = e.environ()
	cmd.Dir = e.ws
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	took := time.Since(start)
	if err != nil {
		e.t.Fatalf("hook %s exited with %v (the host would fail open)\n%s", event, err, stderr.String())
	}
	out := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(out) || len(out) == 0 || out[0] != '{' {
		e.t.Fatalf("hook %s printed %q, not a JSON object", event, stdout.String())
	}
	return out, took
}

func (e *env) preTool(command string) (protocol.PreToolUseOutput, time.Duration) {
	e.t.Helper()
	raw, took := e.hook("PreToolUse", e.input(map[string]any{
		"toolCall": map[string]any{"id": "t", "name": "run_command", "args": map[string]any{"CommandLine": command, "Cwd": e.ws}},
	}))
	var out protocol.PreToolUseOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatal(err)
	}
	return out, took
}

func (e *env) ctl(args ...string) string {
	e.t.Helper()
	cmd := exec.Command(agyx, append([]string{"ctl", "--workspace", e.ws}, args...)...)
	cmd.Env = e.environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("ctl %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (e *env) hookLog() string {
	b, _ := os.ReadFile(filepath.Join(e.data, "logs", "hook.log"))
	return string(b)
}

func (e *env) alerts() string {
	b, _ := os.ReadFile(filepath.Join(e.data, "state", "alerts.jsonl"))
	return string(b)
}

const forcePush = "git push --force origin main"

func TestKilledDaemonIsReplaced(t *testing.T) {
	e := newEnv(t)
	out, _ := e.preTool(forcePush)
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("decision %q, want force_ask", out.Decision)
	}
	first := e.waitPID(0)
	p, err := os.FindProcess(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	waitDead(t, first)

	// The pid file and socket are stale now; the next hook starts a new
	// daemon and gets the daemon's answer, not the local fallback.
	before := strings.Count(e.hookLog(), "fail-open local policy")
	out, _ = e.preTool(forcePush)
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("after the kill: decision %q, want force_ask", out.Decision)
	}
	second := e.waitPID(first)
	if after := strings.Count(e.hookLog(), "fail-open local policy"); after != before {
		t.Fatalf("the hook fell back to the local policy instead of starting a daemon:\n%s", e.hookLog())
	}
	if !strings.Contains(e.ctl("status"), strconv.Itoa(second)) {
		t.Fatal("status does not name the new daemon")
	}
}

func TestColdStartStormEndsWithOneDaemon(t *testing.T) {
	e := newEnv(t)
	const n = 24
	var wg sync.WaitGroup
	decisions := make([]string, n)
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(agyx, "hook", "PreToolUse")
			cmd.Env = e.environ()
			cmd.Stdin = bytes.NewReader(e.input(map[string]any{
				"toolCall": map[string]any{"id": fmt.Sprintf("t%d", i), "name": "run_command", "args": map[string]any{"CommandLine": forcePush, "Cwd": e.ws}},
			}))
			out, err := cmd.Output()
			if err != nil {
				errs <- fmt.Sprintf("hook %d: %v", i, err)
				return
			}
			var o protocol.PreToolUseOutput
			if err := json.Unmarshal(bytes.TrimSpace(out), &o); err != nil {
				errs <- fmt.Sprintf("hook %d: %q", i, out)
				return
			}
			decisions[i] = string(o.Decision)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i, d := range decisions {
		if d != string(protocol.DecisionForceAsk) {
			t.Errorf("hook %d: decision %q", i, d)
		}
	}
	pid := e.waitPID(0)
	time.Sleep(300 * time.Millisecond) // let any loser of the lock race exit
	if e.pid() != pid {
		t.Fatalf("the pid file changed hands after the storm: %d → %d", pid, e.pid())
	}
	if c := countDaemons(t, e.data); c != 1 {
		t.Fatalf("%d daemons run for one data dir", c)
	}
}

func TestMalformedInputAlwaysGetsAnAnswer(t *testing.T) {
	e := newEnv(t)
	big := bytes.Repeat([]byte("x"), 33<<20) // over the 32 MiB stdin limit
	inputs := map[string][]byte{"empty": nil, "garbage": []byte("{not json"), "array": []byte("[1,2]"), "oversized": big}
	for _, ev := range []string{"SessionStart", "PreInvocation", "PreToolUse", "PostToolUse", "PostInvocation", "Stop"} {
		for name, in := range inputs {
			if name == "oversized" && ev != "PreToolUse" {
				continue
			}
			out, _ := e.hook(ev, in)
			if ev == "PreToolUse" && string(out) != "{}" {
				// dev fails open: no tool call could be read, so no decision.
				var o protocol.PreToolUseOutput
				if json.Unmarshal(out, &o) != nil || o.Decision == protocol.DecisionAllow {
					t.Errorf("%s %s: %s", ev, name, out)
				}
			}
		}
	}
	// A fail-closed profile denies what it cannot read. Unreadable input
	// names no workspace, so the profile comes from the global config.
	if err := os.WriteFile(e.global, []byte("version = 1\nprofile = \"strict\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, in := range inputs {
		out, _ := e.hook("PreToolUse", in)
		var o protocol.PreToolUseOutput
		if err := json.Unmarshal(out, &o); err != nil || o.Decision != protocol.DecisionDeny {
			t.Errorf("strict, %s input: %s, want deny", name, out)
		}
	}
}

func TestDamagedDatabaseDoesNotBlockTheDaemon(t *testing.T) {
	e := newEnv(t)
	db := filepath.Join(e.data, "agy-x.db")
	if err := os.WriteFile(db, bytes.Repeat([]byte("garbage "), 10000), 0o600); err != nil {
		t.Fatal(err)
	}
	e.ctl("profile", "strict") // would deny everything if the daemon could not start
	out, _ := e.preTool("ls")
	// Where strict denies every command anyway (no usable sandbox, or one
	// that cannot cut the network, as on Windows), only a denial for a
	// daemon that is down says it did not start.
	sandboxed := sandbox.Probe()
	if out.Decision == protocol.DecisionDeny && ((sandboxed.Available && sandboxed.Network) || strings.Contains(out.Reason, "daemon unavailable")) {
		t.Fatalf("strict denied a harmless command: %s", out.Reason)
	}
	e.waitPID(0)
	moved, _ := filepath.Glob(db + ".corrupt-*")
	if len(moved) == 0 {
		t.Fatal("the damaged database was not moved aside")
	}
	if !strings.Contains(e.alerts(), "the database was damaged") {
		t.Fatalf("no alert: %s", e.alerts())
	}
	cmd := exec.Command(agyx, "doctor", "--json", "--workspace", e.ws)
	cmd.Env = e.environ()
	raw, _ := cmd.Output()
	var rep struct {
		Checks []struct{ ID, Status, Detail string }
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, raw)
	}
	found := false
	for _, c := range rep.Checks {
		if c.ID == "store" {
			found = true
			if c.Status != "warn" || !strings.Contains(c.Detail, "moved aside") {
				t.Fatalf("doctor store check: %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("no store check in %s", raw)
	}
}

// countDaemons counts live processes whose command line runs this test's
// binary as a daemon for dataDir.
func countDaemons(t *testing.T, dataDir string) int {
	t.Helper()
	if runtime.GOOS == "windows" {
		return 1 // no portable process listing; the lock test covers it
	}
	out, err := exec.Command("ps", "-Ao", "pid=,command=").Output()
	if err != nil {
		t.Skip("ps unavailable:", err)
	}
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, agyx) && strings.Contains(line, " daemon") && !strings.Contains(line, "ps -Ao") {
			n++
		}
	}
	return n
}

func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for proc.Alive(pid) && !zombie(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d did not die", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
