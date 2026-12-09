// Package doctor diagnoses an agy-x installation: the plugin layout, the
// data directory, leftover run files, the daemon and its endpoint, the
// database, git, the OS sandbox, the workspace configuration, rule bridge
// sources, worktrees, language servers and recent fail-closed alerts.
//
// Every check reports ok, warn, fail or skip with a hint. With Fix, a check
// that is not ok and has a safe repair applies it and runs again; the
// report keeps what the repair did. Nothing a user decides is repaired
// (trusting a workspace config, deleting unrecorded worktree directories or
// branches). Without Fix, doctor creates no directory and changes no file;
// the one side effect is starting the daemon when it is not running, as any
// hook would.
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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/bridge"
	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/daemon"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// Status is a check outcome.
type Status string

// Check outcomes, best to worst.
const (
	OK   Status = "ok"
	Skip Status = "skip"
	Warn Status = "warn"
	Fail Status = "fail"
)

func (s Status) rank() int {
	switch s {
	case Fail:
		return 3
	case Warn:
		return 2
	case Skip:
		return 1
	}
	return 0
}

// Check is one diagnostic.
type Check struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status Status `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Hint says how to resolve a warn or fail.
	Hint string `json:"hint,omitempty"`
	// Fixed says what --fix did; the status is the re-run's.
	Fixed string `json:"fixed,omitempty"`
}

// Report is the result of Run.
type Report struct {
	Version   string  `json:"version"`
	DataDir   string  `json:"dataDir"`
	Workspace string  `json:"workspace,omitempty"`
	Fix       bool    `json:"fix"`
	Checks    []Check `json:"checks"`
}

// Failed reports whether any check failed (doctor exits 1).
func (r *Report) Failed() bool {
	for _, c := range r.Checks {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

// Counts returns the number of checks per status.
func (r *Report) Counts() map[Status]int {
	m := map[Status]int{}
	for _, c := range r.Checks {
		m[c.Status]++
	}
	return m
}

// Options configures Run.
type Options struct {
	Fix bool
	// Workspace is the workspace root to check ("" = none).
	Workspace string
	// DataDir overrides the resolved data directory (paths.DataDirPath).
	DataDir string
	// PluginRoot overrides paths.PluginRoot ("" there = not installed).
	PluginRoot string
	// PluginRootSet makes an empty PluginRoot mean "not installed" instead
	// of "resolve it" (tests).
	PluginRootSet bool
	// Exe is the agy-x binary (paths.Executable); it also starts the daemon.
	Exe string
	// NoSpawn never starts a daemon (tests, or a caller that must not).
	NoSpawn bool
	// Timeout bounds each daemon call (default 15 s; the database check
	// reads the whole file).
	Timeout time.Duration
	// Now is the clock (tests).
	Now func() time.Time
}

// env is the state the checks share.
type env struct {
	o       Options
	data    string
	dataErr error
	layout  *paths.Layout
	exe     string

	ping     *protocol.PingResult
	pingErr  error
	started  bool // doctor started the daemon
	diag     *protocol.DoctorResult
	diagErr  error
	loaded   *config.Loaded
	loadErr  error
	loadDone bool
}

type checkFn struct {
	id, title string
	fixable   bool
	run       func(ctx context.Context, e *env, fix bool) Check
}

var checks = []checkFn{
	{"binary", "agy-x binary", false, checkBinary},
	{"plugin", "plugin layout", false, checkPlugin},
	{"datadir", "data directory", true, checkDataDir},
	{"runfiles", "stale run files", true, checkRunFiles},
	{"daemon", "daemon", true, checkDaemon},
	{"ipc", "IPC endpoint permissions", true, checkIPC},
	{"store", "database", true, checkStore},
	{"git", "git", false, checkGit},
	{"sandbox", "OS sandbox", false, checkSandbox},
	{"config", "configuration", false, checkConfig},
	{"bridge", "rule bridge sources", false, checkBridge},
	{"worktrees", "worktrees", true, checkWorktrees},
	{"lsp", "language servers", false, checkLSP},
	{"alerts", "recent alerts", false, checkAlerts},
}

// Run runs every check in order.
func Run(ctx context.Context, o Options) *Report {
	if o.Timeout <= 0 {
		o.Timeout = 15 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	e := &env{o: o}
	e.data, e.dataErr = o.DataDir, nil
	if e.data == "" {
		e.data, e.dataErr = paths.DataDirPath()
	}
	if e.dataErr == nil {
		e.layout = paths.Plan(e.data)
	}
	e.exe = o.Exe
	if e.exe == "" {
		e.exe, _ = paths.Executable()
	}
	r := &Report{Version: buildinfo.String(), DataDir: e.data, Workspace: o.Workspace, Fix: o.Fix}
	for _, c := range checks {
		res := c.run(ctx, e, false)
		if o.Fix && c.fixable && (res.Status == Warn || res.Status == Fail) {
			fixed := c.run(ctx, e, true)
			e.invalidate()
			res = c.run(ctx, e, false)
			res.Fixed = fixed.Fixed
			if res.Fixed == "" && fixed.Detail != "" && fixed.Status == Fail {
				res.Fixed = "fix failed: " + fixed.Detail
			}
		}
		res.ID, res.Title = c.id, c.title
		r.Checks = append(r.Checks, res)
	}
	return r
}

// invalidate drops cached daemon and config state after a repair.
func (e *env) invalidate() {
	e.ping, e.pingErr = nil, nil
	e.diag, e.diagErr = nil, nil
	e.loaded, e.loadErr, e.loadDone = nil, nil, false
}

func (e *env) dataExists() bool {
	if e.dataErr != nil {
		return false
	}
	fi, err := os.Stat(e.data)
	return err == nil && fi.IsDir()
}

func (e *env) client(spawn bool) *client.Client {
	return &client.Client{Layout: e.layout, Exe: e.exe, NoSpawn: !spawn, SpawnWindow: 5 * time.Second}
}

// daemonPing pings the daemon without starting it (cached).
func (e *env) daemonPing(ctx context.Context) (*protocol.PingResult, error) {
	if e.ping != nil || e.pingErr != nil {
		return e.ping, e.pingErr
	}
	if !e.dataExists() {
		e.pingErr = errors.New("no data directory")
		return nil, e.pingErr
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var p protocol.PingResult
	if err := ipc.CallOnce(ctx, e.layout.Endpoint(), protocol.MethodPing, nil, &p); err != nil {
		e.pingErr = err
		return nil, err
	}
	e.ping = &p
	return e.ping, nil
}

// doctor asks the daemon for its checks (cached unless fix).
func (e *env) doctor(ctx context.Context, fix bool) (*protocol.DoctorResult, error) {
	if !fix && (e.diag != nil || e.diagErr != nil) {
		return e.diag, e.diagErr
	}
	if _, err := e.daemonPing(ctx); err != nil {
		return nil, fmt.Errorf("the daemon is not running: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, e.o.Timeout)
	defer cancel()
	var res protocol.DoctorResult
	err := ipc.CallOnce(ctx, e.layout.Endpoint(), protocol.MethodDoctor, protocol.DoctorParams{Workspace: e.o.Workspace, Fix: fix}, &res)
	if fix {
		return &res, err
	}
	if err != nil {
		e.diagErr = err
		return nil, err
	}
	e.diag = &res
	return e.diag, nil
}

// config loads the merged configuration for the workspace (cached).
func (e *env) config() (*config.Loaded, error) {
	if !e.loadDone {
		e.loaded, e.loadErr = config.Load(e.o.Workspace)
		e.loadDone = true
	}
	return e.loaded, e.loadErr
}

// --- checks -------------------------------------------------------------------

func checkBinary(_ context.Context, e *env, _ bool) Check {
	c := Check{Status: OK, Detail: buildinfo.String()}
	if e.exe != "" {
		c.Detail += " at " + e.exe
	}
	return c
}

// hookEvents are the events agy-x registers hooks for.
var hookEvents = []string{"SessionStart", "PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse", "Stop"}

func checkPlugin(_ context.Context, e *env, _ bool) Check {
	root := e.o.PluginRoot
	if root == "" && !e.o.PluginRootSet {
		root = paths.PluginRoot()
	}
	if root == "" {
		return Check{Status: Warn, Detail: "this binary is not inside an installed plugin (no .antigravity-plugin/plugin.json next to its bin/ directory)",
			Hint: "run the agy-x of the installed plugin, or set PLUGIN_ROOT to the plugin directory"}
	}
	var problems, warnings []string
	var meta struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := readJSON(filepath.Join(root, ".antigravity-plugin", "plugin.json"), &meta); err != nil {
		problems = append(problems, err.Error())
	} else {
		if meta.Name != "agy-x" {
			problems = append(problems, fmt.Sprintf("plugin.json names %q, not agy-x", meta.Name))
		}
		if v := strings.TrimPrefix(buildinfo.Version, "v"); meta.Version != v && !strings.HasPrefix(v, meta.Version+"-") {
			warnings = append(warnings, fmt.Sprintf("plugin.json version %s, binary %s", meta.Version, buildinfo.Version))
		}
	}
	problems = append(problems, hookProblems(filepath.Join(root, "hooks.json"))...)
	problems = append(problems, mcpProblems(filepath.Join(root, "mcp_config.json"))...)
	bin := filepath.Join(root, "bin", "agy-x"+exeSuffix())
	if fi, err := os.Stat(bin); err != nil {
		problems = append(problems, "bin/agy-x"+exeSuffix()+" is missing")
	} else if e.exe != "" {
		if self, err := os.Stat(e.exe); err == nil && !os.SameFile(fi, self) {
			warnings = append(warnings, "the plugin's bin/agy-x"+exeSuffix()+" is not the binary running doctor ("+e.exe+")")
		}
	}
	switch {
	case len(problems) > 0:
		return Check{Status: Fail, Detail: root + ": " + strings.Join(append(problems, warnings...), "; "),
			Hint: "reinstall the plugin; the hooks and MCP server must run bin/agy-x"}
	case len(warnings) > 0:
		return Check{Status: Warn, Detail: root + ": " + strings.Join(warnings, "; "), Hint: "reinstall the plugin so its files and binary match"}
	}
	return Check{Status: OK, Detail: root + ": plugin.json, hooks.json (" + strconv.Itoa(len(hookEvents)) + " events) and mcp_config.json run bin/agy-x"}
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: invalid JSON: %w", filepath.Base(path), err)
	}
	return nil
}

// hookCommand matches a hooks.json command that runs this plugin's binary
// for event: `"bin/agy-x" hook <event>` (quotes and ./ optional).
func hookCommand(cmd, event string) bool {
	f := strings.Fields(strings.ReplaceAll(cmd, `"`, " "))
	if len(f) < 3 {
		return false
	}
	bin := strings.TrimPrefix(filepath.ToSlash(f[0]), "./")
	bin = strings.TrimSuffix(bin, ".exe")
	return (bin == "bin/agy-x" || strings.HasSuffix(bin, "/bin/agy-x")) && f[1] == "hook" && f[2] == event
}

