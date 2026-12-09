package codeintel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
)

// Defaults applied when the configuration leaves a value unset.
const (
	DefaultIdleTTL    = 15 * time.Minute
	DefaultMaxServers = 6
)

var (
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("codeintel: pool closed")
	// ErrDisabled is returned for language-server operations when
	// codeintel.enabled is false (tree-sitter outlines keep working).
	ErrDisabled = errors.New("codeintel: language servers are disabled (codeintel.enabled = false)")
	// ErrOutsideWorkspace is returned for files outside the workspace.
	ErrOutsideWorkspace = errors.New("codeintel: path is outside the workspace")
	// ErrNotFound is returned when a symbol cannot be located.
	ErrNotFound = errors.New("codeintel: symbol not found")
)

// Pool is a lazily populated set of language servers, one per (language,
// root), plus the tree-sitter outline engine. All methods are safe for
// concurrent use.
type Pool struct {
	cfg   config.CodeIntelConfig
	log   *slog.Logger
	t     timings
	ts    treeSitter
	names []string // configured server names, sorted

	mu        sync.Mutex
	servers   map[serverKey]*server
	closed    bool
	closeOnce sync.Once
	bg        sync.WaitGroup // start attempts, process monitors, async shutdowns
}

// NewPool creates a pool. Nothing is spawned until a file needs a server.
// cfg must come from trusted (global) configuration: it chooses the commands
// that run outside the sandbox.
func NewPool(cfg config.CodeIntelConfig, log *slog.Logger) *Pool {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	p := &Pool{cfg: cfg, log: log, t: defaultTimings(), servers: map[serverKey]*server{}}
	for name := range cfg.Servers {
		p.names = append(p.names, name)
	}
	sort.Strings(p.names)
	return p
}

func (p *Pool) idleTTL() time.Duration {
	if p.cfg.IdleTTL.Duration > 0 {
		return p.cfg.IdleTTL.Duration
	}
	return DefaultIdleTTL
}

func (p *Pool) maxServers() int {
	if p.cfg.MaxServers > 0 {
		return p.cfg.MaxServers
	}
	return DefaultMaxServers
}

// Close shuts every server down (shutdown/exit, then a process-tree kill on
// timeout) and waits for all of them to be reaped. It is idempotent.
func (p *Pool) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		servers := make([]*server, 0, len(p.servers))
		for _, s := range p.servers {
			servers = append(servers, s)
		}
		p.servers = map[serverKey]*server{}
		p.mu.Unlock()
		var wg sync.WaitGroup
		for _, s := range servers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.shutdown()
			}()
		}
		wg.Wait()
		p.bg.Wait()
	})
	return nil
}

// Sweep evicts servers idle for longer than idle_ttl (shutdown/exit, tree
// kill on timeout), forgets failed servers whose crash window has passed
// (so they may be retried) and unloads idle tree-sitter grammars. It returns
// the number of servers evicted. Shutdowns run in the background; Close
// waits for them.
func (p *Pool) Sweep(now time.Time) int {
	ttl := p.idleTTL()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0
	}
	var victims []*server
	evicted := 0
	for key, s := range p.servers {
		s.mu.Lock()
		live := s.state == StateStarting || s.state == StateRunning
		idle := s.busy == 0 && now.Sub(s.lastUsed) > ttl
		expired := s.state == StateFailed && now.Sub(s.failedAt) > p.t.crashWindow
		s.mu.Unlock()
		if (live && idle) || expired {
			delete(p.servers, key)
			victims = append(victims, s)
			if live {
				evicted++
			}
		}
	}
	for _, s := range victims {
		p.bg.Add(1)
		go func() {
			defer p.bg.Done()
			s.shutdown()
		}()
	}
	p.mu.Unlock()
	if n := p.ts.sweep(now, ttl); n > 0 {
		p.log.Debug("codeintel: unloaded idle grammars", "count", n)
	}
	for _, s := range victims {
		p.log.Info("codeintel: evicted idle language server", "language", s.key.language, "root", s.key.root)
	}
	return evicted
}

// ServerStatus describes one pool slot.
type ServerStatus struct {
	Language, Root, Command string
	PID                     int
	State                   string // starting | running | failed | stopped
	StartedAt, LastUsed     time.Time
	OpenDocs, Diagnostics   int
}

