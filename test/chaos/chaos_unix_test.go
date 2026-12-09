//go:build !windows

package chaos

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/protocol"
)

func resume(pid int) { _ = syscall.Kill(pid, syscall.SIGCONT) }

// inProcessRE matches the time a degraded PreToolUse spent in the hook
// process, as hook.log records it.
var inProcessRE = regexp.MustCompile(`\((\S+) in process\)`)

// zombie reports an exited, not yet reaped process (Linux; elsewhere the
// reparented zombie is reaped at once).
func zombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	f := strings.Fields(s[i+1:])
	return len(f) > 0 && f[0] == "Z"
}

func groupExists(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// A stopped (hung) daemon accepts connections but never answers. The hook
// must still answer inside its budget: dev with the local policy, strict
// with a deny.
func TestHungDaemonCannotStretchPreToolUse(t *testing.T) {
	e := newEnv(t)
	e.preTool("ls") // start the daemon with the generous test budget
	pid := e.waitPID(0)
	e.budget = "" // from here on the real 150 ms budget applies

	// The 150 ms budget is measured inside the hook process; the wall time
	// adds exec and runtime start, which the budget cannot cover and whose
	// tail is long. Allow three times the slowest bare start seen here (at
	// least 40 ms).
	slack := 40 * time.Millisecond
	for i := 0; i < 5; i++ {
		cmd := exec.Command(agyx, "version")
		cmd.Env = e.environ()
		start := time.Now()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("agy-x version: %v\n%s", err, out)
		}
		slack = max(slack, 3*time.Since(start))
	}
	measure := func(profile string, want string) {
		t.Helper()
		if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		defer resume(pid)
		logged := len(e.hookLog())
		var times []time.Duration
		for i := 0; i < 10; i++ {
			out, took := e.preTool(forcePush)
			if out.Decision != want {
				t.Fatalf("%s, hung daemon: decision %q (%s), want %q", profile, out.Decision, out.Reason, want)
			}
			times = append(times, took)
		}
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		wallP50, worst := times[len(times)/2], times[len(times)-1]
		// The budget itself: the degraded path logs the time since hook.Main
		// began, which wall time blurs with exec and runtime start.
		var inside []time.Duration
		for _, m := range inProcessRE.FindAllStringSubmatch(e.hookLog()[logged:], -1) {
			d, err := time.ParseDuration(m[1])
			if err != nil {
				t.Fatalf("hook.log: %q: %v", m[0], err)
			}
			inside = append(inside, d)
		}
		if len(inside) != len(times) {
			t.Fatalf("%s: %d in-process times logged for %d hooks", profile, len(inside), len(times))
		}
		sort.Slice(inside, func(i, j int) bool { return inside[i] < inside[j] })
		p50, p90, most := inside[len(inside)/2], inside[len(inside)-2], inside[len(inside)-1]
		// The daemon call gives up 18 ms before the budget ends, so the
		// fallback answers at about 135 ms; a fallback that runs after the
		// deadline moves the whole distribution past 150 ms. Run alone
		// (AGYX_CHAOS_TIMING=1, which make chaos and CI's chaos step set),
		// the median must leave 5 ms of the budget and 9 of 10 calls (p90)
		// must stay within it, plus the slack's excess over its 40 ms floor
		// when the machine is loaded (a single hypervisor preemption on a
		// shared CI runner is still bounded by the ceiling below). Under
		// go test ./... every package runs at once and a starved hook process
		// is late by whatever the load takes, so there the median may be late
		// by that same excess.
		excess := slack - 40*time.Millisecond
		alone := os.Getenv("AGYX_CHAOS_TIMING") == "1"
		p50Bound, tailBound := 145*time.Millisecond, 150*time.Millisecond+excess
		if !alone {
			p50Bound += excess
		}
		// Both sets of numbers are logged before any check fails: together
		// they tell a slow hook from a starved machine.
		t.Logf("%s with a hung daemon: wall p50 %v, max %v (process start included; p50 bound %v)", profile, wallP50.Round(time.Millisecond), worst.Round(time.Millisecond), (150*time.Millisecond + slack).Round(time.Millisecond))
		t.Logf("%s with a hung daemon: in process p50 %v, p90 %v, max %v (bounds: p50 %v, p90 %v, ceiling %v; run alone: %v)", profile, p50, p90, most, p50Bound.Round(time.Millisecond), tailBound.Round(time.Millisecond), (150*time.Millisecond + 3*slack).Round(time.Millisecond), alone)
		if p50 > p50Bound {
			t.Fatalf("%s: with a hung daemon the hook's median is %v in process (bound %v, budget 150ms)", profile, p50, p50Bound)
		}
		// Wall time adds exec, runtime start and the work after the logged
		// time (writing hook.log and the answer). Its median catches a cost
		// outside the in-process window that most calls pay, beyond what
		// `agy-x version` (the slack's baseline) also pays. A single starved
		// exec on a loaded machine says nothing about agy-x.
		if wallP50 > 150*time.Millisecond+slack {
			t.Fatalf("%s: with a hung daemon the hook's median wall time is %v", profile, wallP50)
		}
		// Ceilings that load does not reach but a stall would, long before
		// the host's 5 s PreToolUse timeout.
		if ceiling := max(time.Second, 150*time.Millisecond+3*slack); worst > ceiling {
			t.Fatalf("%s: a hook took %v with a hung daemon (ceiling %v)", profile, worst, ceiling)
		}
		if ceiling := 150*time.Millisecond + 3*slack; most > ceiling {
			t.Fatalf("%s: a hook spent %v in process with a hung daemon (ceiling %v)", profile, most, ceiling)
		}
		if p90 > tailBound {
			if alone {
				t.Fatalf("%s: 90th-percentile hook spent %v in process with a hung daemon (bound %v)", profile, p90, tailBound)
			}
			t.Logf("%s: 90th-percentile hook spent %v in process (bound %v, enforced with AGYX_CHAOS_TIMING=1)", profile, p90, tailBound)
		}
	}
	// dev fails open with the same policy engine: the force push still
	// needs a human.
	measure("dev", protocol.DecisionForceAsk)
	if !strings.Contains(e.hookLog(), "fail-open local policy") {
		t.Fatal("no fail-open fallback was logged")
	}

	e.budget = "3000"
	e.ctl("profile", "strict")
	e.budget = ""
	measure("strict", protocol.DecisionDeny)
	if !strings.Contains(e.alerts(), "fails closed") {
		t.Fatalf("no fail-closed alert: %s", e.alerts())
	}
}

