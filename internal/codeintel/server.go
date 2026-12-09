package codeintel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/proc"
)

// ServerStatus.State values.
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateFailed   = "failed"
	StateStopped  = "stopped"
)

// timings are the lifecycle tunables (fields so tests can shorten them).
type timings struct {
	initTimeout     time.Duration
	shutdownTimeout time.Duration
	exitWait        time.Duration
	killGrace       time.Duration
	backoffBase     time.Duration
	backoffMax      time.Duration
	crashWindow     time.Duration
	maxRestarts     int
	maxOpenDocs     int
	maxDocBytes     int64
	quiescentWait   time.Duration
	progressWait    time.Duration
	writeTimeout    time.Duration
}

func defaultTimings() timings {
	return timings{
		initTimeout:     60 * time.Second,
		shutdownTimeout: 3 * time.Second,
		exitWait:        2 * time.Second,
		killGrace:       time.Second,
		backoffBase:     500 * time.Millisecond,
		backoffMax:      10 * time.Second,
		crashWindow:     10 * time.Minute,
		maxRestarts:     3,
		maxOpenDocs:     64,
		maxDocBytes:     16 << 20,
		quiescentWait:   2 * time.Minute,
		progressWait:    20 * time.Second,
		writeTimeout:    30 * time.Second,
	}
}

var errServerStopped = errors.New("codeintel: language server was stopped")

// spawnError marks failures to even start the process (missing binary,
// permission): retrying cannot help, so the server is marked failed at once.
type spawnError struct{ err error }

func (e *spawnError) Error() string { return e.err.Error() }
func (e *spawnError) Unwrap() error { return e.err }

// attempt is one start attempt; ch is closed when it resolves.
type attempt struct {
	ch   chan struct{}
	once sync.Once
}

func newAttempt() *attempt { return &attempt{ch: make(chan struct{})} }

func (a *attempt) resolve() { a.once.Do(func() { close(a.ch) }) }

func (a *attempt) resolved() bool {
	select {
	case <-a.ch:
		return true
	default:
		return false
	}
}

type serverKey struct{ language, root string }

// server is one (language, root) slot in the pool. It survives process
// restarts: tracked documents are re-opened in every new instance.
type server struct {
	pool    *Pool
	key     serverKey
	spec    *serverSpec
	cmdline string

	mu        sync.Mutex
	state     string
	inst      *instance // running instance
	starting  *instance // instance being initialized
	att       *attempt  // current (or next, while a restart is scheduled) start attempt
	startErr  error
	startedAt time.Time
	lastUsed  time.Time
	failedAt  time.Time
	busy      int
	crashes   []time.Time
	restart   *time.Timer
	stopped   bool
	docs      map[string]*document
}

// document is a file the client keeps open in the server.
type document struct {
	path    string
	uri     string
	langID  string
	lastUse time.Time
	inst    *instance // instance the document is open in (nil = not open)
	version int32
	text    []byte
	fi      fs.FileInfo
}

func newServer(p *Pool, key serverKey, spec *serverSpec) *server {
	s := &server{pool: p, key: key, spec: spec, state: StateStarting, lastUsed: time.Now(), docs: map[string]*document{}}
	if spec != nil {
		s.cmdline = strings.Join(append([]string{spec.exe}, spec.args...), " ")
	}
	return s
}

// failedServer is a slot whose spec could not even be built.
func failedServer(p *Pool, key serverKey, cmd []string, err error) *server {
	s := newServer(p, key, nil)
	s.cmdline = strings.Join(cmd, " ")
	s.state = StateFailed
	s.startErr = err
	s.failedAt = time.Now()
	return s
}

func (s *server) beginLocked() {
	if s.att == nil || s.att.resolved() {
		s.att = newAttempt()
	}
	s.state = StateStarting
	s.startErr = nil
	att := s.att
	s.pool.bg.Add(1)
	go s.run(att)
}

func (s *server) run(att *attempt) {
	defer s.pool.bg.Done()
	defer att.resolve()
	in, err := s.launch()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting = nil
	if s.stopped {
		if in != nil {
			in.kill()
		}
		return
	}
	if err == nil {
		select {
		case <-in.exited:
			err = fmt.Errorf("codeintel: %s exited right after initialization%s", s.spec.language, in.stderrTail())
		default:
		}
	}
	if err != nil {
		if in != nil {
			in.kill()
		}
		var se *spawnError
		if errors.As(err, &se) {
			s.failLocked(err)
		} else {
			s.crashLocked(err)
		}
		return
	}
	s.inst = in
	s.state = StateRunning
	s.startedAt = time.Now()
	s.startErr = nil
	s.pool.log.Info("codeintel: language server started", "language", s.key.language, "root", s.key.root,
		"pid", in.group.Pid(), "encoding", in.enc.String())
	// Restore the documents of a previous instance (crash restart).
	for _, d := range s.docsByUseLocked() {
		if _, _, err := s.syncDocLocked(in, d.path, false); err != nil {
			s.pool.log.Debug("codeintel: reopen document", "path", d.path, "err", err)
		}
	}
}

