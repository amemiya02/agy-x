// Package daemon is the resident agy-x control plane: it owns the SQLite
// store (single writer), the policy/approval engines, shadow-git managers,
// transcript tailers, memory, LSP pool and gate, and serves every hook, MCP
// tool and ctl request over the local IPC endpoint.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/store"
)

// ErrAlreadyRunning means another daemon holds the single-instance lock.
var ErrAlreadyRunning = errors.New("daemon: already running")

// Options configures Run.
type Options struct {
	Layout     *paths.Layout
	Foreground bool      // also log to stderr
	LogWriter  io.Writer // overrides the rotating log file (tests)
	// IdleExit overrides daemon.idle_exit (0 = config value; <0 = never).
	IdleExit time.Duration
	// ReapInterval overrides daemon.reap_interval (tests).
	ReapInterval time.Duration
	// Ready is closed once the daemon serves requests (tests).
	Ready chan struct{}
	// LimitMemory sets the Go soft memory limit from daemon.max_rss_mb
	// (the daemon process; not set for in-process test daemons).
	LimitMemory bool
}

// methodFunc handles one RPC method.
type methodFunc func(ctx context.Context, params json.RawMessage) (any, error)

// Daemon is the running service.
type Daemon struct {
	opts    Options
	layout  *paths.Layout
	log     *slog.Logger
	store   *store.Store
	cfgs    *config.Cache
	srv     *ipc.Server
	started time.Time

	ctx    context.Context
	cancel context.CancelFunc

	ready     chan struct{}
	readyErr  error
	readyOnce sync.Once

	methods   map[string]methodFunc
	toolFuncs map[string]toolFunc

	lastActivity atomic.Int64
	countersMu   sync.Mutex
	counters     map[string]*atomic.Int64
	jobs         sync.WaitGroup
	jobCount     atomic.Int64

	ckpts  ckptQueues  // pending checkpoints per conversation
	attrib attribution // announced MCP calls per conversation (PreToolUse → tool.call)

	shutdownOnce sync.Once
	shutdownCh   chan string

	convs    *registry
	profiles *profiles

	checkpointWait time.Duration // 0 = preToolCheckpointWait (tests)

	sub subsystems
}

