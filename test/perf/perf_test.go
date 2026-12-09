// Package perf measures the two performance budgets through the release
// binary, the way the host runs it:
//
//   - hook latency: `agy-x hook PreToolUse` spawned once per tool call, with
//     a warm daemon, P99 < 15 ms end to end (process start included), and
//     the daemon's own handling time for the same calls;
//   - daemon memory: the resident high-water mark < 80 MiB through a session
//     that streams a large synthetic transcript and runs about a thousand
//     hooks.
//
// Timing tests are meaningless on a loaded machine, so the package runs
// only when AGYX_PERF=1 (`make perf`). AGYX_PERF_P99_MS raises the end to
// end bound for shared CI runners, whose process start alone can take
// longer than the budget; the daemon-side bound and the memory bound never
// move.
package perf

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/amemiya02/agy-x/internal/protocol"
)

const (
	budgetP99    = 15 * time.Millisecond
	budgetRSSMiB = 80
)

var agyx string

// The release build: stripped, trimmed, the grammar subset (as in the
// Makefile and .goreleaser.yaml). Process start depends on binary size.
var releaseTags = "grammar_subset grammar_subset_go grammar_subset_typescript grammar_subset_tsx grammar_subset_javascript grammar_subset_python grammar_subset_rust"

func TestMain(m *testing.M) {
	if os.Getenv("AGYX_PERF") != "1" {
		fmt.Println("perf: skipped (set AGYX_PERF=1, or run `make perf`)")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "agyx-perf-bin-")
	if err != nil {
		panic(err)
	}
	agyx = filepath.Join(dir, "agy-x")
	if runtime.GOOS == "windows" {
		agyx += ".exe"
	}
	build := exec.Command("go", "build", "-trimpath", "-tags", releaseTags, "-ldflags", "-s -w", "-o", agyx, "github.com/amemiya02/agy-x/cmd/agy-x")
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
	t          *testing.T
	data, home string
	ws         string
	transcript string
	conv       string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, data: t.TempDir(), home: t.TempDir(), ws: ws, conv: "perf"}
	e.transcript = filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(e.transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		p := filepath.Join(ws, "pkg", fmt.Sprintf("mod%02d", i/8), fmt.Sprintf("file%d.go", i%8))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf("package mod%02d\n\nfunc F%d() int { return %d }\n", i/8, i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.git("init", "-q")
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
	return append(os.Environ(), "AGYX_DATA_DIR="+e.data, "HOME="+e.home, "USERPROFILE="+e.home,
		"AGYX_CONFIG="+filepath.Join(e.data, "none.toml"), "AGYX_PRETOOL_BUDGET_MS=")
}

func (e *env) run(args ...string) string {
	e.t.Helper()
	cmd := exec.Command(agyx, args...)
	cmd.Env = e.environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("agy-x %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (e *env) shutdown() {
	cmd := exec.Command(agyx, "ctl", "shutdown")
	cmd.Env = e.environ()
	_ = cmd.Run()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(e.data, "run", "daemon.pid")); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	if b, err := os.ReadFile(filepath.Join(e.data, "run", "daemon.pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	}
}

func (e *env) input(extra map[string]any) []byte {
	m := map[string]any{"conversationId": e.conv, "workspacePaths": []string{e.ws}, "cwd": e.ws,
		"transcriptPath": e.transcript, "modelName": "gemini-test-pro"}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// hook runs one hook process and returns its output and wall time.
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
		e.t.Fatalf("hook %s: %v\n%s", event, err, stderr.String())
	}
	out := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(out) || len(out) == 0 || out[0] != '{' {
		e.t.Fatalf("hook %s printed %q", event, stdout.String())
	}
	return out, took
}

// rss returns the daemon's resident size and its high-water mark as it
// reports them.
func (e *env) rss() (cur, peak uint64) {
	e.t.Helper()
	var st protocol.StatusResult
	if err := json.Unmarshal([]byte(e.run("ctl", "--json", "status")), &st); err != nil {
		e.t.Fatalf("ctl status: %v", err)
	}
	return st.RSSBytes, st.PeakRSSBytes
}

// transcriptWriter appends synthetic steps in the host's JSONL shape.
type transcriptWriter struct {
	f     *os.File
	idx   int
	clock time.Time
	rng   *rand.Rand
}

func (w *transcriptWriter) emit(m map[string]any) {
	m["step_index"] = w.idx
	m["created_at"] = w.clock.Format(time.RFC3339)
	if _, ok := m["status"]; !ok {
		m["status"] = "DONE"
	}
	b, _ := json.Marshal(m)
	_, _ = w.f.Write(append(b, '\n'))
	w.idx++
	w.clock = w.clock.Add(time.Duration(1+w.rng.Intn(4)) * time.Second)
}

func (w *transcriptWriter) user(text string) {
	w.emit(map[string]any{"source": "USER_EXPLICIT", "type": "USER_INPUT", "content": "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"})
}

func (w *transcriptWriter) planner(prompt int, calls []map[string]any) {
	cache := prompt - 200 - w.rng.Intn(400)
	w.emit(map[string]any{"source": "MODEL", "type": "PLANNER_RESPONSE", "model": "gemini-test-pro",
		"input_tokens": prompt - cache, "cache_read_tokens": cache, "output_tokens": 50 + w.rng.Intn(800),
		"thinking": strings.Repeat("The handler validates the request and stores the record. ", 1+w.rng.Intn(6)), "tool_calls": calls})
}

func (w *transcriptWriter) output(body string) {
	w.emit(map[string]any{"source": "MODEL", "type": "GENERIC",
		"content": "Created At: " + w.clock.Format(time.RFC3339) + "\nCompleted At: " + w.clock.Add(time.Second).Format(time.RFC3339) + "\n" + body})
}

type call struct {
	name string
	args map[string]any
	want string // expected PreToolUse decision; "" = any allow-ish answer
}

func pct(v []time.Duration, p float64) time.Duration {
	if len(v) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := int(math.Ceil(float64(len(s))*p)) - 1 // nearest rank
	if i < 0 {
		i = 0
	}
	if i >= len(s) {
		i = len(s) - 1
	}
	return s[i]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2f ms", float64(d)/float64(time.Millisecond)) }

// TestHookLatencyAndDaemonMemory drives a realistic session: a large
// transcript the daemon catches up on, then turns of PreInvocation and
// PreToolUse/PostToolUse pairs while the transcript grows, as the host
// produces them (one hook at a time).
func TestHookLatencyAndDaemonMemory(t *testing.T) {
	e := newEnv(t)
	rng := rand.New(rand.NewSource(7))
	f, err := os.OpenFile(e.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := &transcriptWriter{f: f, clock: time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), rng: rng}

	// History before the daemon first sees the conversation.
	history := 15000
	if s := os.Getenv("AGYX_PERF_HISTORY"); s != "" {
		history, _ = strconv.Atoi(s)
	}
	prompt := 6000
	w.emit(map[string]any{"source": "SYSTEM", "type": "SYSTEM_MESSAGE", "content": "<SYSTEM_MESSAGE>\nWorkspace.\n</SYSTEM_MESSAGE>"})
	for w.idx < history {
		if w.idx%200 == 1 {
			w.user(fmt.Sprintf("Continue with step %d of the migration.", w.idx/200))
			continue
		}
		p := filepath.Join(e.ws, "pkg", fmt.Sprintf("mod%02d", rng.Intn(5)), fmt.Sprintf("file%d.go", rng.Intn(8)))
		prompt += 300 + rng.Intn(1500)
		if prompt > 900000 {
			prompt = 12000
		}
		w.planner(prompt, []map[string]any{{"name": "view_file", "args": map[string]any{"AbsolutePath": p}}})
		w.output("Showing lines 1-3 of 3\n" + strings.Repeat("1: package mod\n", 20+rng.Intn(200)))
	}
	fi, _ := f.Stat()
	t.Logf("synthetic history: %d steps, %.1f MiB", w.idx, float64(fi.Size())/(1<<20))

	coldStart := time.Now()
	e.hook("SessionStart", e.input(nil))
	t.Logf("cold SessionStart with the history: %v", time.Since(coldStart).Round(time.Millisecond))

	commands := []call{
		{name: "run_command", args: map[string]any{"CommandLine": "ls -la"}},
		{name: "run_command", args: map[string]any{"CommandLine": "go test ./..."}},
		{name: "run_command", args: map[string]any{"CommandLine": "git status --short"}},
		{name: "run_command", args: map[string]any{"CommandLine": "git push --force origin main"}, want: protocol.DecisionForceAsk},
		{name: "run_command", args: map[string]any{"CommandLine": "rm -rf /"}, want: protocol.DecisionDeny},
	}
	turns := 60
	if s := os.Getenv("AGYX_PERF_TURNS"); s != "" {
		turns, _ = strconv.Atoi(s)
	}
	var pre, post, inv []time.Duration
	var preHot, preIdle []time.Duration // within a turn / first after the think time
	var rssMax, rssPeak uint64
	sample := func() {
		cur, peak := e.rss()
		rssMax, rssPeak = max(rssMax, cur), max(rssPeak, peak)
	}
	sample()
	const warm = 10
	n := 0
	// The host calls the model between PreInvocation and the first tool
	// call; the turn checkpoint PreInvocation starts runs meanwhile. A
	// conservative time to a first tool call (fast models take longer).
	think := 200 * time.Millisecond
	if s := os.Getenv("AGYX_PERF_THINK_MS"); s != "" {
		v, _ := strconv.Atoi(s)
		think = time.Duration(v) * time.Millisecond
	}
	for turn := 0; turn < turns; turn++ {
		w.user(fmt.Sprintf("Turn %d: update the handlers.", turn))
		_, took := e.hook("PreInvocation", e.input(map[string]any{"invocationNum": turn, "initialNumSteps": w.idx}))
		inv = append(inv, took)
		time.Sleep(think)
		for k := 0; k < 8; k++ {
			var c call
			switch r := rng.Intn(10); {
			case r < 4:
				c = commands[rng.Intn(len(commands))]
			case r < 7:
				c = call{name: "view_file", args: map[string]any{"AbsolutePath": filepath.Join(e.ws, "pkg", "mod00", fmt.Sprintf("file%d.go", rng.Intn(8)))}}
			default:
				p := filepath.Join(e.ws, "pkg", fmt.Sprintf("mod%02d", rng.Intn(5)), fmt.Sprintf("file%d.go", rng.Intn(8)))
				c = call{name: "replace_file_content", args: map[string]any{"TargetFile": p, "ReplacementChunks": []map[string]any{{"TargetContent": "return", "ReplacementContent": "return"}}}}
			}
			args := map[string]any{}
			for k, v := range c.args {
				args[k] = v
			}
			if c.name == "run_command" {
				args["Cwd"] = e.ws
			}
			id := fmt.Sprintf("call-%d-%d", turn, k)
			step := w.idx
			prompt += 300 + rng.Intn(1500)
			w.planner(prompt, []map[string]any{{"name": c.name, "args": args}})
			raw, took := e.hook("PreToolUse", e.input(map[string]any{"toolCall": map[string]any{"id": id, "name": c.name, "args": args}, "stepIdx": step}))
			var out protocol.PreToolUseOutput
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			if c.want != "" && out.Decision != c.want {
				t.Fatalf("%s %v: decision %q (%s), want %q", c.name, c.args, out.Decision, out.Reason, c.want)
			}
			if n >= warm {
				pre = append(pre, took)
				if k == 0 {
					preIdle = append(preIdle, took)
				} else {
					preHot = append(preHot, took)
				}
			}
			n++
			if out.Decision == protocol.DecisionDeny || out.Decision == protocol.DecisionForceAsk {
				continue
			}
			w.output("Command exited with code 0.\n\nCommand output: \n" + strings.Repeat("ok  \tpkg/mod\t0.01s\n", 5+rng.Intn(300)))
			_, took = e.hook("PostToolUse", e.input(map[string]any{"toolCall": map[string]any{"id": id, "name": c.name, "args": args}, "stepIdx": step}))
			post = append(post, took)
		}
		if turn%10 == 9 {
			sample()
		}
	}
	sample()

	// Worst case: a mutating call right after PreInvocation waits for the
	// turn checkpoint (bounded by the daemon's preToolCheckpointWait), so the
	// snapshot precedes the change. Measured apart; bound: the 150 ms budget.
	e.conv = "perf-b2b"
	var b2b []time.Duration
	for turn := 0; turn < 10; turn++ {
		w.user(fmt.Sprintf("Quick turn %d.", turn))
		e.hook("PreInvocation", e.input(map[string]any{"invocationNum": turn, "initialNumSteps": w.idx}))
		_, took := e.hook("PreToolUse", e.input(map[string]any{"toolCall": map[string]any{"id": fmt.Sprintf("b2b-%d", turn), "name": "run_command",
			"args": map[string]any{"CommandLine": "go test ./...", "Cwd": e.ws}}}))
		b2b = append(b2b, took)
	}
	e.conv = "perf"

	// The floor: a process that starts, prints and exits; hot, and after
	// the same idle gap as the first call of a turn.
	var floor, floorIdle []time.Duration
	for i := 0; i < 40; i++ {
		start := time.Now()
		e.run("version")
		if i >= 5 {
			floor = append(floor, time.Since(start))
		}
	}
	for i := 0; i < 20; i++ {
		time.Sleep(think)
		start := time.Now()
		e.run("version")
		floorIdle = append(floorIdle, time.Since(start))
	}

	t.Logf("PreToolUse end to end (%d calls): p50 %s, p95 %s, p99 %s, max %s", len(pre), ms(pct(pre, .5)), ms(pct(pre, .95)), ms(pct(pre, .99)), ms(pct(pre, 1)))
	t.Logf("  within a turn (%d): p50 %s, p99 %s; first after the think time (%d): p50 %s, p99 %s", len(preHot), ms(pct(preHot, .5)), ms(pct(preHot, .99)), len(preIdle), ms(pct(preIdle, .5)), ms(pct(preIdle, .99)))
	t.Logf("PostToolUse end to end (%d calls): p50 %s, p99 %s", len(post), ms(pct(post, .5)), ms(pct(post, .99)))
	t.Logf("PreInvocation end to end (%d calls): p50 %s, p99 %s", len(inv), ms(pct(inv, .5)), ms(pct(inv, .99)))
	t.Logf("process floor (`agy-x version`): p50 %s, p99 %s; after the think time: p50 %s, p99 %s", ms(pct(floor, .5)), ms(pct(floor, .99)), ms(pct(floorIdle, .5)), ms(pct(floorIdle, .99)))
	t.Logf("daemon resident size: max sampled %.1f MiB, high-water mark %.1f MiB", float64(rssMax)/(1<<20), float64(rssPeak)/(1<<20))
	t.Logf("mutating PreToolUse right after PreInvocation (%d): p50 %s, max %s", len(b2b), ms(pct(b2b, .5)), ms(pct(b2b, 1)))

	// The daemon's own handling time, from its hook_events table (skipping
	// the same warm PreToolUse calls excluded from pre above).
	e.shutdown()
	side := daemonLatencies(t, filepath.Join(e.data, "agy-x.db"), warm)
	for _, ev := range []string{"PreToolUse", "PreToolUse/run_command", "PreToolUse/view_file", "PreToolUse/replace_file_content", "PostToolUse", "PreInvocation", "SessionStart"} {
		v := side[ev]
		t.Logf("daemon side %s (%d): p50 %s, p99 %s, max %s", ev, len(v), ms(pct(v, .5)), ms(pct(v, .99)), ms(pct(v, 1)))
	}

	if p := pct(side["PreToolUse"], .99); p >= budgetP99 {
		t.Errorf("daemon-side PreToolUse p99 %s, budget %s", ms(p), ms(budgetP99))
	}
	// End to end, within a turn (the CPU is busy, as while the host
	// streams the model's answer).
	wall := budgetP99
	if s := os.Getenv("AGYX_PERF_P99_MS"); s != "" {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("AGYX_PERF_P99_MS=%q", s)
		}
		wall = time.Duration(v * float64(time.Millisecond))
	}
	if p := pct(preHot, .99); p >= wall {
		t.Errorf("end-to-end PreToolUse p99 within a turn %s, bound %s (process floor p99 %s)", ms(p), ms(wall), ms(pct(floor, .99)))
	}
	// After an idle gap the OS's process start itself slows down (on macOS
	// a bare `agy-x version` goes from ~7 to ~20 ms); what agy-x adds on
	// top of a bare process start must stay small in both regimes.
	const overhead = 5 * time.Millisecond
	if d := pct(preHot, .5) - pct(floor, .5); d >= overhead {
		t.Errorf("PreToolUse adds %s over a bare process start (p50), bound %s", ms(d), ms(overhead))
	}
	if d := pct(preIdle, .5) - pct(floorIdle, .5); d >= overhead {
		t.Errorf("after the think time PreToolUse adds %s over a bare process start (p50), bound %s", ms(d), ms(overhead))
	}
	if p := pct(b2b, 1); p >= 150*time.Millisecond {
		t.Errorf("a mutating PreToolUse right after PreInvocation took %s, budget 150 ms", ms(p))
	}
	// The high-water mark covers the catch-up and every hook, not just the
	// samples; where it is unknown the samples stand in.
	worst := max(rssPeak, rssMax)
	if worst == 0 {
		t.Log("resident size not available on this platform")
	} else if worst >= budgetRSSMiB<<20 {
		t.Errorf("daemon resident size reached %.1f MiB, budget %d MiB", float64(worst)/(1<<20), budgetRSSMiB)
	}
}

func daemonLatencies(t *testing.T, path string, skipPreTool int) map[string][]time.Duration {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if os.Getenv("AGYX_PERF_DEBUG") != "" {
		r, _ := db.Query(`SELECT id, event, tool_name, decision, latency_us FROM hook_events WHERE conversation_id = 'perf' ORDER BY id`)
		prev := ""
		for r.Next() {
			var id, us int64
			var ev, tool, dec string
			_ = r.Scan(&id, &ev, &tool, &dec, &us)
			if us > 5000 {
				t.Logf("slow #%d %s %s %s %d us (after %s)", id, ev, tool, dec, us, prev)
			}
			prev = ev + "/" + tool
		}
		r.Close()
	}
	rows, err := db.Query(`SELECT event, tool_name, latency_us FROM hook_events WHERE conversation_id = 'perf' ORDER BY id`)
	if err != nil {
		t.Fatalf("read hook_events: %v", err)
	}
	defer rows.Close()
	out := map[string][]time.Duration{}
	seenPre := 0
	for rows.Next() {
		var ev, tool string
		var us int64
		if err := rows.Scan(&ev, &tool, &us); err != nil {
			t.Fatal(err)
		}
		if ev == "PreToolUse" {
			seenPre++
			if seenPre <= skipPreTool {
				continue
			}
			out[ev+"/"+tool] = append(out[ev+"/"+tool], time.Duration(us)*time.Microsecond)
		}
		out[ev] = append(out[ev], time.Duration(us)*time.Microsecond)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