// failLocked marks the server failed and releases waiters.
func (s *server) failLocked(err error) {
	s.state = StateFailed
	s.startErr = err
	s.failedAt = time.Now()
	if s.att != nil {
		s.att.resolve()
	}
	s.pool.log.Warn("codeintel: language server failed", "language", s.key.language, "root", s.key.root, "err", err)
}

// crashLocked records a crash and schedules a restart with exponential
// backoff, or marks the server failed after maxRestarts within crashWindow.
func (s *server) crashLocked(err error) {
	now := time.Now()
	t := s.pool.t
	kept := s.crashes[:0]
	for _, c := range s.crashes {
		if now.Sub(c) < t.crashWindow {
			kept = append(kept, c)
		}
	}
	s.crashes = append(kept, now)
	if len(s.crashes) > t.maxRestarts {
		s.failLocked(fmt.Errorf("%w (crashed %d times within %s; not restarting)", err, len(s.crashes), t.crashWindow))
		return
	}
	backoff := t.backoffBase << (len(s.crashes) - 1)
	if backoff > t.backoffMax || backoff <= 0 {
		backoff = t.backoffMax
	}
	s.startErr = err
	s.state = StateStarting
	s.att = newAttempt()
	att := s.att
	s.pool.log.Warn("codeintel: language server crashed; restarting", "language", s.key.language,
		"root", s.key.root, "backoff", backoff, "crashes", len(s.crashes), "err", err)
	s.restart = time.AfterFunc(backoff, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopped || s.att != att {
			return
		}
		s.restart = nil
		s.pool.bg.Add(1)
		go s.run(att)
	})
}

// launch spawns the process and performs the initialize handshake.
func (s *server) launch() (*instance, error) {
	spec := s.spec
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, &spawnError{fmt.Errorf("codeintel: pipe: %w", err)}
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, &spawnError{fmt.Errorf("codeintel: pipe: %w", err)}
	}
	cmd := exec.Command(spec.exe, spec.args...)
	cmd.Dir = spec.root
	cmd.Env = spec.env
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	tail := &tailBuffer{max: 16 << 10}
	cmd.Stderr = tail
	cmd.WaitDelay = 2 * time.Second
	configureSysProcAttr(cmd)
	g, err := proc.Start(cmd)
	stdinR.Close()
	stdoutW.Close()
	if err != nil {
		stdinW.Close()
		stdoutR.Close()
		return nil, &spawnError{fmt.Errorf("codeintel: start %s: %w", spec.exe, err)}
	}
	in := &instance{
		srv:      s,
		group:    g,
		stderr:   tail,
		exited:   make(chan struct{}),
		diags:    map[string]*diagEntry{},
		diagWake: make(chan struct{}),

		expectStatus: spec.expectStatus,
		started:      time.Now(),
	}
	in.conn = newConn(stdoutR, stdinW, func() error {
		return errors.Join(stdinW.Close(), stdoutR.Close())
	}, s.pool.log)
	in.conn.writeTimeout = s.pool.t.writeTimeout
	in.conn.onRequest = in.handleRequest
	in.conn.onNotification = in.handleNotification
	in.conn.onStuck = in.kill
	in.conn.start()
	s.pool.bg.Add(1)
	go in.monitor()

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		in.kill()
		return nil, errServerStopped
	}
	s.starting = in
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), s.pool.t.initTimeout)
	defer cancel()
	go func() {
		select {
		case <-in.exited:
			cancel()
		case <-ctx.Done():
		}
	}()
	rootURI := PathToURI(spec.root)
	params := map[string]any{
		"processId":  os.Getpid(),
		"clientInfo": map[string]any{"name": "agy-x", "version": buildinfo.Version},
		"locale":     "en",
		"rootPath":   spec.root,
		"rootUri":    rootURI,
		"workspaceFolders": []map[string]any{
			{"uri": rootURI, "name": filepath.Base(spec.root)},
		},
		"capabilities": clientCapabilities(),
		"trace":        "off",
	}
	if len(spec.initOptions) > 0 {
		params["initializationOptions"] = spec.initOptions
	}
	var res initializeResult
	if err := in.conn.Call(ctx, "initialize", params, &res); err != nil {
		if errors.Is(err, ErrConnClosed) {
			// The stream ended: give the process a moment to be reaped so
			// the error carries its exit status and stderr.
			in.waitExit(2 * time.Second)
		}
		select {
		case <-in.exited:
			return in, fmt.Errorf("codeintel: %s exited during initialize: %v%s", spec.exe, in.exitErr, in.stderrTail())
		default:
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return in, fmt.Errorf("codeintel: %s did not answer initialize within %s", spec.exe, s.pool.t.initTimeout)
		}
		return in, fmt.Errorf("codeintel: initialize %s: %w%s", spec.exe, err, in.stderrTail())
	}
	in.caps = res.Capabilities
	in.enc = parseEncoding(res.Capabilities.PositionEncoding)
	in.sync = decodeSync(res.Capabilities.TextDocumentSync)
	if res.ServerInfo != nil {
		in.serverName = strings.TrimSpace(res.ServerInfo.Name + " " + res.ServerInfo.Version)
	}
	if err := in.conn.Notify("initialized", map[string]any{}); err != nil {
		return in, err
	}
	return in, nil
}