// Run starts the daemon and blocks until shutdown. It returns
// ErrAlreadyRunning (after doing nothing) when another instance is live.
func Run(ctx context.Context, opts Options) error {
	if opts.Layout == nil {
		l, err := paths.Resolve()
		if err != nil {
			return err
		}
		opts.Layout = l
	}
	lock, err := acquireLock(opts.Layout.Lock)
	if err != nil {
		return err
	}
	defer releaseLock(lock)

	d := &Daemon{
		opts:       opts,
		layout:     opts.Layout,
		cfgs:       config.NewCache(),
		started:    time.Now(),
		ready:      make(chan struct{}),
		counters:   map[string]*atomic.Int64{},
		shutdownCh: make(chan string, 1),
	}
	d.ctx, d.cancel = context.WithCancel(ctx)
	defer d.cancel()
	d.touch()

	global := d.globalConfig()
	var logOut io.Writer = opts.LogWriter
	if logOut == nil {
		rf, err := openRotating(opts.Layout.DaemonLog, 8<<20, 3)
		if err != nil {
			return fmt.Errorf("daemon: open log: %w", err)
		}
		defer rf.Close()
		logOut = rf
		if opts.Foreground {
			logOut = io.MultiWriter(rf, os.Stderr)
		}
	}
	d.log = newLogger(logOut, global.Daemon.LogLevel)
	if opts.LimitMemory && os.Getenv("GOMEMLIMIT") == "" && global.Daemon.MaxRSSMB > 0 {
		// Three quarters of the RSS budget for Go-managed memory: the GC
		// works harder and returns pages sooner near it. SQLite's page
		// caches and thread stacks are outside the Go limit.
		debug.SetMemoryLimit(int64(global.Daemon.MaxRSSMB) << 20 * 3 / 4)
	}

	// Process groups a crashed predecessor left running (POSIX; Windows
	// Job Objects end with their owner). The lock is held, so no other
	// daemon of this data dir is alive to own them.
	children := filepath.Join(opts.Layout.Run, "children")
	d.sweepChildren(children)
	if err := proc.SetRegistry(children); err != nil {
		d.log.Warn("child registry unavailable", "err", err)
	}
	defer proc.ClearRegistry(children)

	l, err := ipc.Listen(opts.Layout.Endpoint())
	if err != nil {
		return fmt.Errorf("daemon: listen %s: %w", opts.Layout.Endpoint(), err)
	}
	// Closing the listener ends Serve's Accept loop and, for a unix socket,
	// unlinks the socket file. It runs while the single-instance lock is
	// still held (deferred after it), so it never removes a successor's.
	var closeListener sync.Once
	stopListening := func() { closeListener.Do(func() { _ = l.Close() }) }
	defer stopListening()
	d.srv = &ipc.Server{Handler: d.handle, Logger: d.log, Authorize: d.authorize, OnActivity: func(m string) {
		// Health probes must not keep an otherwise idle daemon alive.
		if m != protocol.MethodPing && m != protocol.MethodStatus {
			d.touch()
		}
	}}
	serveErr := make(chan error, 1)
	go func() { serveErr <- d.srv.Serve(l) }()
	_ = os.WriteFile(opts.Layout.PIDFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	defer os.Remove(opts.Layout.PIDFile)
	d.log.Info("daemon starting", "pid", os.Getpid(), "version", buildinfo.Version, "endpoint", opts.Layout.Endpoint())

	// Serve immediately (requests wait on readiness), then initialise state.
	if err := d.init(); err != nil {
		d.markReady(err)
		d.log.Error("daemon init failed", "err", err)
		stopListening()
		d.srv.Shutdown(time.Second)
		return err
	}
	d.markReady(nil)
	if opts.Ready != nil {
		close(opts.Ready)
	}
	d.log.Info("daemon ready", "startup_ms", time.Since(d.started).Milliseconds())

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)

	d.goJob("reaper", d.reaperLoop)
	// After ready: reading a large temp dir must not delay the first answer.
	d.goJob("probe-dir-sweep", func(context.Context) {
		if n := sandbox.SweepProbeDirs(time.Minute); n > 0 {
			d.log.Info("removed sandbox probe dirs that hooks abandoned at their deadline", "count", n)
		}
	})

	var reason string
	select {
	case <-ctx.Done():
		reason = "context cancelled"
	case s := <-sigs:
		reason = "signal " + s.String()
	case reason = <-d.shutdownCh:
	case err := <-serveErr:
		reason = fmt.Sprintf("listener failed: %v", err)
	}
	d.log.Info("daemon shutting down", "reason", reason)
	d.cancel()
	stopListening()
	d.srv.Shutdown(2 * time.Second)
	d.waitJobs(5 * time.Second)
	d.closeSubsystems()
	if d.store != nil {
		if err := d.store.Close(); err != nil {
			d.log.Error("store close", "err", err)
		}
	}
	d.log.Info("daemon stopped")
	return nil
}

func (d *Daemon) init() error {
	st, err := store.Open(d.ctx, d.layout.DB, store.Options{Logger: d.log})
	if err != nil && store.IsCorrupt(err) {
		// A damaged file would keep every start failing (and fail-closed
		// profiles denying every tool call). Move it aside, keep its bytes
		// for inspection, and start with an empty database.
		moved, qerr := store.Quarantine(d.layout.DB, time.Now())
		if qerr != nil {
			return fmt.Errorf("open store: %w (quarantine failed: %v)", err, qerr)
		}
		msg := fmt.Sprintf("the database was damaged (%v); it was moved to %s and a new, empty one was created. Memories, analytics and the UI state are reset; checkpoints stay in Shadow Git.", err, moved)
		d.log.Error("database quarantined", "err", err, "moved_to", moved)
		_ = state.AppendAlert(d.layout.State, state.Alert{Source: "store", Message: msg})
		st, err = store.Open(d.ctx, d.layout.DB, store.Options{Logger: d.log})
	}
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	d.store = st
	d.convs = newRegistry()
	d.profiles = newProfiles(d)
	if err := d.profiles.load(d.ctx); err != nil {
		return d.quarantineOnCorrupt(fmt.Errorf("load profiles: %w", err))
	}
	d.registerCore()
	if err := d.initSubsystems(); err != nil {
		return d.quarantineOnCorrupt(err)
	}
	return nil
}

// quarantineOnCorrupt handles damage that a successful open did not reveal
// (a page past the schema): it closes the store and moves the file aside,
// so this start fails but the next one, which the next hook makes at once,
// gets an empty database instead of failing the same way forever.
func (d *Daemon) quarantineOnCorrupt(err error) error {
	if !store.IsCorrupt(err) || d.store == nil {
		return err
	}
	cerr := d.store.Close()
	d.store = nil
	moved, qerr := store.Quarantine(d.layout.DB, time.Now())
	if qerr != nil {
		return fmt.Errorf("%w (quarantine failed: %v; close: %v)", err, qerr, cerr)
	}
	msg := fmt.Sprintf("the database was damaged (%v); it was moved to %s and the next start creates a new, empty one. Memories, analytics and the UI state are reset; checkpoints stay in Shadow Git.", err, moved)
	d.log.Error("database quarantined", "err", err, "moved_to", moved)
	_ = state.AppendAlert(d.layout.State, state.Alert{Source: "store", Message: msg})
	return err
}

