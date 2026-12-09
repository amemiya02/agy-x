package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
)

// offline returns a runner whose daemon is unreachable and never spawned.
func offline(t *testing.T) (*Runner, *paths.Layout, string) {
	t.Helper()
	data := t.TempDir()
	t.Setenv(paths.EnvDataDir, data)
	t.Setenv("AGYX_CONFIG", filepath.Join(data, "none.toml"))
	t.Setenv("HOME", t.TempDir())
	l, err := paths.ResolveIn(data)
	if err != nil {
		t.Fatal(err)
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	return &Runner{Client: &client.Client{Layout: l, NoSpawn: true}}, l, ws
}

func preToolJSON(ws, tool string, args map[string]any) string {
	b, _ := json.Marshal(protocol.HookInput{ConversationID: "c1", WorkspacePaths: []string{ws}, Cwd: ws,
		ToolCall: &protocol.ToolCall{ID: "t1", Name: tool, Args: args}})
	return string(b)
}

func decode(t *testing.T, b []byte) protocol.PreToolUseOutput {
	t.Helper()
	var out protocol.PreToolUseOutput
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("invalid output %q: %v", b, err)
	}
	return out
}

func TestFailOpenUsesLocalPolicy(t *testing.T) {
	r, _, ws := offline(t)
	// No daemon has recorded the sandbox here, so the hook probes it; a
	// slow runner's probe must not run out of the 150 ms budget.
	t.Setenv(EnvPreToolBudget, "5000")
	out := decode(t, r.Run(time.Now(), []string{"PreToolUse"}, strings.NewReader(preToolJSON(ws, "run_command", map[string]any{"CommandLine": "git push --force"}))))
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("local policy must keep force_ask: %+v", out)
	}
	out = decode(t, r.Run(time.Now(), []string{"pre-tool"}, strings.NewReader(preToolJSON(ws, "run_command", map[string]any{"CommandLine": "ls"}))))
	if out.Decision != protocol.DecisionAllow || out.Overwrite == nil {
		t.Fatalf("local policy should sandbox-wrap: %+v", out)
	}
}

// TestFallbackProbeStaysInsideTheBudget: with no recorded sandbox and a
// probe that does not finish, the local policy answers within the budget
// and asks instead of allowing the command unsandboxed.
func TestFallbackProbeStaysInsideTheBudget(t *testing.T) {
	r, _, ws := offline(t)
	release := make(chan struct{})
	defer close(release)
	old := probeSandbox
	probeSandbox = slowProbe(release)
	t.Cleanup(func() { probeSandbox = old })
	start := time.Now()
	out := decode(t, r.Run(start, []string{"PreToolUse"}, strings.NewReader(preToolJSON(ws, "run_command", map[string]any{"CommandLine": "ls"}))))
	took := time.Since(start)
	t.Logf("answered after %v", took.Round(time.Millisecond))
	if out.Decision != protocol.DecisionAsk || out.Overwrite != nil || !strings.Contains(out.Reason, "probe did not finish") {
		t.Fatalf("an unprobed sandbox must make the fallback ask: %+v", out)
	}
	// The budget, with room for a slow (race-instrumented) policy engine.
	if budget := budgets[protocol.EventPreToolUse]; took > budget+50*time.Millisecond {
		t.Fatalf("the fallback waited %v for the probe (budget %v)", took, budget)
	}
}

// slowProbe finishes when release closes, or after 2 s: a fallback that
// waits for it fails the test instead of hanging it.
func slowProbe(release <-chan struct{}) func() sandbox.Capabilities {
	return func() sandbox.Capabilities {
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		return sandbox.Capabilities{Platform: runtime.GOOS, Mechanism: sandbox.MechSeatbelt, Available: true}
	}
}

// TestCachedCapsWaitsOnlyUntilTheBudget times the probe wait alone (no
// policy engine): it ends localEvalReserve before until, and a wait shorter
// than minProbeWait does not start the probe at all.
func TestCachedCapsWaitsOnlyUntilTheBudget(t *testing.T) {
	t.Setenv(paths.EnvDataDir, t.TempDir()) // no recorded capabilities
	release := make(chan struct{})
	defer close(release)
	var started atomic.Int32
	old := probeSandbox
	slow := slowProbe(release)
	probeSandbox = func() sandbox.Capabilities { started.Add(1); return slow() }
	t.Cleanup(func() { probeSandbox = old })

	start := time.Now()
	c := cachedCaps(start.Add(80 * time.Millisecond))
	took := time.Since(start)
	if c.Available || !strings.Contains(c.Detail, "did not finish") {
		t.Fatalf("a late probe must count as no sandbox: %+v", c)
	}
	// The wait is until − localEvalReserve = 75 ms; allow timer slack.
	if want := 80*time.Millisecond - localEvalReserve; took < want || took > want+30*time.Millisecond {
		t.Fatalf("waited %v for the probe, want about %v", took, want)
	}
	if started.Load() != 1 {
		t.Fatalf("probe started %d times, want 1", started.Load())
	}

	start = time.Now()
	c = cachedCaps(start.Add(localEvalReserve + minProbeWait - 10*time.Millisecond))
	// Waiting for the probe would take 15 ms here; started proves the rest.
	if took := time.Since(start); took > 15*time.Millisecond || c.Available {
		t.Fatalf("too little time left: answered after %v with %+v", took, c)
	}
	if started.Load() != 1 {
		t.Fatal("a probe that cannot finish in time was started")
	}
}