// acquire returns the running instance, waiting (bounded by ctx) for a
// pending start. The start itself is never tied to ctx: a caller giving up
// leaves the server warming up for the next call. Callers must release.
func (s *server) acquire(ctx context.Context) (*instance, error) {
	for {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return nil, errServerStopped
		}
		s.lastUsed = time.Now()
		switch s.state {
		case StateRunning:
			if s.inst != nil {
				s.busy++
				in := s.inst
				s.mu.Unlock()
				return in, nil
			}
		case StateFailed:
			err := s.startErr
			s.mu.Unlock()
			return nil, err
		}
		att := s.att
		if att == nil {
			s.beginLocked()
			att = s.att
		} else if att.resolved() {
			err := s.startErr
			s.mu.Unlock()
			if err == nil {
				err = errors.New("codeintel: language server is not running")
			}
			return nil, err
		}
		s.mu.Unlock()
		select {
		case <-att.ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *server) release() {
	s.mu.Lock()
	s.busy--
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

// shutdown stops the server (LSP shutdown/exit, then tree kill) and waits
// until its process is gone. Safe to call more than once.
func (s *server) shutdown() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.state = StateStopped
	if s.restart != nil {
		s.restart.Stop()
		s.restart = nil
	}
	in, starting, att := s.inst, s.starting, s.att
	s.inst = nil
	s.mu.Unlock()
	if att != nil {
		att.resolve()
	}
	if starting != nil {
		starting.kill()
		starting.waitExit(10 * time.Second)
	}
	if in != nil {
		in.shutdown(s.pool.t)
	}
}

func (s *server) docsByUseLocked() []*document {
	out := make([]*document, 0, len(s.docs))
	for _, d := range s.docs {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lastUse.After(out[j].lastUse) })
	return out
}