// sweepChildren kills the process groups a crashed daemon left behind and
// raises an alert naming them.
func (d *Daemon) sweepChildren(dir string) {
	killed, err := proc.Sweep(dir)
	if err != nil {
		d.log.Warn("child sweep incomplete", "err", err)
	}
	if len(killed) == 0 {
		return
	}
	names := make([]string, 0, len(killed))
	for _, r := range killed {
		d.log.Warn("killed a process group left by a previous daemon", "pgid", r.PGID, "cmd", r.Cmd, "owner", r.Owner,
			"started", time.UnixMilli(r.At).Format(time.RFC3339))
		names = append(names, fmt.Sprintf("%d (%s)", r.PGID, r.Cmd))
	}
	_ = state.AppendAlert(d.layout.State, state.Alert{Source: "daemon",
		Message: fmt.Sprintf("killed %d process group(s) left running by a daemon that did not shut down cleanly: %s", len(killed), strings.Join(names, "; "))})
}

func (d *Daemon) markReady(err error) {
	d.readyOnce.Do(func() {
		d.readyErr = err
		close(d.ready)
	})
}

func (d *Daemon) touch() { d.lastActivity.Store(time.Now().UnixMilli()) }

// globalConfig returns the merged global (non-workspace) configuration.
func (d *Daemon) globalConfig() *config.Config {
	l, err := d.cfgs.Get("")
	if err != nil || l == nil || l.Config == nil {
		return config.Defaults()
	}
	return l.Config
}

// workspaceConfig returns the merged configuration for a workspace root.
func (d *Daemon) workspaceConfig(ws string) *config.Loaded {
	l, err := d.cfgs.Get(ws)
	if err != nil || l == nil || l.Config == nil {
		if d.log != nil {
			d.log.Warn("config load failed; using defaults", "workspace", ws, "err", err)
		}
		return &config.Loaded{Config: config.Defaults()}
	}
	return l
}

// handle is the IPC entry point.
func (d *Daemon) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if method != protocol.MethodPing {
		select {
		case <-d.ready:
			if d.readyErr != nil {
				return nil, protocol.Errorf(protocol.CodeUnavailable, "daemon failed to initialise: %v", d.readyErr)
			}
		case <-ctx.Done():
			return nil, protocol.Errorf(protocol.CodeTimeout, "daemon still initialising")
		}
	}
	d.count(method)
	fn, ok := d.methods[method]
	if !ok {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "unknown method %q", method)
	}
	return fn(ctx, params)
}

func (d *Daemon) count(method string) {
	d.countersMu.Lock()
	c, ok := d.counters[method]
	if !ok {
		c = new(atomic.Int64)
		d.counters[method] = c
	}
	d.countersMu.Unlock()
	c.Add(1)
}

// register adds a method handler.
func (d *Daemon) register(name string, fn methodFunc) {
	if d.methods == nil {
		d.methods = map[string]methodFunc{}
	}
	d.methods[name] = fn
}

func (d *Daemon) registerCore() {
	d.methods = map[string]methodFunc{}
	d.register(protocol.MethodPing, func(context.Context, json.RawMessage) (any, error) {
		return d.ping(), nil
	})
	d.register(protocol.MethodStatus, func(context.Context, json.RawMessage) (any, error) {
		return d.status(), nil
	})
	d.register(protocol.MethodShutdown, func(_ context.Context, p json.RawMessage) (any, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(p, &req)
		if req.Reason == "" {
			req.Reason = "requested"
		}
		d.requestShutdown(req.Reason)
		return map[string]bool{"ok": true}, nil
	})
	d.register(protocol.MethodProfileGet, d.rpcProfileGet)
	d.register(protocol.MethodProfileSet, d.rpcProfileSet)
}

func (d *Daemon) requestShutdown(reason string) {
	d.shutdownOnce.Do(func() { d.shutdownCh <- reason })
}

func (d *Daemon) ping() protocol.PingResult {
	return protocol.PingResult{
		PID:             os.Getpid(),
		Version:         buildinfo.Version,
		ProtocolVersion: buildinfo.ProtocolVersion,
		StartedAt:       d.started.UnixMilli(),
	}
}