// A daemon killed while a gate check runs must not leave the check running:
// the next daemon kills what its predecessor recorded.
func TestNothingADeadDaemonStartedKeepsRunning(t *testing.T) {
	e := newEnv(t)
	cfg := "version = 1\n[gate]\nenabled = true\n[[gate.checks]]\nname = \"slow\"\nmatch = [\"**/*.txt\"]\ncommand = \"sleep 45\"\ntimeout = \"120s\"\n"
	if err := os.WriteFile(e.global, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	e.hook("SessionStart", e.input(nil))
	e.hook("PreInvocation", e.input(map[string]any{"invocationNum": 0}))
	note := filepath.Join(e.ws, "n.txt")
	e.hook("PreToolUse", e.input(map[string]any{"toolCall": map[string]any{"id": "w", "name": "write_to_file", "args": map[string]any{"TargetFile": note, "CodeContent": "x"}}}))
	if err := os.WriteFile(note, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	daemon := e.waitPID(0)

	// Stop runs the gate; it blocks while the check sleeps.
	stop := exec.Command(agyx, "hook", "Stop")
	stop.Env = e.environ()
	stop.Stdin = strings.NewReader(string(e.input(map[string]any{"terminationReason": "NO_TOOL_CALL"})))
	var stopOut strings.Builder
	stop.Stdout = &stopOut
	if err := stop.Start(); err != nil {
		t.Fatal(err)
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- stop.Wait() }()

	children := filepath.Join(e.data, "run", "children")
	var pgid int
	deadline := time.Now().Add(15 * time.Second)
	for pgid == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the gate check never started")
		}
		entries, _ := os.ReadDir(children)
		for _, en := range entries {
			b, err := os.ReadFile(filepath.Join(children, en.Name()))
			if err != nil {
				continue
			}
			var r struct {
				PGID int
				Cmd  string
			}
			if json.Unmarshal(b, &r) == nil && strings.Contains(r.Cmd, "sleep 45") {
				pgid = r.PGID
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })

	p, _ := os.FindProcess(daemon)
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	waitDead(t, daemon)
	time.Sleep(200 * time.Millisecond)
	if !groupExists(pgid) {
		// Where the sandbox ties the check to the daemon (bubblewrap's
		// --die-with-parent), nothing outlives it: the guarantee holds and
		// there is no orphan for the registry to sweep.
		select {
		case <-stopDone:
		case <-time.After(10 * time.Second):
			t.Fatal("the Stop hook hung after its daemon died")
		}
		t.Skipf("the check's group %d died with the daemon (the sandbox ends it); no orphan to sweep", pgid)
	}

	// The Stop hook loses its daemon and still answers.
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop hook: %v", err)
		}
		if !json.Valid([]byte(strings.TrimSpace(stopOut.String()))) {
			t.Fatalf("Stop hook printed %q", stopOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the Stop hook hung after its daemon died")
	}

	// Any hook starts the next daemon, which ends the orphaned check.
	e.preTool("ls")
	e.waitPID(daemon)
	deadline = time.Now().Add(5 * time.Second)
	for groupExists(pgid) && !(zombie(pgid)) {
		if time.Now().After(deadline) {
			t.Fatalf("the orphaned gate check (group %d) still runs", pgid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(e.alerts(), "killed 1 process group(s) left running") {
		t.Fatalf("no alert about the orphan: %s", e.alerts())
	}
}

// With a data dir the hook cannot write, no daemon can start; the hook
// still answers: dev with the local policy, strict with a deny.
func TestUnwritableDataDirStillAnswers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newEnv(t)
	if err := os.Chmod(e.data, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.data, 0o700) })
	out, _ := e.preTool(forcePush)
	if out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("dev, no daemon possible: decision %q (%s)", out.Decision, out.Reason)
	}
	if e.pid() != 0 {
		t.Fatal("a daemon started in a read-only data dir")
	}
	// strict through the global config (no daemon to hot-switch).
	if err := os.Chmod(e.data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.global, []byte("version = 1\nprofile = \"strict\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.data, 0o500); err != nil {
		t.Fatal(err)
	}
	out, _ = e.preTool("ls")
	if out.Decision != protocol.DecisionDeny {
		t.Fatalf("strict, no daemon possible: decision %q (%s), want deny", out.Decision, out.Reason)
	}
}