// syncDocLocked makes path open in instance in with its current disk
// content: didOpen when not yet open there, didChange (minimal line-range
// edit, or full text when the server only supports full sync) when the
// content differs. Unchanged files are detected by file identity, size and
// mtime without reading them unless force is set. A missing file is closed
// and its error returned.
func (s *server) syncDocLocked(in *instance, path string, force bool) (*document, bool, error) {
	key := pathKey(path)
	d := s.docs[key]
	fi, err := os.Stat(path)
	if err != nil {
		if d != nil {
			s.closeDocLocked(in, d)
		}
		return nil, false, err
	}
	if fi.IsDir() {
		return nil, false, fmt.Errorf("codeintel: %s is a directory", path)
	}
	if fi.Size() > s.pool.t.maxDocBytes {
		if d != nil {
			s.closeDocLocked(in, d)
		}
		return nil, false, fmt.Errorf("codeintel: %s is %d bytes, above the %d byte document limit", path, fi.Size(), s.pool.t.maxDocBytes)
	}
	now := time.Now()
	if d != nil && d.inst == in && !force && d.fi != nil && os.SameFile(d.fi, fi) &&
		d.fi.ModTime().Equal(fi.ModTime()) && d.fi.Size() == fi.Size() {
		d.lastUse = now
		return d, false, nil
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	if d == nil {
		d = &document{path: path, uri: PathToURI(path), langID: languageIDFor(s.spec.cfg.LanguageID, s.key.language, path)}
		s.docs[key] = d
	}
	d.lastUse = now
	if d.inst != in {
		d.inst, d.version, d.text, d.fi = in, 1, text, fi
		if in.sync.openClose {
			if err := in.conn.Notify("textDocument/didOpen", map[string]any{
				"textDocument": textDocumentItem{URI: d.uri, LanguageID: d.langID, Version: d.version, Text: string(text)},
			}); err != nil {
				return nil, false, err
			}
		}
		in.bumpTick()
		s.trimDocsLocked(in)
		return d, true, nil
	}
	d.fi = fi
	if bytes.Equal(text, d.text) {
		return d, false, nil
	}
	d.version++
	if in.sync.openClose && in.sync.change != syncNone {
		var change textDocumentContentChangeEvent
		if in.sync.change == syncIncremental {
			edit, _ := minimalLineEdit(d.text, text)
			idx := newTextIndex(d.text)
			sl, sc := idx.positionOf(edit.start, in.enc)
			el, ec := idx.positionOf(edit.end, in.enc)
			change = textDocumentContentChangeEvent{
				Range: &lspRange{Start: lspPosition{sl, sc}, End: lspPosition{el, ec}},
				Text:  string(edit.text),
			}
		} else {
			change = textDocumentContentChangeEvent{Text: string(text)}
		}
		if err := in.conn.Notify("textDocument/didChange", didChangeParams{
			TextDocument:   versionedTextDocumentIdentifier{URI: d.uri, Version: d.version},
			ContentChanges: []textDocumentContentChangeEvent{change},
		}); err != nil {
			return nil, false, err
		}
		if in.sync.save {
			p := map[string]any{"textDocument": textDocumentIdentifier{URI: d.uri}}
			if in.sync.saveText {
				p["text"] = string(text)
			}
			_ = in.conn.Notify("textDocument/didSave", p)
		}
	}
	d.text = text
	in.bumpTick()
	return d, true, nil
}

func (s *server) closeDocLocked(in *instance, d *document) {
	if in != nil && d.inst == in && in.sync.openClose {
		_ = in.conn.Notify("textDocument/didClose", map[string]any{"textDocument": textDocumentIdentifier{URI: d.uri}})
		in.bumpTick()
	}
	delete(s.docs, pathKey(d.path))
}

// trimDocsLocked closes the least recently used documents above the cap.
func (s *server) trimDocsLocked(in *instance) {
	if len(s.docs) <= s.pool.t.maxOpenDocs {
		return
	}
	docs := s.docsByUseLocked()
	for _, d := range docs[s.pool.t.maxOpenDocs:] {
		s.closeDocLocked(in, d)
	}
}

// docVersion reports the version of an open document in instance in.
func (s *server) docVersion(in *instance, path string) (int32, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.docs[pathKey(path)]; d != nil && d.inst == in {
		return d.version, true
	}
	return 0, false
}

// docText returns the client's copy of an open document.
func (s *server) docText(in *instance, path string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.docs[pathKey(path)]; d != nil && d.inst == in {
		return d.text, true
	}
	return nil, false
}

func languageIDFor(cfgID, language, path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	family := cfgID == "typescript" || cfgID == "javascript" || cfgID == "typescriptreact" || cfgID == "javascriptreact"
	if family {
		switch ext {
		case ".tsx":
			return "typescriptreact"
		case ".jsx":
			return "javascriptreact"
		case ".js", ".mjs", ".cjs":
			return "javascript"
		case ".ts", ".mts", ".cts":
			return "typescript"
		}
	}
	if cfgID != "" {
		return cfgID
	}
	return language
}

// instance is one running language server process.
type instance struct {
	srv        *server
	group      *proc.Group
	conn       *conn
	stderr     *tailBuffer
	caps       serverCapabilities
	sync       syncOptions
	enc        posEncoding
	serverName string
	exited     chan struct{}
	exitErr    error

	diagMu       sync.Mutex
	diags        map[string]*diagEntry
	diagWake     chan struct{} // closed and replaced on every diagnostics/status update
	tick         uint64        // changes sent to the server
	seq          uint64        // diagnostics publications received
	statusSeen   bool          // experimental/serverStatus received
	quiescent    bool
	expectStatus bool                 // the server reports serverStatus (rust-analyzer): wait for the first one
	started      time.Time            // process start
	progress     map[string]time.Time // active work-done progress token → begin time
	pullReports  map[string][]lspDiagnostic
	refreshPulls bool
}

// diagEntry is the latest publishDiagnostics for one document.
type diagEntry struct {
	path    string
	version *int32
	items   []lspDiagnostic
	at      time.Time
	tick    uint64
	seq     uint64
}

// monitor reaps the process, sweeps its process group and reports a crash.
func (in *instance) monitor() {
	defer in.srv.pool.bg.Done()
	err := in.group.Wait()
	_ = in.group.Kill()
	in.exitErr = err
	in.conn.close(fmt.Errorf("%w: language server exited (%v)", ErrConnClosed, err))
	_ = in.group.Close()
	close(in.exited)
	in.srv.onExit(in)
}

func (s *server) onExit(in *instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inst != in {
		return
	}
	s.inst = nil
	if s.stopped {
		return
	}
	s.crashLocked(fmt.Errorf("codeintel: %s (%s) exited unexpectedly: %v%s", s.key.language, s.spec.exe, in.exitErr, in.stderrTail()))
}

func (in *instance) kill() {
	_ = in.group.Kill()
	_ = in.conn.Close()
}

func (in *instance) waitExit(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-in.exited:
		return true
	case <-t.C:
		return false
	}
}

