// Package hook implements `agy-x hook <event>`: the short-lived adapter the
// Antigravity host runs for every lifecycle event.
//
// Contract with the host: read one JSON object on stdin, print one JSON
// object on stdout, exit 0. The host fails OPEN on a non-zero exit, a timeout
// or malformed output, so this adapter never relies on any of those: it
// enforces its own budget far below the host timeout and always prints an
// explicit decision. Fail matrix when the daemon cannot answer in time:
//
//   - PreToolUse, fail-closed profiles (readonly/strict/ci): deny + alert.
//   - PreToolUse, fail-open profiles (dev): local in-process policy
//     evaluation (same engine, same sandbox wrapping) minus the daemon-only
//     extras (escalation memory, pre-write capture, audit).
//   - Every other event: `{}` (telemetry, memory and injection are
//     best-effort) plus a structured warning in hook.log.
package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
)

// Budgets per event (end-to-end inside this process). The host timeouts in
// hooks.json are set well above these.
var budgets = map[protocol.Event]time.Duration{
	protocol.EventPreToolUse:     150 * time.Millisecond,
	protocol.EventPostToolUse:    1500 * time.Millisecond,
	protocol.EventSessionStart:   4 * time.Second,
	protocol.EventPreInvocation:  2 * time.Second,
	protocol.EventPostInvocation: 1500 * time.Millisecond,
	protocol.EventStop:           280 * time.Second,
}

// EnvPreToolBudget overrides the PreToolUse budget in milliseconds.
const EnvPreToolBudget = "AGYX_PRETOOL_BUDGET_MS"

// outputMargin is reserved for encoding and writing the answer.
const outputMargin = 3 * time.Millisecond

// fallbackReserve keeps the fail-open path (config load and the local
// policy engine, a few ms) inside the PreToolUse budget: the daemon call
// gives up this much earlier. It also absorbs the deadline timer firing
// late. Measured with a hung daemon: the call ends ~2 ms after its
// deadline and the local decision takes 2–4 ms.
const fallbackReserve = 15 * time.Millisecond

// callDeadline is when the daemon call must give up for ev.
func callDeadline(ev protocol.Event, start time.Time, budget time.Duration) time.Time {
	d := budget - outputMargin
	if ev == protocol.EventPreToolUse {
		d -= min(fallbackReserve, budget/4)
	}
	return start.Add(d)
}

const maxStdin = 32 << 20

// maxSpawnWait caps how long a hook waits for a daemon it started.
const maxSpawnWait = 2 * time.Second

// Runner executes one hook invocation. Fields are injectable for tests.
type Runner struct {
	Client *client.Client
	Now    func() time.Time
	// LocalPolicy evaluates PreToolUse in-process (fail-open fallback); it
	// must answer by until.
	LocalPolicy func(in *protocol.HookInput, ws string, profile string, cfg *config.Config, until time.Time) protocol.PreToolUseOutput

	start time.Time // when hook.Main began, just after the runtime's start
	until time.Time // the end of this event's budget, less the output margin
	// probeWait is how long the local policy waited for the sandbox probe.
	probeWait time.Duration
	// afterReply, when set, collects the log and alert writes so Main does
	// them after printing the answer: a slow disk or a file scanner then
	// delays the process's exit, not the reply.
	afterReply *[]func()
}

// later runs w after the reply when Main deferred writes, else now.
func (r *Runner) later(w func()) {
	if r.afterReply != nil {
		*r.afterReply = append(*r.afterReply, w)
		return
	}
	w()
}

// Main is the CLI entry point; it always returns 0.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	start := time.Now()
	var writes []func()
	// Deferred, so a panic in Run still leaves what was logged before it.
	defer func() {
		for _, w := range writes {
			w()
		}
	}()
	r := &Runner{Now: time.Now, afterReply: &writes}
	out := r.Run(start, args, stdin)
	if len(out) == 0 {
		out = []byte("{}")
	}
	if _, err := stdout.Write(append(out, '\n')); err != nil {
		fmt.Fprintf(stderr, "agy-x hook: write output: %v\n", err)
	}
	return 0
}