func TestFailClosedDeniesAndAlerts(t *testing.T) {
	r, l, ws := offline(t)
	if err := state.SetProfile(l.State, ws, "strict"); err != nil {
		t.Fatal(err)
	}
	out := decode(t, r.Run(time.Now(), []string{"PreToolUse"}, strings.NewReader(preToolJSON(ws, "run_command", map[string]any{"CommandLine": "ls"}))))
	if out.Decision != protocol.DecisionDeny || !strings.Contains(out.Reason, "fails closed") {
		t.Fatalf("strict must fail closed: %+v", out)
	}
	alerts, err := state.Alerts(l.State, 10)
	if err != nil || len(alerts) != 1 {
		t.Fatalf("alert not recorded: %v %v", alerts, err)
	}
}

func TestMalformedInput(t *testing.T) {
	r, l, ws := offline(t)
	out := decode(t, r.Run(time.Now(), []string{"PreToolUse"}, strings.NewReader("{not json")))
	if out.Decision != "" {
		t.Fatalf("dev + malformed input should defer to host: %+v", out)
	}
	_ = ws
	// Strict via global config.
	cfg := filepath.Join(l.Data, "agy-x.toml")
	os.WriteFile(cfg, []byte("version = 1\nprofile = \"strict\"\n"), 0o600)
	t.Setenv("AGYX_CONFIG", cfg)
	out = decode(t, r.Run(time.Now(), []string{"PreToolUse"}, strings.NewReader("{not json")))
	if out.Decision != protocol.DecisionDeny {
		t.Fatalf("strict + malformed input must deny: %+v", out)
	}
}

func TestNonSecurityEventsFailOpen(t *testing.T) {
	r, _, ws := offline(t)
	for _, ev := range []string{"Stop", "PostToolUse", "PreInvocation", "PostInvocation"} {
		got := r.Run(time.Now(), []string{ev}, strings.NewReader(preToolJSON(ws, "run_command", map[string]any{"CommandLine": "ls"})))
		if string(got) != "{}" {
			t.Errorf("%s: got %s, want {}", ev, got)
		}
	}
	if got := r.Run(time.Now(), []string{"SessionEnd"}, strings.NewReader("{}")); string(got) != "{}" {
		t.Errorf("unknown event: %s", got)
	}
}

func TestMainAlwaysExitsZero(t *testing.T) {
	offline(t)
	var out, errb bytes.Buffer
	if code := Main([]string{"PreToolUse"}, strings.NewReader("garbage"), &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !json.Valid(bytes.TrimSpace(out.Bytes())) {
		t.Fatalf("stdout not JSON: %q", out.String())
	}
	out.Reset()
	if code := Main(nil, strings.NewReader(""), &out, &errb); code != 0 || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("no args: %d %q", code, out.String())
	}
}

func TestBudgetOverride(t *testing.T) {
	t.Setenv(EnvPreToolBudget, "40")
	if b := budgetFor(protocol.EventPreToolUse); b != 40*time.Millisecond {
		t.Fatalf("budget %v", b)
	}
	t.Setenv(EnvPreToolBudget, "1")
	if b := budgetFor(protocol.EventPreToolUse); b != 150*time.Millisecond {
		t.Fatalf("out-of-range override accepted: %v", b)
	}
}

func TestCallDeadlineLeavesRoomForTheFallback(t *testing.T) {
	start := time.Unix(0, 0)
	cases := []struct {
		ev     protocol.Event
		budget time.Duration
		want   time.Duration
	}{
		{protocol.EventPreToolUse, 150 * time.Millisecond, 132 * time.Millisecond},
		{protocol.EventPreToolUse, 20 * time.Millisecond, 12 * time.Millisecond},
		{protocol.EventStop, 280 * time.Second, 280*time.Second - 3*time.Millisecond},
		{protocol.EventPostToolUse, 1500 * time.Millisecond, 1497 * time.Millisecond},
	}
	for _, c := range cases {
		if got := callDeadline(c.ev, start, c.budget).Sub(start); got != c.want {
			t.Errorf("%s with %v: call deadline after %v, want %v", c.ev, c.budget, got, c.want)
		}
	}
}