// shutdown performs the LSP shutdown/exit sequence and escalates to a tree
// kill when the server does not exit in time.
func (in *instance) shutdown(t timings) {
	select {
	case <-in.exited:
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), t.shutdownTimeout)
	err := in.conn.Call(ctx, "shutdown", nil, nil)
	cancel()
	if err == nil {
		_ = in.conn.Notify("exit", nil)
	}
	if in.waitExit(t.exitWait) {
		return
	}
	_ = in.group.Terminate(t.killGrace)
	if !in.waitExit(10 * time.Second) {
		in.srv.pool.log.Error("codeintel: language server did not exit after kill", "pid", in.group.Pid())
	}
}

func (in *instance) stderrTail() string {
	s := strings.TrimSpace(in.stderr.String())
	if s == "" {
		return ""
	}
	if len(s) > 600 {
		s = "…" + s[len(s)-600:]
	}
	return "; stderr: " + s
}

func (in *instance) bumpTick() {
	in.diagMu.Lock()
	in.tick++
	in.diagMu.Unlock()
}

func (in *instance) wakeLocked() {
	close(in.diagWake)
	in.diagWake = make(chan struct{})
}

func (in *instance) handleNotification(method string, params json.RawMessage) {
	log := in.srv.pool.log
	switch method {
	case "textDocument/publishDiagnostics":
		var p publishDiagnosticsParams
		if err := json.Unmarshal(params, &p); err != nil {
			log.Debug("codeintel: bad publishDiagnostics", "err", err)
			return
		}
		path, err := URIToPath(p.URI)
		if err != nil {
			return
		}
		in.diagMu.Lock()
		in.seq++
		in.diags[pathKey(path)] = &diagEntry{path: path, version: p.Version, items: p.Diagnostics,
			at: time.Now(), tick: in.tick, seq: in.seq}
		in.wakeLocked()
		in.diagMu.Unlock()
	case "experimental/serverStatus":
		var st struct {
			Health    string `json:"health"`
			Quiescent bool   `json:"quiescent"`
			Message   string `json:"message"`
		}
		if json.Unmarshal(params, &st) != nil {
			return
		}
		in.diagMu.Lock()
		in.statusSeen, in.quiescent = true, st.Quiescent
		in.wakeLocked()
		in.diagMu.Unlock()
		if st.Health != "" && st.Health != "ok" {
			log.Debug("codeintel: server status", "language", in.srv.key.language, "health", st.Health, "message", st.Message)
		}
	case "$/progress":
		var pr struct {
			Token json.RawMessage `json:"token"`
			Value struct {
				Kind string `json:"kind"`
			} `json:"value"`
		}
		if json.Unmarshal(params, &pr) != nil || len(pr.Token) == 0 {
			return
		}
		key := string(pr.Token)
		in.diagMu.Lock()
		switch pr.Value.Kind {
		case "begin":
			if in.progress == nil {
				in.progress = map[string]time.Time{}
			}
			in.progress[key] = time.Now()
			in.wakeLocked()
		case "end":
			if _, ok := in.progress[key]; ok {
				delete(in.progress, key)
				in.wakeLocked()
			}
		}
		in.diagMu.Unlock()
	case "window/logMessage", "window/showMessage":
		var m struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(params, &m) == nil && m.Type == 1 {
			log.Debug("codeintel: server error message", "language", in.srv.key.language, "message", truncateLog(m.Message))
		}
	}
}