func hookProblems(path string) []string {
	var doc map[string]map[string][]struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"hooks"`
	}
	if err := readJSON(path, &doc); err != nil {
		return []string{err.Error()}
	}
	events := doc["agy-x"]
	if events == nil {
		return []string{`hooks.json has no "agy-x" hook group`}
	}
	var out []string
	for _, ev := range hookEvents {
		ok := false
		for _, entry := range events[ev] {
			if hookCommand(entry.Command, ev) {
				ok = true
			}
			for _, h := range entry.Hooks {
				if hookCommand(h.Command, ev) {
					ok = true
				}
			}
		}
		if !ok {
			out = append(out, "hooks.json does not run `bin/agy-x hook "+ev+"`")
		}
	}
	return out
}

func mcpProblems(path string) []string {
	var doc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := readJSON(path, &doc); err != nil {
		return []string{err.Error()}
	}
	for _, s := range doc.MCPServers {
		bin := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(s.Command), "./"), ".exe")
		if (bin == "bin/agy-x" || strings.HasSuffix(bin, "/bin/agy-x")) && slices.Contains(s.Args, "mcp-server") {
			return nil
		}
	}
	return []string{"mcp_config.json has no server running `bin/agy-x mcp-server`"}
}

func checkDataDir(_ context.Context, e *env, fix bool) Check {
	if e.dataErr != nil {
		return Check{Status: Fail, Detail: e.dataErr.Error(), Hint: "set AGYX_DATA_DIR to a writable directory"}
	}
	fi, err := os.Stat(e.data)
	if errors.Is(err, os.ErrNotExist) {
		if fix {
			if err := os.MkdirAll(e.data, 0o700); err != nil {
				return Check{Status: Fail, Detail: err.Error()}
			}
			return Check{Status: OK, Fixed: "created " + e.data + " (0700)"}
		}
		return Check{Status: Warn, Detail: e.data + " does not exist yet; the daemon creates it on first use", Hint: "agy-x doctor --fix creates it"}
	}
	if err != nil {
		return Check{Status: Fail, Detail: err.Error()}
	}
	if !fi.IsDir() {
		return Check{Status: Fail, Detail: e.data + " is not a directory", Hint: "remove it or point AGYX_DATA_DIR elsewhere"}
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		if fix {
			if err := os.Chmod(e.data, 0o700); err != nil {
				return Check{Status: Fail, Detail: err.Error()}
			}
			return Check{Status: OK, Fixed: fmt.Sprintf("chmod 0700 %s (was %04o)", e.data, fi.Mode().Perm())}
		}
		return Check{Status: Warn, Detail: fmt.Sprintf("%s is accessible to other users (mode %04o)", e.data, fi.Mode().Perm()), Hint: "agy-x doctor --fix sets 0700"}
	}
	f, err := os.CreateTemp(e.data, ".doctor-*")
	if err != nil {
		return Check{Status: Fail, Detail: e.data + " is not writable: " + err.Error(), Hint: "fix its ownership or permissions"}
	}
	name := f.Name()
	f.Close()
	if err := os.Remove(name); err != nil {
		return Check{Status: Warn, Detail: "could not remove the write probe " + name + ": " + err.Error()}
	}
	return Check{Status: OK, Detail: e.data + " is private and writable"}
}

// staleRunFiles returns the pid file and socket left behind by a daemon
// that is no longer running. It reports nothing while a daemon holds (or
// is taking) the single-instance lock. release is non-nil when the lock
// was taken (hold it while removing the files).
func staleRunFiles(e *env) (files []string, release func(), err error) {
	if _, err := os.Stat(e.layout.Lock); err == nil {
		rel, lerr := daemon.TryLock(e.layout.Lock)
		if errors.Is(lerr, daemon.ErrAlreadyRunning) {
			return nil, nil, nil
		}
		if lerr != nil {
			return nil, nil, lerr
		}
		release = rel
	}
	if b, err := os.ReadFile(e.layout.PIDFile); err == nil {
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if release != nil || !proc.Alive(pid) {
			files = append(files, e.layout.PIDFile)
		}
	}
	if e.layout.Socket != "" {
		if fi, err := os.Lstat(e.layout.Socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			c, derr := ipc.Dial(ctx, e.layout.Socket)
			cancel()
			if derr == nil {
				c.Close()
			} else {
				files = append(files, e.layout.Socket)
			}
		}
	}
	return files, release, nil
}

func checkRunFiles(_ context.Context, e *env, fix bool) Check {
	if !e.dataExists() {
		return Check{Status: Skip, Detail: "no data directory"}
	}
	files, release, err := staleRunFiles(e)
	if release != nil {
		defer release()
	}
	if err != nil {
		return Check{Status: Warn, Detail: "could not take the daemon lock to inspect run files: " + err.Error()}
	}
	if len(files) == 0 {
		return Check{Status: OK, Detail: "none"}
	}
	if fix {
		var removed, failed []string
		for _, f := range files {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				failed = append(failed, f+": "+err.Error())
			} else {
				removed = append(removed, f)
			}
		}
		if len(failed) > 0 {
			return Check{Status: Fail, Detail: strings.Join(failed, "; ")}
		}
		return Check{Status: OK, Fixed: "removed " + strings.Join(removed, ", ")}
	}
	return Check{Status: Warn, Detail: "left by a daemon that is no longer running: " + strings.Join(files, ", "),
		Hint: "harmless (the next daemon replaces them); agy-x doctor --fix removes them"}
}

func checkDaemon(ctx context.Context, e *env, fix bool) Check {
	if !e.dataExists() {
		return Check{Status: Skip, Detail: "no data directory; the daemon starts on first use"}
	}
	p, err := e.daemonPing(ctx)
	if err != nil {
		if !ipc.IsUnavailable(err) && !errors.Is(err, context.DeadlineExceeded) {
			return Check{Status: Fail, Detail: "the daemon endpoint answers with an error: " + err.Error(), Hint: "see " + e.layout.DaemonLog}
		}
		if e.o.NoSpawn {
			return Check{Status: OK, Detail: "not running; it starts on demand"}
		}
		// Start it the way a hook would: this verifies auto-spawn and lets
		// the daemon-side checks run.
		c := e.client(true)
		sctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		var np protocol.PingResult
		if err := c.Call(sctx, protocol.MethodPing, nil, &np); err != nil {
			return Check{Status: Fail, Detail: "not running, and it could not be started: " + err.Error(), Hint: "run `agy-x daemon --foreground` to see why; logs in " + e.layout.DaemonLog}
		}
		e.started = true
		e.ping, e.pingErr = &np, nil
		p = &np
	}
	if p.Version != buildinfo.Version || p.ProtocolVersion != buildinfo.ProtocolVersion {
		detail := fmt.Sprintf("daemon pid %d runs %s (protocol %d), this binary is %s (protocol %d)", p.PID, p.Version, p.ProtocolVersion, buildinfo.Version, buildinfo.ProtocolVersion)
		if fix {
			if err := e.restartDaemon(ctx); err != nil {
				return Check{Status: Fail, Detail: detail + "; restart failed: " + err.Error()}
			}
			return Check{Status: OK, Fixed: "restarted the stale daemon (was pid " + strconv.Itoa(p.PID) + ")"}
		}
		return Check{Status: Fail, Detail: detail, Hint: "agy-x doctor --fix restarts it (or `agy-x ctl shutdown`)"}
	}
	var st protocol.StatusResult
	sctx, cancel := context.WithTimeout(ctx, e.o.Timeout)
	defer cancel()
	if err := ipc.CallOnce(sctx, e.layout.Endpoint(), protocol.MethodStatus, nil, &st); err != nil {
		return Check{Status: Fail, Detail: "daemon.status: " + err.Error()}
	}
	detail := fmt.Sprintf("pid %d, %s, up %s, RSS %.1f MiB", st.PID, st.Version, (time.Duration(st.UptimeSec) * time.Second).String(), float64(st.RSSBytes)/(1<<20))
	if e.started {
		detail = "was not running; started it for these checks (it exits when idle): " + detail
	}
	if d, err := e.doctor(ctx, false); err == nil && d.MaxRSSMB > 0 && st.RSSBytes > uint64(d.MaxRSSMB)<<20 {
		return Check{Status: Warn, Detail: fmt.Sprintf("%s, above the %d MiB budget", detail, d.MaxRSSMB),
			Hint: "the daemon sheds caches above the budget; `agy-x ctl shutdown` restarts it fresh"}
	}
	return Check{Status: OK, Detail: detail}
}

// restartDaemon stops the running daemon and starts this binary's.
func (e *env) restartDaemon(ctx context.Context) error {
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = ipc.CallOnce(sctx, e.layout.Endpoint(), protocol.MethodShutdown, map[string]string{"reason": "doctor --fix: version mismatch"}, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		pctx, pcancel := context.WithTimeout(ctx, 300*time.Millisecond)
		err := ipc.CallOnce(pctx, e.layout.Endpoint(), protocol.MethodPing, nil, nil)
		pcancel()
		if err != nil && ipc.IsUnavailable(err) {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the old daemon did not stop within 10s")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if e.o.NoSpawn {
		return nil
	}
	c := e.client(true)
	cctx, ccancel := context.WithTimeout(ctx, 6*time.Second)
	defer ccancel()
	var p protocol.PingResult
	if err := c.Call(cctx, protocol.MethodPing, nil, &p); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if p.Version != buildinfo.Version {
		return fmt.Errorf("the restarted daemon still reports %s", p.Version)
	}
	return nil
}

func checkIPC(ctx context.Context, e *env, fix bool) Check {
	if _, err := e.daemonPing(ctx); err != nil {
		return Check{Status: Skip, Detail: "the daemon is not running"}
	}
	return checkEndpoint(e.layout, fix)
}

func checkStore(ctx context.Context, e *env, fix bool) Check {
	if !e.dataExists() {
		return Check{Status: Skip, Detail: "no data directory"}
	}
	if _, err := os.Stat(e.layout.DB); errors.Is(err, os.ErrNotExist) {
		return Check{Status: OK, Detail: "no database yet; the daemon creates it"}
	}
	quarantined := store.Quarantined(e.layout.DB)
	d, err := e.doctor(ctx, fix)
	if err != nil {
		// Without the daemon only the file's header can be read safely.
		if herr := store.CheckHeader(e.layout.DB); herr != nil {
			return Check{Status: Fail, Detail: herr.Error(),
				Hint: "start the daemon (any hook, or `agy-x doctor` without --no-spawn): it moves a damaged database aside and creates a new one"}
		}
		return Check{Status: Skip, Detail: "needs the daemon: " + err.Error()}
	}
	var h store.Health
	if len(d.Store) > 0 {
		if err := json.Unmarshal(d.Store, &h); err != nil {
			return Check{Status: Fail, Detail: "undecodable store report: " + err.Error()}
		}
	}
	var fixed string
	if h.FTSRebuilt {
		fixed = "rebuilt the memory search index"
	}
	if d.StoreError != "" {
		return Check{Status: Fail, Detail: d.StoreError, Fixed: fixed, Hint: "stop the daemon and move " + e.layout.DB + " aside; agy-x recreates it (memories and indexes are lost, checkpoints stay in the shadow repositories)"}
	}
	c := Check{Status: OK}
	var bad, warn []string
	if h.Integrity != "ok" {
		bad = append(bad, "integrity_check: "+h.Integrity)
	}
	if !h.FTS5 {
		bad = append(bad, "FTS5 or the memory search index is missing")
	}
	if h.FTSError != "" {
		bad = append(bad, "memory search index: "+h.FTSError)
	}
	switch {
	case h.Schema > h.LatestSchema:
		bad = append(bad, fmt.Sprintf("schema %d is newer than this binary's %d (a newer agy-x wrote it)", h.Schema, h.LatestSchema))
	case h.Schema < h.LatestSchema:
		warn = append(warn, fmt.Sprintf("schema %d, migrations up to %d apply at the next daemon start", h.Schema, h.LatestSchema))
	}
	if !strings.EqualFold(h.JournalMode, "wal") {
		warn = append(warn, "journal mode "+h.JournalMode+", expected wal")
	}
	if n := len(quarantined); n > 0 {
		warn = append(warn, fmt.Sprintf("%d damaged database(s) were moved aside, latest %s (see the alerts; delete them once inspected)", n, quarantined[n-1]))
	}
	c.Detail = fmt.Sprintf("%s: integrity %s, journal %s, FTS5 %v, schema %d/%d", h.Path, h.Integrity, h.JournalMode, h.FTS5, h.Schema, h.LatestSchema)
	switch {
	case len(bad) > 0:
		c.Status = Fail
		c.Detail = strings.Join(append(bad, warn...), "; ")
		if h.FTSError != "" {
			c.Hint = "agy-x doctor --fix rebuilds the memory search index from the memories table (nothing is lost)"
		} else {
			c.Hint = "stop the daemon and move " + e.layout.DB + " aside; agy-x recreates it"
		}
	case len(warn) > 0:
		c.Status = Warn
		c.Detail = strings.Join(warn, "; ")
	}
	c.Fixed = fixed
	return c
}

func checkGit(ctx context.Context, _ *env, _ bool) Check {
	g, err := vcs.FindGit()
	if err != nil {
		hint := "install git and put it on PATH (or set " + vcs.EnvGit + ")"
		if errors.Is(err, vcs.ErrGitTooOld) {
			hint = "upgrade git"
		}
		return Check{Status: Fail, Detail: err.Error() + "; checkpoints, rewind, worktrees and the gate need git", Hint: hint}
	}
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	v, err := g.Version(vctx)
	if err != nil {
		return Check{Status: Fail, Detail: err.Error()}
	}
	return Check{Status: OK, Detail: "git " + v + " at " + g.Bin}
}

func checkSandbox(ctx context.Context, e *env, _ bool) Check {
	caps := sandbox.Probe()
	name, prof := profileFor(ctx, e)
	needs := prof.Sandbox != "" && prof.Sandbox != config.SandboxFullAccess
	desc := fmt.Sprintf("%s on %s (network isolation %v, read deny %v, write deny %v)", caps.Mechanism, caps.Platform, caps.Network, caps.ReadDeny, caps.WriteDeny)
	if caps.Available {
		c := Check{Status: OK, Detail: desc + "; profile " + name}
		if caps.Nested {
			c.Detail += "; running inside a host sandbox"
		}
		return c
	}
	detail := "unavailable: " + firstNonEmpty(caps.Detail, desc)
	if needs && prof.FailMode == config.FailClosed {
		return Check{Status: Fail, Detail: detail + "; profile " + name + " fails closed and needs it, so commands are denied",
			Hint: sandboxHint()}
	}
	if needs {
		return Check{Status: Warn, Detail: detail + "; profile " + name + " asks before each command and runs it unsandboxed once approved (fail open)", Hint: sandboxHint()}
	}
	return Check{Status: OK, Detail: detail + "; profile " + name + " does not use it"}
}

func sandboxHint() string {
	switch runtime.GOOS {
	case "linux":
		return "install bubblewrap (bwrap) or use a kernel with Landlock (5.13+); in containers, allow user namespaces"
	case "darwin":
		return "sandbox-exec must be available (/usr/bin/sandbox-exec)"
	case "windows":
		return "agy-x has no usable sandbox on Windows yet (a restricted token cannot stop deletes); dev asks before each command, strict denies"
	}
	return "this OS has no supported sandbox; use the dev profile"
}

// profileFor returns the active profile: the daemon's answer when it runs,
// else the configuration's.
func profileFor(ctx context.Context, e *env) (string, config.Profile) {
	l, err := e.config()
	cfg := config.Defaults()
	if err == nil && l != nil && l.Config != nil {
		cfg = l.Config
	}
	name := ""
	if d, err := e.doctor(ctx, false); err == nil {
		name = d.Profile
	}
	return cfg.ActiveProfile(name)
}

func checkConfig(_ context.Context, e *env, _ bool) Check {
	l, err := e.config()
	if err != nil {
		return Check{Status: Fail, Detail: err.Error(), Hint: "fix the file; `agy-x ctl validate` shows the details"}
	}
	var errs, warns []string
	for _, is := range l.Issues {
		if is.Severity == "error" {
			errs = append(errs, is.String())
		} else {
			warns = append(warns, is.String())
		}
	}
	var files []string
	for _, s := range l.Sources {
		if s.Exists && s.Layer != "defaults" {
			files = append(files, s.Layer+" "+s.Path)
		}
	}
	base := "defaults only"
	if len(files) > 0 {
		base = strings.Join(files, ", ")
	}
	if len(errs) > 0 {
		return Check{Status: Fail, Detail: strings.Join(append(errs, warns...), "; "), Hint: "fix the reported keys; `agy-x ctl validate` shows them in context"}
	}
	if src, ok := l.Untrusted(); ok {
		return Check{Status: Warn, Detail: src.Path + " is not trusted, so its settings are ignored (the file is new or changed since it was trusted)",
			Hint: "review it, then `agy-x ctl trust` in the workspace (trust is your decision; doctor never trusts a file)"}
	}
	if len(warns) > 0 {
		return Check{Status: Warn, Detail: base + ": " + strings.Join(warns, "; ")}
	}
	if e.o.Workspace == "" {
		return Check{Status: OK, Detail: base + " (no workspace given)"}
	}
	return Check{Status: OK, Detail: base}
}

func checkBridge(_ context.Context, e *env, _ bool) Check {
	l, err := e.config()
	if err != nil || l == nil {
		return Check{Status: Skip, Detail: "configuration did not load"}
	}
	b := l.Config.Bridge
	if !b.Enabled {
		return Check{Status: OK, Detail: "disabled"}
	}
	if err := bridge.ValidateSources(b.Sources); err != nil {
		return Check{Status: Fail, Detail: err.Error(), Hint: "fix [bridge] sources in agy-x.toml"}
	}
	src := "default sources"
	if len(b.Sources) > 0 {
		src = strings.Join(b.Sources, ", ")
	}
	return Check{Status: OK, Detail: src}
}

func checkWorktrees(ctx context.Context, e *env, fix bool) Check {
	if e.o.Workspace == "" {
		return Check{Status: Skip, Detail: "no workspace given"}
	}
	d, err := e.doctor(ctx, fix)
	if err != nil {
		return Check{Status: Skip, Detail: "needs the daemon: " + err.Error()}
	}
	w := d.Worktrees
	if w == nil {
		return Check{Status: Skip, Detail: "no workspace"}
	}
	if w.Error != "" && len(w.Orphans) == 0 && len(w.Stale) == 0 && len(w.Dropped) == 0 {
		return Check{Status: Skip, Detail: w.Error}
	}
	c := Check{Status: OK, Detail: "every worktree directory and branch has a record"}
	if len(w.Dropped) > 0 {
		c.Fixed = "dropped records whose directory is gone (branches kept): " + strings.Join(w.Dropped, ", ")
	}
	var issues []string
	if len(w.Stale) > 0 {
		issues = append(issues, "records whose directory is gone: "+strings.Join(w.Stale, ", "))
		c.Hint = "agy-x doctor --fix drops those records (their branches stay)"
	}
	if len(w.Orphans) > 0 {
		issues = append(issues, w.Orphans...)
		if c.Hint == "" {
			c.Hint = "inspect and remove them by hand; agy-x never deletes a directory or branch it has no record of"
		} else {
			c.Hint += "; remove unrecorded directories and branches by hand"
		}
	}
	if w.Error != "" {
		issues = append(issues, w.Error)
	}
	if len(issues) > 0 {
		c.Status = Warn
		c.Detail = strings.Join(issues, "; ")
	}
	return c
}

func checkLSP(_ context.Context, e *env, _ bool) Check {
	l, err := e.config()
	if err != nil || l == nil {
		return Check{Status: Skip, Detail: "configuration did not load"}
	}
	ci := l.Config.CodeIntel
	if !ci.Enabled {
		return Check{Status: OK, Detail: "code intelligence disabled"}
	}
	names := make([]string, 0, len(ci.Servers))
	for n := range ci.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	var found, missing []string
	for _, n := range names {
		s := ci.Servers[n]
		if s.Disabled || len(s.Command) == 0 {
			continue
		}
		if p, err := exec.LookPath(s.Command[0]); err == nil {
			found = append(found, n+" ("+p+")")
		} else {
			missing = append(missing, n+" ("+s.Command[0]+")")
		}
	}
	switch {
	case len(found) == 0 && len(missing) == 0:
		return Check{Status: OK, Detail: "no language servers configured; tree-sitter only"}
	case len(missing) > 0:
		d := "not on PATH: " + strings.Join(missing, ", ")
		if len(found) > 0 {
			d += "; found: " + strings.Join(found, ", ")
		}
		return Check{Status: Warn, Detail: d, Hint: "install the missing servers for semantic rename and diagnostics; tree-sitter covers outlines without them"}
	}
	return Check{Status: OK, Detail: strings.Join(found, ", ")}
}

func checkAlerts(_ context.Context, e *env, _ bool) Check {
	if !e.dataExists() {
		return Check{Status: Skip, Detail: "no data directory"}
	}
	alerts, err := state.Alerts(e.layout.State, 50)
	if err != nil {
		return Check{Status: Warn, Detail: "could not read alerts: " + err.Error()}
	}
	since := e.o.Now().Add(-24 * time.Hour).UnixMilli()
	var recent []state.Alert
	for _, a := range alerts {
		if a.At >= since {
			recent = append(recent, a)
		}
	}
	if len(recent) == 0 {
		return Check{Status: OK, Detail: "none in the last 24 hours"}
	}
	var lines []string
	for i := len(recent) - 1; i >= 0 && len(lines) < 5; i-- {
		a := recent[i]
		lines = append(lines, time.UnixMilli(a.At).Format(time.RFC3339)+" "+a.Source+": "+a.Message)
	}
	return Check{Status: Warn, Detail: fmt.Sprintf("%d in the last 24 hours, latest: %s", len(recent), strings.Join(lines, " | ")),
		Hint: "each is a fail-closed or degraded event; the daemon log has the details"}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// --- output -------------------------------------------------------------------

// Write renders the report for a terminal.
func (r *Report) Write(w io.Writer) {
	fmt.Fprintf(w, "agy-x doctor: %s\n", r.Version)
	fmt.Fprintf(w, "data dir: %s\n", r.DataDir)
	if r.Workspace != "" {
		fmt.Fprintf(w, "workspace: %s\n", r.Workspace)
	}
	fmt.Fprintln(w)
	for _, c := range r.Checks {
		fmt.Fprintf(w, "  %-4s  %-26s %s\n", c.Status, c.Title, c.Detail)
		if c.Fixed != "" {
			fmt.Fprintf(w, "  %-4s  %-26s fixed: %s\n", "", "", c.Fixed)
		}
		if c.Hint != "" && c.Status != OK {
			fmt.Fprintf(w, "  %-4s  %-26s hint: %s\n", "", "", c.Hint)
		}
	}
	n := r.Counts()
	fmt.Fprintf(w, "\n%d ok, %d warn, %d fail, %d skipped\n", n[OK], n[Warn], n[Fail], n[Skip])
}