// Status lists every server slot, sorted by language and root.
func (p *Pool) Status() []ServerStatus {
	p.mu.Lock()
	servers := make([]*server, 0, len(p.servers))
	for _, s := range p.servers {
		servers = append(servers, s)
	}
	p.mu.Unlock()
	out := make([]ServerStatus, 0, len(servers))
	for _, s := range servers {
		s.mu.Lock()
		st := ServerStatus{Language: s.key.language, Root: s.key.root, Command: s.cmdline, State: s.state,
			StartedAt: s.startedAt, LastUsed: s.lastUsed}
		in := s.inst
		if in != nil {
			st.PID = in.group.Pid()
			for _, d := range s.docs {
				if d.inst == in {
					st.OpenDocs++
				}
			}
		}
		s.mu.Unlock()
		if in != nil {
			in.diagMu.Lock()
			for _, e := range in.diags {
				st.Diagnostics += len(e.items)
			}
			in.diagMu.Unlock()
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Language != out[j].Language {
			return out[i].Language < out[j].Language
		}
		return out[i].Root < out[j].Root
	})
	return out
}

// target is a resolved file inside a workspace.
type target struct {
	ws      string // workspace as given (absolute, cleaned)
	wsCanon string // symlink-resolved workspace
	path    string // symlink-resolved absolute file path
	lang    string // configured server name ("" = none)
	cfg     config.LSPServer
	root    string // server root (canonical)
	grammar tsGrammar
}

// resolveTarget validates path against ws and picks its server and root.
func (p *Pool) resolveTarget(ws, path string) (*target, error) {
	if ws == "" || !filepath.IsAbs(ws) {
		return nil, fmt.Errorf("codeintel: workspace %q must be an absolute path", ws)
	}
	ws = filepath.Clean(ws)
	wsCanon, err := filepath.EvalSymlinks(ws)
	if err != nil {
		return nil, fmt.Errorf("codeintel: workspace %s: %w", ws, err)
	}
	if path == "" {
		return nil, errors.New("codeintel: path is required")
	}
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(ws, abs)
	}
	canon := canonicalPath(filepath.Clean(abs))
	if !paths.IsWithin(wsCanon, canon) {
		return nil, fmt.Errorf("%w: %s is not inside %s", ErrOutsideWorkspace, path, ws)
	}
	t := &target{ws: ws, wsCanon: wsCanon, path: canon, grammar: grammarFor(canon)}
	if name, cfg, ok := p.serverConfigFor(canon); ok {
		t.lang, t.cfg = name, cfg
		t.root = findRoot(filepath.Dir(canon), wsCanon, cfg.RootMarkers)
	}
	return t, nil
}

// canonicalPath resolves symlinks in the deepest existing ancestor of p.
func canonicalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	if dir == p || dir == "" {
		return p
	}
	return filepath.Join(canonicalPath(dir), base)
}

// serverConfigFor returns the first enabled server (by name) handling the
// file's extension.
func (p *Pool) serverConfigFor(path string) (string, config.LSPServer, bool) {
	ext := filepath.Ext(path)
	if ext == "" {
		return "", config.LSPServer{}, false
	}
	for _, name := range p.names {
		cfg := p.cfg.Servers[name]
		if cfg.Disabled || len(cfg.Command) == 0 {
			continue
		}
		for _, e := range cfg.Extensions {
			if strings.EqualFold(e, ext) || strings.EqualFold("."+strings.TrimPrefix(e, "."), ext) {
				return name, cfg, true
			}
		}
	}
	return "", config.LSPServer{}, false
}