func truncateLog(s string) string {
	if len(s) > 500 {
		return s[:500] + "…"
	}
	return s
}

// handleRequest answers server→client requests. Edits are never applied by
// the client: agy-x routes every write through its patcher.
func (in *instance) handleRequest(_ context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "workspace/configuration":
		var p struct {
			Items []struct {
				ScopeURI string `json:"scopeUri"`
				Section  string `json:"section"`
			} `json:"items"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &ResponseError{Code: codeInvalidParams, Message: err.Error()}
		}
		out := make([]any, len(p.Items))
		for i, it := range p.Items {
			out[i] = in.srv.spec.configValue(it.Section)
		}
		return out, nil
	case "window/workDoneProgress/create", "client/registerCapability", "client/unregisterCapability",
		"workspace/semanticTokens/refresh", "workspace/inlayHint/refresh", "workspace/inlineValue/refresh",
		"workspace/codeLens/refresh", "workspace/foldingRange/refresh":
		return nil, nil
	case "workspace/diagnostic/refresh":
		in.diagMu.Lock()
		in.refreshPulls = true
		in.wakeLocked()
		in.diagMu.Unlock()
		return nil, nil
	case "workspace/workspaceFolders":
		root := in.srv.spec.root
		return []map[string]any{{"uri": PathToURI(root), "name": filepath.Base(root)}}, nil
	case "window/showMessageRequest":
		return nil, nil
	case "window/showDocument":
		return map[string]any{"success": false}, nil
	case "workspace/applyEdit":
		return map[string]any{"applied": false, "failureReason": "agy-x applies edits only through its patcher"}, nil
	}
	return nil, &ResponseError{Code: codeMethodNotFound, Message: "method not supported by agy-x: " + method}
}

// statusGrace bounds how long a server expected to report
// experimental/serverStatus may stay silent after starting before requests
// stop waiting for its first status.
const statusGrace = 10 * time.Second

// waitQuiescent blocks while the server reports that it is still loading or
// indexing, bounded by ctx and max:
//
//   - experimental/serverStatus (rust-analyzer) with quiescent=false; a
//     server known to report status is waited for until its first report
//     (at most statusGrace after its start), so the first request does not
//     race the start of indexing;
//   - active work-done progress ($/progress begin without end), which
//     typescript-language-server ("Initializing JS/TS language features")
//     and gopls ("Loading packages") report while the project loads. A
//     progress older than progressWait is ignored, so a server that never
//     ends one delays requests at most once.
//
// Answers given while a server is still loading are incomplete (an imported
// name resolves to its import, references miss files).
func (in *instance) waitQuiescent(ctx context.Context, max, progressWait time.Duration) error {
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	var grace <-chan time.Time
	for {
		now := time.Now()
		in.diagMu.Lock()
		if in.expectStatus && !in.statusSeen && now.Sub(in.started) >= statusGrace {
			in.expectStatus = false
		}
		ready := in.quiescent
		if !in.statusSeen {
			ready = !in.expectStatus
		}
		waitFirst := in.expectStatus && !in.statusSeen
		// The earliest moment an active progress stops counting.
		var progressUntil time.Time
		for _, began := range in.progress {
			if until := began.Add(progressWait); until.After(now) && (progressUntil.IsZero() || until.Before(progressUntil)) {
				progressUntil = until
			}
		}
		wake := in.diagWake
		in.diagMu.Unlock()
		if ready && progressUntil.IsZero() {
			return nil
		}
		if waitFirst && grace == nil {
			t := time.NewTimer(statusGrace - now.Sub(in.started))
			defer t.Stop()
			grace = t.C
		}
		var progressTimer *time.Timer
		var progressC <-chan time.Time
		if !progressUntil.IsZero() {
			progressTimer = time.NewTimer(progressUntil.Sub(now))
			progressC = progressTimer.C
		}
		var err error
		done := false
		select {
		case <-wake:
		case <-grace:
		case <-progressC:
		case <-deadline.C:
			done = true
		case <-in.exited:
			err, done = fmt.Errorf("%w: language server exited", ErrConnClosed), true
		case <-ctx.Done():
			err, done = ctx.Err(), true
		}
		if progressTimer != nil {
			progressTimer.Stop()
		}
		if done {
			return err
		}
	}
}

// tailBuffer keeps the last max bytes written (server stderr).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