// Run returns the JSON to print.
func (r *Runner) Run(start time.Time, args []string, stdin io.Reader) []byte {
	if r.Now == nil {
		r.Now = time.Now
	}
	if len(args) < 1 {
		return []byte("{}")
	}
	ev, err := protocol.ParseEvent(args[0])
	if err != nil {
		r.logf("", "unknown hook event %q", args[0])
		return []byte("{}")
	}
	r.start, r.until = start, start.Add(budgetFor(ev)-outputMargin)
	raw, err := io.ReadAll(io.LimitReader(stdin, maxStdin))
	if err != nil {
		r.logf(string(ev), "read stdin: %v", err)
		return r.failure(ev, nil, "", fmt.Errorf("read stdin: %w", err))
	}
	var in protocol.HookInput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &in); err != nil {
		r.logf(string(ev), "decode stdin: %v", err)
		return r.failure(ev, nil, "", fmt.Errorf("malformed hook input: %w", err))
	}
	if in.HookEventName == "" {
		in.HookEventName = string(ev)
	}
	// Resolve workspace root lazily: the daemon resolves it on the happy
	// path, so calling EvalSymlinks here would duplicate work on every hook.
	ws := func() string {
		w, _ := paths.WorkspaceRoot(in.WorkspacePaths, in.Cwd)
		return w
	}

	if r.Client == nil {
		c, err := client.NewPlanned()
		if err != nil {
			r.logf(string(ev), "resolve data dir: %v", err)
			return r.failure(ev, &in, ws(), err)
		}
		r.Client = c
	}
	budget := budgetFor(ev)
	deadline := callDeadline(ev, start, budget)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if r.Client.SpawnWindow == 0 {
		// A daemon this call has to start may take the time the deadline
		// leaves (the fallback's share is already reserved): its answer
		// includes what the in-process fallback cannot do (pre-write
		// capture, escalation memory, audit).
		r.Client.SpawnWindow = min(time.Until(deadline), maxSpawnWait)
	}

	if ev == protocol.EventSessionStart {
		// Cold start / plugin upgrade: make sure a current daemon is up.
		if err := r.Client.EnsureCurrent(ctx); err != nil {
			r.logf(string(ev), "ensure daemon: %v", err)
		}
	}
	var resp protocol.HookResponse
	req := protocol.HookRequest{Event: ev, Input: in, SentAt: start.UnixNano()}
	if err := r.Client.Call(ctx, ev.Method(), req, &resp); err != nil {
		r.logf(string(ev), "daemon call failed after %v: %v", r.Now().Sub(start).Round(time.Microsecond), err)
		return r.failure(ev, &in, ws(), err)
	}
	for _, w := range resp.Warnings {
		r.logf(string(ev), "daemon warning: %s", w)
	}
	out := bytes.TrimSpace(resp.Output)
	if len(out) == 0 || !json.Valid(out) {
		return r.failure(ev, &in, ws(), errors.New("daemon returned invalid output"))
	}
	return out
}