// findRoot returns the nearest directory from dir up to ws (inclusive) that
// contains one of markers, else ws.
func findRoot(dir, ws string, markers []string) string {
	for d := dir; paths.IsWithin(ws, d); {
		for _, m := range markers {
			if m == "" || strings.ContainsAny(m, `/\`) {
				continue
			}
			if _, err := os.Lstat(filepath.Join(d, m)); err == nil {
				return d
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return ws
}

// outPath maps a path reported by a server back to the caller's spelling of
// the workspace. Paths outside the workspace are returned unchanged (after
// checking whether another spelling of a symlinked directory puts them
// inside).
func (t *target) outPath(p string) string {
	if !paths.IsWithin(t.wsCanon, p) {
		c := canonicalPath(p)
		if !paths.IsWithin(t.wsCanon, c) {
			return p
		}
		p = c
	}
	if rel, err := filepath.Rel(t.wsCanon, p); err == nil {
		return filepath.Join(t.ws, rel)
	}
	return p
}

// serverFor returns (creating and starting if needed) the server slot for t.
func (p *Pool) serverFor(t *target) (*server, error) {
	if !p.cfg.Enabled {
		return nil, ErrDisabled
	}
	if t.lang == "" {
		return nil, fmt.Errorf("%w: %s", ErrNoServer, filepath.Base(t.path))
	}
	key := serverKey{t.lang, t.root}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrClosed
	}
	if s, ok := p.servers[key]; ok {
		s.mu.Lock()
		expired := s.state == StateFailed && time.Since(s.failedAt) > p.t.crashWindow
		s.mu.Unlock()
		if !expired {
			return s, nil
		}
		delete(p.servers, key)
		p.bg.Add(1)
		go func() {
			defer p.bg.Done()
			s.shutdown()
		}()
	}
	spec, err := buildSpec(t.lang, t.cfg, t.root, t.wsCanon)
	if err != nil {
		s := failedServer(p, key, t.cfg.Command, err)
		p.servers[key] = s
		p.log.Warn("codeintel: cannot launch language server", "language", t.lang, "root", t.root, "err", err)
		return s, nil
	}
	p.evictForLocked()
	s := newServer(p, key, spec)
	p.servers[key] = s
	s.mu.Lock()
	s.beginLocked()
	s.mu.Unlock()
	return s, nil
}

// runningServer returns the slot for t only if its server is running.
func (p *Pool) runningServer(t *target) *server {
	if !p.cfg.Enabled || t.lang == "" {
		return nil
	}
	p.mu.Lock()
	s := p.servers[serverKey{t.lang, t.root}]
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateRunning && s.inst != nil {
		return s
	}
	return nil
}

// evictForLocked makes room for one more live server (max_servers, LRU,
// idle servers first).
func (p *Pool) evictForLocked() {
	type cand struct {
		key  serverKey
		s    *server
		used time.Time
		busy bool
	}
	var live []cand
	for key, s := range p.servers {
		s.mu.Lock()
		if s.state == StateStarting || s.state == StateRunning {
			live = append(live, cand{key, s, s.lastUsed, s.busy > 0})
		}
		s.mu.Unlock()
	}
	for len(live) >= p.maxServers() {
		sort.Slice(live, func(i, j int) bool {
			if live[i].busy != live[j].busy {
				return !live[i].busy
			}
			return live[i].used.Before(live[j].used)
		})
		v := live[0]
		live = live[1:]
		delete(p.servers, v.key)
		p.log.Info("codeintel: evicting least recently used language server", "language", v.key.language, "root", v.key.root)
		p.bg.Add(1)
		go func() {
			defer p.bg.Done()
			v.s.shutdown()
		}()
	}
}

// serversUnder returns the live slots whose root is inside ws (canonical).
func (p *Pool) serversUnder(wsCanon string) []*server {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*server
	for key, s := range p.servers {
		if paths.IsWithin(wsCanon, key.root) {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].key.language != out[j].key.language {
			return out[i].key.language < out[j].key.language
		}
		return out[i].key.root < out[j].key.root
	})
	return out
}

// pathKey normalises a path for map keys (case-insensitive on Windows).
func pathKey(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func samePath(a, b string) bool { return pathKey(a) == pathKey(b) }

// session is one acquired server instance with the request's document open.
type session struct {
	p   *Pool
	t   *target
	s   *server
	in  *instance
	doc *document
}

// openSession acquires the server for t (spawning it if needed, bounded by
// ctx) and synchronises t's document with the disk.
func (p *Pool) openSession(ctx context.Context, t *target) (*session, error) {
	s, err := p.serverFor(t)
	if err != nil {
		return nil, err
	}
	in, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	d, _, err := s.syncDocLocked(in, t.path, false)
	s.mu.Unlock()
	if err != nil {
		s.release()
		return nil, err
	}
	if err := in.waitQuiescent(ctx, p.t.quiescentWait, p.t.progressWait); err != nil {
		s.release()
		return nil, err
	}
	return &session{p: p, t: t, s: s, in: in, doc: d}, nil
}

func (ss *session) close() { ss.s.release() }

// call issues a request, retrying ContentModified / ServerCancelled errors.
func (ss *session) call(ctx context.Context, method string, params, result any) error {
	for attempt := 0; ; attempt++ {
		err := ss.in.conn.Call(ctx, method, params, result)
		if err == nil || attempt >= 3 || !isRetryable(err) {
			return err
		}
		t := time.NewTimer(time.Duration(attempt+1) * 150 * time.Millisecond)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		ss.s.mu.Lock()
		_, _, _ = ss.s.syncDocLocked(ss.in, ss.t.path, false)
		ss.s.mu.Unlock()
	}
}

// withSession runs fn on a session for t, retrying once on a fresh instance
// when the server died mid-request (it is restarted with backoff).
func (p *Pool) withSession(ctx context.Context, t *target, fn func(*session) error) error {
	for attempt := 0; ; attempt++ {
		ss, err := p.openSession(ctx, t)
		if err != nil {
			return err
		}
		err = fn(ss)
		ss.close()
		if err == nil || attempt >= 1 || !errors.Is(err, ErrConnClosed) || ctx.Err() != nil {
			return err
		}
		p.log.Debug("codeintel: language server connection lost; retrying", "language", t.lang, "err", err)
	}
}