func (d *Daemon) status() protocol.StatusResult {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	reqs := map[string]int64{}
	d.countersMu.Lock()
	for k, v := range d.counters {
		reqs[k] = v.Load()
	}
	d.countersMu.Unlock()
	return protocol.StatusResult{
		PingResult:    d.ping(),
		UptimeSec:     int64(time.Since(d.started).Seconds()),
		DataDir:       d.layout.Data,
		Endpoint:      d.layout.Endpoint(),
		RSSBytes:      rssBytes(),
		PeakRSSBytes:  peakRSSBytes(),
		HeapBytes:     ms.HeapAlloc,
		Goroutines:    runtime.NumGoroutine(),
		Conversations: d.convs.activeCount(time.Now(), d.globalConfig().Daemon.ConversationIdle.Duration),
		LSPServers:    d.lspCount(),
		Requests:      reqs,
		LastActivity:  d.lastActivity.Load(),
		Jobs:          int(d.jobCount.Load()),
	}
}

// goJob runs fn as a tracked background job bound to the daemon context.
func (d *Daemon) goJob(name string, fn func(ctx context.Context)) {
	d.jobs.Add(1)
	d.jobCount.Add(1)
	go func() {
		defer d.jobs.Done()
		defer d.jobCount.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				d.log.Error("background job panic", "job", name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			}
		}()
		fn(d.ctx)
	}()
}

func (d *Daemon) waitJobs(grace time.Duration) {
	done := make(chan struct{})
	go func() { d.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		d.log.Warn("background jobs still running at shutdown", "jobs", d.jobCount.Load())
	}
}

// reaperLoop finalises idle conversations, sweeps escalations, enforces the
// RSS budget, checkpoints the WAL and exits the daemon when idle.
func (d *Daemon) reaperLoop(ctx context.Context) {
	cfg := d.globalConfig().Daemon
	interval := cfg.ReapInterval.Duration
	if d.opts.ReapInterval > 0 {
		interval = d.opts.ReapInterval
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	lastWAL := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			d.reap(ctx, now)
			if now.Sub(lastWAL) > 5*time.Minute {
				lastWAL = now
				if err := d.store.Checkpoint(ctx); err != nil && ctx.Err() == nil {
					d.log.Warn("wal checkpoint", "err", err)
				}
			}
		}
	}
}

func (d *Daemon) reap(ctx context.Context, now time.Time) {
	cfg := d.globalConfig().Daemon
	idle := cfg.ConversationIdle.Duration
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	for _, c := range d.convs.idle(now, idle) {
		d.finalizeConversation(ctx, c, "idle")
	}
	d.sweepSubsystems(now)

	if max := uint64(cfg.MaxRSSMB) << 20; max > 0 {
		if rss := rssBytes(); rss > max {
			d.log.Warn("rss above budget; shedding caches", "rss_mb", rss>>20, "budget_mb", cfg.MaxRSSMB)
			d.shedMemory()
			debug.FreeOSMemory()
		}
	}

	idleExit := cfg.IdleExit.Duration
	if d.opts.IdleExit != 0 {
		idleExit = d.opts.IdleExit
	}
	if idleExit > 0 && d.jobCount.Load() <= 1 && d.convs.activeCount(now, idle) == 0 &&
		now.Sub(time.UnixMilli(d.lastActivity.Load())) > idleExit {
		d.requestShutdown(fmt.Sprintf("idle for %v", idleExit))
	}
}

// finalizeConversation runs end-of-conversation work (there is no SessionEnd
// hook: Stop + idle reaping stand in for it).
func (d *Daemon) finalizeConversation(ctx context.Context, c *conversation, why string) {
	if !d.convs.markFinalized(c.ID) {
		return
	}
	d.log.Info("conversation finalized", "conversation", c.ID, "reason", why)
	_ = d.store.Exec(ctx, `UPDATE conversations SET finalized_at=? WHERE id=?`, store.Now(), c.ID)
	d.onConversationFinalized(ctx, c)
}

// sortedKeys is a small helper for deterministic output.
func sortedKeys[M ~map[string]V, V any](m M) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// isClosedConn reports connection teardown errors that are not worth logging.
func isClosedConn(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF)
}

// TryLock takes the daemon's single-instance lock at path if no daemon holds
// it, for maintenance that must not overlap a daemon starting up (doctor
// removing stale run files). It returns ErrAlreadyRunning when a daemon
// holds the lock; release frees it.
func TryLock(path string) (release func(), err error) {
	f, err := acquireLock(path)
	if err != nil {
		return nil, err
	}
	return func() { releaseLock(f) }, nil
}