func budgetFor(ev protocol.Event) time.Duration {
	if ev == protocol.EventPreToolUse {
		if v := os.Getenv(EnvPreToolBudget); v != "" {
			if ms, err := strconv.Atoi(v); err == nil && ms >= 20 && ms <= 5000 {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	if b, ok := budgets[ev]; ok {
		return b
	}
	return time.Second
}

// failure maps a daemon failure to the event's safe output.
func (r *Runner) failure(ev protocol.Event, in *protocol.HookInput, ws string, cause error) []byte {
	if ev != protocol.EventPreToolUse {
		return []byte("{}")
	}
	from := r.inProcess()
	cfg := loadConfig(ws)
	profile := resolveProfile(r.Client, ws, cfg)
	configured := r.inProcess()
	_, prof := cfg.ActiveProfile(profile)
	if in == nil || in.ToolCall == nil {
		if prof.FailMode == config.FailOpen {
			return []byte("{}")
		}
		return mustJSON(protocol.PreToolUseOutput{Decision: protocol.DecisionDeny,
			Reason: fmt.Sprintf("agy-x could not read this tool call (%v); profile %s fails closed.", cause, profile)})
	}
	if prof.FailMode != config.FailOpen {
		msg := fmt.Sprintf("agy-x daemon unavailable (%v); profile %s fails closed, so %s is denied. Run `agy-x doctor` to diagnose.",
			shortErr(cause), profile, in.ToolCall.Name)
		r.alert(msg)
		r.logf(string(ev), "fail-closed deny for %s (%v in process)", in.ToolCall.Name, r.inProcess())
		return mustJSON(protocol.PreToolUseOutput{Decision: protocol.DecisionDeny, Reason: msg})
	}
	local := r.LocalPolicy
	if local == nil {
		local = r.evaluateLocally
	}
	out := local(in, ws, profile, cfg, r.until)
	// The phases tell a slow step from a late one on a loaded machine.
	decided := r.inProcess()
	r.logf(string(ev), "fail-open local policy decision %q for %s (%v in process); fallback from %v: config %v, local policy %v (sandbox probe wait %v)",
		out.Decision, in.ToolCall.Name, decided, from, configured-from, decided-configured, r.probeWait.Round(time.Microsecond))
	return mustJSON(out)
}

// inProcess is the time since hook.Main began (the Go runtime's own start,
// 2–7 ms, comes before it): the quantity the event's budget limits. The degraded paths log it, so tests that run the
// real binary can check the budget without the process start's noise.
func (r *Runner) inProcess() time.Duration {
	if r.start.IsZero() {
		return 0
	}
	return r.Now().Sub(r.start).Round(time.Microsecond)
}

// evaluateLocally runs the same policy engine in-process.
func (r *Runner) evaluateLocally(in *protocol.HookInput, ws, profile string, cfg *config.Config, until time.Time) protocol.PreToolUseOutput {
	eng, err := policy.New(cfg)
	if err != nil {
		return protocol.PreToolUseOutput{Decision: protocol.DecisionAsk, Reason: "agy-x policy unavailable (" + err.Error() + "); please review this call."}
	}
	tc := in.ToolCall
	cwd := in.Cwd
	if c, ok := argString(tc.Args, "Cwd"); ok && c != "" {
		cwd = c
	}
	if cwd == "" {
		cwd = ws
	}
	waitFrom := time.Now()
	caps := cachedCaps(until)
	r.probeWait = time.Since(waitFrom)
	_, prof := cfg.ActiveProfile(profile)
	fits, unfit := caps.Fits(prof)
	res := eng.Evaluate(policy.Request{Tool: tc.Name, Args: tc.Args, Workspace: ws, Cwd: cwd, Profile: profile,
		ConversationID: in.ConversationID, SandboxAvailable: fits})
	out := protocol.PreToolUseOutput{}
	switch res.Decision {
	case protocol.DecisionDeny, protocol.DecisionAsk, protocol.DecisionForceAsk:
		out.Decision, out.Reason = res.Decision, res.Reason
	case protocol.DecisionAllow:
		if res.Wrap {
			out.Decision = protocol.DecisionAllow
		}
	}
	if res.Wrap && res.Subject.Command != "" && out.Decision != protocol.DecisionDeny {
		if key := commandArgKey(tc.Args); key != "" {
			exe, err := paths.Executable()
			if err != nil {
				return protocol.PreToolUseOutput{Decision: protocol.DecisionAsk, Reason: "agy-x cannot locate its executable to sandbox this command; please review it."}
			}
			out.Overwrite = map[string]any{key: sandbox.WrapperCommandLine(sandbox.WrapParams{
				Exe: exe, Profile: res.Profile, Workspace: ws, Cwd: cwd, ConversationID: in.ConversationID,
				CommandHash: res.CommandHash, Command: res.Subject.Command, GOOS: runtime.GOOS, WindowsShell: cfg.Sandbox.WindowsShell,
			})}
		}
	}
	if !fits && res.Subject.Command != "" && out.Decision != "" && out.Decision != protocol.DecisionAllow {
		out.Reason = strings.TrimSpace(out.Reason + " (" + unfit + ")")
	}
	if out.Reason == "" && out.Decision != "" {
		out.Reason = "agy-x (daemon unavailable, local policy): " + res.Decision
	}
	return out
}

func loadConfig(ws string) *config.Config {
	l, err := config.Load(ws)
	if err != nil || l == nil || l.Config == nil {
		return config.Defaults()
	}
	return l.Config
}

// resolveProfile mirrors the daemon: hot-switched override (state file) →
// config profile → dev.
func resolveProfile(c *client.Client, ws string, cfg *config.Config) string {
	if c != nil && c.Layout != nil && ws != "" {
		if p, ok := state.Profile(c.Layout.State, ws); ok {
			if _, exists := cfg.Profiles[p]; exists {
				return p
			}
		}
	}
	if cfg.Profile != "" {
		return cfg.Profile
	}
	return config.ProfileDev
}

// localEvalReserve is what the local decision needs after the sandbox
// probe: the policy engine takes 2–4 ms.
const localEvalReserve = 5 * time.Millisecond

// minProbeWait is the least time worth giving a sandbox probe. A shorter
// wait would leave it running when the hook exits, and an abandoned bwrap or
// token probe leaves its temp dir behind (the daemon sweeps those).
const minProbeWait = 25 * time.Millisecond

// probeSandbox is sandbox.Probe; tests replace it.
var probeSandbox = sandbox.Probe

// cachedCaps reads the sandbox capabilities the daemon persisted. Without
// them it probes, which spawns a sandboxed process, and waits for the probe
// only while until leaves time for the decision. Past that the sandbox counts
// as unavailable, so the local policy asks rather than allows. A zero until
// waits for the probe.
func cachedCaps(until time.Time) sandbox.Capabilities {
	if l, err := paths.Planned(); err == nil {
		if b, err := os.ReadFile(l.State + string(os.PathSeparator) + "sandbox-caps.json"); err == nil {
			if c, ok := sandbox.DecodeCache(b); ok {
				return c
			}
		}
	}
	probe := probeSandbox
	if until.IsZero() {
		return probe()
	}
	late := sandbox.Capabilities{Platform: runtime.GOOS, Mechanism: sandbox.MechNone,
		Detail: "the sandbox probe did not finish within the hook's time budget; the daemon records the result when it starts"}
	wait := time.Until(until.Add(-localEvalReserve))
	if wait < minProbeWait {
		return late
	}
	done := make(chan sandbox.Capabilities, 1)
	go func() { done <- probe() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case c := <-done:
		return c
	case <-timer.C:
		return late
	}
}

func (r *Runner) alert(msg string) {
	if r.Client == nil || r.Client.Layout == nil {
		return
	}
	dir := r.Client.Layout.State
	r.later(func() {
		_ = os.MkdirAll(dir, 0o700)
		_ = state.AppendAlert(dir, state.Alert{Source: "hook", Message: msg})
	})
}

// logf appends one line to <logs>/hook.log (only on degraded paths), after
// the reply when Main deferred writes.
func (r *Runner) logf(event, format string, args ...any) {
	var dir string
	if r.Client != nil && r.Client.Layout != nil {
		dir = r.Client.Layout.Logs
	} else if l, err := paths.Planned(); err == nil {
		dir = l.Logs
	}
	if dir == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{
		"time": time.Now().Format(time.RFC3339Nano), "level": "WARN", "pid": os.Getpid(), "event": event,
		"msg": fmt.Sprintf(format, args...),
	})
	r.later(func() {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		f, err := os.OpenFile(dir+string(os.PathSeparator)+"hook.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		if fi, err := f.Stat(); err == nil && fi.Size() > 4<<20 {
			_ = f.Truncate(0)
		}
		_, _ = f.Write(append(line, '\n'))
	})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"decision":"deny","reason":"agy-x: internal encoding error"}`)
	}
	return b
}

func shortErr(err error) string {
	if err == nil {
		return "unknown error"
	}
	s := err.Error()
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func commandArgKey(args map[string]any) string {
	for _, want := range []string{"commandline", "command", "cmd"} {
		for k, v := range args {
			if strings.ToLower(k) == want {
				if _, ok := v.(string); ok {
					return k
				}
			}
		}
	}
	return ""
}

func argString(args map[string]any, key string) (string, bool) {
	for k, v := range args {
		if strings.EqualFold(k, key) {
			s, ok := v.(string)
			return s, ok
		}
	}
	return "", false
}
