package daemon

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/bridge"
	"github.com/amemiya02/agy-x/internal/codeintel"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/memory"
	"github.com/amemiya02/agy-x/internal/patcher"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Hook-path budgets for Phase 2 work. The hook client's own deadlines are
// 4 s (SessionStart), 2 s (PreInvocation) and 1.5 s (PostToolUse); every
// step here stays well inside them and degrades to "inject nothing". They
// are vars only so race-instrumented test builds can scale them.
var (
	sessionIngestWait = 600 * time.Millisecond
	turnIngestWait    = 300 * time.Millisecond
	invokeIngestWait  = 120 * time.Millisecond
	bridgeBudget      = 400 * time.Millisecond
	memoryBudget      = 400 * time.Millisecond
)

// Injection kinds recorded in the injections table.
const (
	injectBridge = "bridge"
	injectNotice = "notice"
)

// phase2 holds the transcript ledgers, the memory service, the code
// intelligence pool and the rule-bridge state.
type phase2 struct {
	mu       sync.Mutex
	tails    map[string]*convTail     // conversation id → transcript tail + ledger
	bundles  map[string]bridge.Bundle // conversation id → last bridge bundle injected
	modified map[string]*recentFiles  // writable root → recently modified files

	mem *memory.Service

	governMu  sync.Mutex
	governed  map[string]time.Time // workspace → last governance run
	governing map[string]bool

	poolMu   sync.Mutex
	pool     *codeintel.Pool
	poolHash string

	probeMu sync.Mutex // one MCP schema probe at a time
}

func (d *Daemon) initPhase2() error {
	p := &d.sub.phase2
	p.tails = map[string]*convTail{}
	p.bundles = map[string]bridge.Bundle{}
	p.modified = map[string]*recentFiles{}
	p.governed = map[string]time.Time{}
	p.governing = map[string]bool{}
	p.mem = memory.New(d.store, d.sub.git, d.log.With("component", "memory"))
	d.registerPhase2Tools()
	return nil
}

func (d *Daemon) closePhase2() {
	p := &d.sub.phase2
	p.poolMu.Lock()
	pool := p.pool
	p.pool = nil
	p.poolMu.Unlock()
	if pool != nil {
		if err := pool.Close(); err != nil {
			d.log.Warn("language server pool close", "err", err)
		}
	}
}

func (d *Daemon) sweepPhase2(now time.Time) {
	p := &d.sub.phase2
	if pool := d.currentPool(); pool != nil {
		if n := pool.Sweep(now); n > 0 {
			d.log.Debug("idle language servers evicted", "count", n)
		}
	}
	d.governDue(now)
	p.pruneTails(d, now, 30*time.Minute)
	p.pruneModified(now, 2*time.Hour)
}

// shedPhase2 drops caches that rebuild from disk on demand.
func (d *Daemon) shedPhase2() {
	p := &d.sub.phase2
	p.pruneTails(d, time.Now(), 2*time.Minute)
	p.mu.Lock()
	for id := range p.bundles {
		if c, ok := d.convs.get(id); !ok || c.Finalized {
			delete(p.bundles, id)
		}
	}
	p.mu.Unlock()
}

func (d *Daemon) lspServers() int {
	pool := d.currentPool()
	if pool == nil {
		return 0
	}
	n := 0
	for _, s := range pool.Status() {
		if s.State == "running" || s.State == "starting" {
			n++
		}
	}
	return n
}

// finalizePhase2 runs when a conversation goes idle (there is no SessionEnd):
// final transcript ingest, memory extraction, governance, then the
// conversation's in-memory ledger is released.
func (d *Daemon) finalizePhase2(_ context.Context, c *conversation) {
	conv := *c
	d.goJob("finalize-phase2", func(ctx context.Context) {
		d.ingest(ctx, conv, 20*time.Second)
		d.extractMemories(ctx, conv)
		if conv.Workspace != "" {
			d.governWorkspace(ctx, conv.Workspace)
		}
		p := &d.sub.phase2
		p.mu.Lock()
		delete(p.tails, conv.ID)
		delete(p.bundles, conv.ID)
		p.mu.Unlock()
	})
}

// --- hook integration --------------------------------------------------------

func hookCwd(in *protocol.HookInput, c conversation, ws string) string {
	switch {
	case in.Cwd != "":
		return in.Cwd
	case c.Worktree != "":
		return c.Worktree
	}
	return ws
}

// projectRoot is where code lives for a conversation: its bound worktree,
// else the workspace.
func projectRoot(c conversation, ws string) string {
	if c.Worktree != "" {
		return c.Worktree
	}
	return ws
}

func (d *Daemon) sessionInjections(ctx context.Context, in *protocol.HookInput, c conversation, ws string) ([]protocol.InjectStep, []string) {
	var steps []protocol.InjectStep
	var warnings []string
	if ws == "" {
		return nil, nil
	}
	loaded := d.workspaceConfig(ws)
	cfg := loaded.Config
	if src, ok := loaded.Untrusted(); ok {
		warnings = append(warnings, "workspace config "+src.Path+" is not trusted; its settings are ignored")
		if d.firstInjection(ctx, c.ID, injectNotice, "untrusted:"+src.ContentHash) {
			steps = append(steps, protocol.UserMarkdownStep("", untrustedNotice(src)))
		}
	}
	d.ingest(ctx, c, sessionIngestWait)
	d.ingestAsync(c)
	cwd := hookCwd(in, c, ws)
	if st := d.bridgeInjection(ctx, cfg, c, ws, cwd, true); st != nil {
		steps = append(steps, *st)
	}
	if st := d.memoryInjection(ctx, cfg, c, ws, cwd, in.LastUserInput); st != nil {
		steps = append(steps, *st)
	}
	return steps, warnings
}

func (d *Daemon) turnInjections(ctx context.Context, in *protocol.HookInput, c conversation, ws string) ([]protocol.InjectStep, []string) {
	if ws == "" {
		return nil, nil
	}
	cfg := d.workspaceConfig(ws).Config
	cwd := hookCwd(in, c, ws)
	d.ingest(ctx, c, turnIngestWait)
	if steps := d.restoreAfterCompaction(ctx, cfg, c, ws, cwd, in.LastUserInput); len(steps) > 0 {
		d.ingestAsync(c)
		return steps, nil
	}
	var steps []protocol.InjectStep
	if st := d.bridgeInjection(ctx, cfg, c, ws, cwd, false); st != nil {
		steps = append(steps, *st)
	}
	if st := d.memoryInjection(ctx, cfg, c, ws, cwd, in.LastUserInput); st != nil {
		steps = append(steps, *st)
	}
	d.ingestAsync(c)
	return steps, nil
}

// invocationInjections runs on every later invocation of a turn: only a host
// compaction (CHECKPOINT) in the middle of the turn needs action.
func (d *Daemon) invocationInjections(ctx context.Context, in *protocol.HookInput, c conversation, ws string) ([]protocol.InjectStep, []string) {
	if ws == "" {
		return nil, nil
	}
	d.ingest(ctx, c, invokeIngestWait)
	steps := d.restoreAfterCompaction(ctx, d.workspaceConfig(ws).Config, c, ws, hookCwd(in, c, ws), in.LastUserInput)
	d.ingestAsync(c)
	return steps, nil
}

func (d *Daemon) afterInvocation(_ context.Context, _ *protocol.HookInput, c conversation, _ string) {
	d.ingestAsync(c)
}

// afterToolUse keeps language servers and the "recently modified" set in
// step with host edits, and tails the transcript (PostToolUse carries no
// output; the ledger recovers it from the transcript).
func (d *Daemon) afterToolUse(_ context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	if tc := in.ToolCall; tc != nil && ws != "" {
		cwd := argString(tc.Args, "Cwd", "cwd", "WorkingDirectory")
		if cwd == "" {
			cwd = hookCwd(in, c, ws)
		}
		subj := policy.ExtractSubject(tc.Name, tc.Args, cwd)
		root := projectRoot(c, ws)
		switch subj.Class {
		case policy.ClassWrite:
			if len(subj.WritePaths) > 0 {
				d.afterWorkspaceWrite(root, subj.WritePaths)
			}
		case policy.ClassCommand:
			// Commands may rewrite files (formatters, generators): resync
			// the documents language servers hold open.
			d.afterWorkspaceWrite(root, nil)
		}
	}
	d.ingestAsync(c)
	return protocol.PostToolUseOutput{}, nil
}

// afterStop ingests the finished turn, mines it for memories and governs
// when enough candidates are staged.
func (d *Daemon) afterStop(_ context.Context, _ *protocol.HookInput, c conversation, ws string) {
	d.goJob("turn-end", func(ctx context.Context) {
		d.ingest(ctx, c, 30*time.Second)
		staged := d.extractMemories(ctx, c)
		if ws == "" {
			return
		}
		cfg := d.workspaceConfig(ws).Config.Memory
		if staged > 0 && cfg.Enabled && d.stagedCount(ctx, ws) >= max(cfg.StagingThreshold, 1) {
			d.governWorkspace(ctx, ws)
		}
	})
}

// afterWorkspaceWrite records modified files and tells language servers.
// paths nil means "something may have changed": open documents resync.
func (d *Daemon) afterWorkspaceWrite(root string, paths []string) {
	if root == "" {
		return
	}
	if len(paths) > 0 {
		d.sub.phase2.noteModified(root, paths)
	}
	pool := d.currentPool()
	if pool == nil {
		return
	}
	cp := append([]string(nil), paths...)
	d.goJob("lsp-notify", func(context.Context) { pool.NotifyChanged(root, cp) })
}

// firstInjection records (conversation, kind, fingerprint) and reports
// whether it was new.
func (d *Daemon) firstInjection(ctx context.Context, conv, kind, fp string) bool {
	fresh := false
	err := d.store.Write(ctx, func(tx storeTx) error {
		res, err := tx.Exec(`INSERT OR IGNORE INTO injections(conversation_id, kind, fingerprint, created_at) VALUES(?,?,?,?)`, conv, kind, fp, store.Now())
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		fresh = n > 0
		return nil
	})
	if err != nil {
		d.log.Warn("record injection", "kind", kind, "err", err)
		return false
	}
	return fresh
}

func (d *Daemon) forgetInjections(ctx context.Context, conv string, kinds ...string) {
	for _, k := range kinds {
		if err := d.store.Exec(ctx, `DELETE FROM injections WHERE conversation_id=? AND kind=?`, conv, k); err != nil {
			d.log.Warn("reset injections", "kind", k, "err", err)
		}
	}
}

func untrustedNotice(src config.Source) string {
	return "**agy-x ignored `" + src.Path + "`.** This workspace config has not been trusted, so its profiles, " +
		"sandbox and policy settings are not applied (global and built-in settings are in effect). " +
		"Review the file, then run `agy-x ctl trust` in a terminal or save it from the agy-x policy editor to apply it."
}

// bridgeInjection discovers non-native instruction files. full (session
// start) injects the whole bundle once per conversation; otherwise only
// sources newly applicable to the current cwd are injected.
func (d *Daemon) bridgeInjection(ctx context.Context, cfg *config.Config, c conversation, ws, cwd string, full bool) *protocol.InjectStep {
	if !cfg.Bridge.Enabled {
		return nil
	}
	done := make(chan struct{})
	var b bridge.Bundle
	var err error
	go func() {
		defer close(done)
		b, err = bridge.Discover(cfg.Bridge, projectRoot(c, ws), cwd, d.sub.phase2.recent(projectRoot(c, ws), 20))
	}()
	t := time.NewTimer(bridgeBudget)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		d.log.Warn("rule bridge discovery exceeded its budget; skipped", "workspace", ws)
		return nil
	case <-ctx.Done():
		return nil
	}
	if err != nil {
		d.log.Warn("rule bridge discovery", "workspace", ws, "err", err)
		return nil
	}
	p := &d.sub.phase2
	p.mu.Lock()
	prev, had := p.bundles[c.ID]
	p.bundles[c.ID] = b
	p.mu.Unlock()
	if !full && had {
		delta := bridge.Delta(prev, b)
		if strings.TrimSpace(delta.Text) == "" || !d.firstInjection(ctx, c.ID, injectBridge, delta.Hash) {
			return nil
		}
		return delta.Step()
	}
	if strings.TrimSpace(b.Text) == "" || !d.firstInjection(ctx, c.ID, injectBridge, b.Hash) {
		return nil
	}
	return b.Step()
}

func (d *Daemon) memoryInjection(ctx context.Context, cfg *config.Config, c conversation, ws, cwd, query string) *protocol.InjectStep {
	if !cfg.Memory.Enabled || ws == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, memoryBudget)
	defer cancel()
	root := projectRoot(c, ws)
	st, mems, err := d.sub.phase2.mem.Inject(ctx, cfg.Memory, memory.InjectQuery{
		ConversationID: c.ID,
		Workspace:      ws,
		Cwd:            cwd,
		Query:          query,
		Files:          relAll(root, d.sub.phase2.recent(root, 20)),
	})
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("memory injection", "workspace", ws, "err", err)
		}
		return nil
	}
	if st != nil {
		d.log.Debug("memories injected", "conversation", c.ID, "count", len(mems))
	}
	return st
}

// restoreAfterCompaction re-injects the working brief, the bridged rules and
// relevant memories once after each host compaction (CHECKPOINT step): the
// host's summary drops injected steps.
func (d *Daemon) restoreAfterCompaction(ctx context.Context, cfg *config.Config, c conversation, ws, cwd, query string) []protocol.InjectStep {
	t := d.sub.phase2.tail(c.ID)
	if t == nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	ok := t.acquire(lctx)
	cancel()
	if !ok {
		return nil
	}
	idx, pending := t.pendingCompaction()
	if !pending {
		t.release()
		return nil
	}
	briefID, brief, intent := d.savedBrief(ctx, c.ID)
	if brief == "" {
		brief = t.ledger.CompactBrief(textutil.FirstLine(query, 200))
	}
	t.handled = idx
	t.release()
	d.setKV(ctx, kvReinject+c.ID, itoa(idx))

	var steps []protocol.InjectStep
	if strings.TrimSpace(brief) != "" {
		head := "[agy-x] Working brief restored after the host compacted this conversation (built by agy-x from the transcript before compaction"
		if intent != "" {
			head += ", focused on: " + intent
		}
		head += "). It is context, not a new user request."
		steps = append(steps, protocol.UserMarkdownStep(head+"\n\n"+brief,
			fmt.Sprintf("agy-x restored the working brief after compaction (%s).", textutil.HumanBytes(int64(len(brief))))))
		if briefID > 0 {
			if err := d.store.Exec(ctx, `UPDATE compactions SET injected_at=? WHERE id=?`, store.Now(), briefID); err != nil {
				d.log.Warn("mark compaction brief injected", "err", err)
			}
		}
	}
	// Bridged rules and memories injected before the compaction are gone
	// from the model's context: allow them again.
	d.forgetInjections(ctx, c.ID, injectBridge, memory.InjectionKind)
	if st := d.bridgeInjection(ctx, cfg, c, ws, cwd, true); st != nil {
		steps = append(steps, *st)
	}
	if st := d.memoryInjection(ctx, cfg, c, ws, cwd, query); st != nil {
		steps = append(steps, *st)
	}
	d.log.Info("context restored after host compaction", "conversation", c.ID, "checkpoint_step", idx, "steps", len(steps))
	return steps
}

// savedBrief returns the newest x_context_compact brief not yet injected.
func (d *Daemon) savedBrief(ctx context.Context, conv string) (int64, string, string) {
	var id int64
	var brief, intent string
	err := d.store.DB().QueryRowContext(ctx, `SELECT id, brief, intent FROM compactions WHERE conversation_id=? AND injected_at IS NULL ORDER BY created_at DESC, id DESC LIMIT 1`, conv).Scan(&id, &brief, &intent)
	if err != nil {
		return 0, "", ""
	}
	return id, brief, intent
}

// --- memory ------------------------------------------------------------------

// extractMemories mines the steps ingested since the last extraction and
// stages candidates. Returns the number staged.
func (d *Daemon) extractMemories(ctx context.Context, c conversation) int {
	t := d.sub.phase2.tail(c.ID)
	if t == nil || c.Workspace == "" {
		return 0
	}
	if !t.acquire(ctx) {
		return 0
	}
	steps := t.pending
	t.pending, t.pendingBytes = nil, 0
	last := t.extracted
	if len(steps) > 0 {
		last = steps[len(steps)-1].Index
		t.extracted = last
	}
	t.release()
	if len(steps) == 0 {
		return 0
	}
	d.setKV(ctx, kvExtracted+c.ID, itoa(last))
	if !d.workspaceConfig(c.Workspace).Config.Memory.Enabled {
		return 0
	}
	cands := memory.Extract(c.Workspace, steps)
	for i := range cands {
		if cands[i].Evidence.Conversation == "" {
			cands[i].Evidence.Conversation = c.ID
		}
	}
	if len(cands) == 0 {
		return 0
	}
	n, err := d.sub.phase2.mem.Stage(ctx, cands)
	if err != nil {
		d.log.Warn("stage memory candidates", "conversation", c.ID, "err", err)
		return 0
	}
	d.log.Debug("memory candidates staged", "conversation", c.ID, "candidates", len(cands), "staged", n)
	return n
}

func (d *Daemon) stagedCount(ctx context.Context, ws string) int {
	n, err := d.sub.phase2.mem.PendingStaged(ctx, ws)
	if err != nil {
		return 0
	}
	return n
}

// governDue schedules governance for workspaces whose interval elapsed.
func (d *Daemon) governDue(now time.Time) {
	seen := map[string]bool{}
	for _, c := range d.convs.all() {
		ws := c.Workspace
		if ws == "" || seen[ws] {
			continue
		}
		seen[ws] = true
		cfg := d.workspaceConfig(ws).Config.Memory
		if !cfg.Enabled {
			continue
		}
		every := cfg.GovernInterval.Duration
		if every <= 0 {
			every = 30 * time.Minute
		}
		p := &d.sub.phase2
		p.governMu.Lock()
		last, ok := p.governed[ws]
		due := !ok || now.Sub(last) >= every
		p.governMu.Unlock()
		if due {
			ws := ws
			d.goJob("memory-govern", func(ctx context.Context) { d.governWorkspace(ctx, ws) })
		}
	}
}

// governWorkspace runs Stage 2 governance once at a time per workspace.
func (d *Daemon) governWorkspace(ctx context.Context, ws string) {
	p := &d.sub.phase2
	p.governMu.Lock()
	if p.governing[ws] {
		p.governMu.Unlock()
		return
	}
	p.governing[ws] = true
	p.governMu.Unlock()
	defer func() {
		p.governMu.Lock()
		delete(p.governing, ws)
		p.governed[ws] = time.Now()
		p.governMu.Unlock()
	}()
	cfg := d.workspaceConfig(ws).Config.Memory
	if !cfg.Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rep, err := p.mem.Govern(ctx, cfg, ws)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("memory governance", "workspace", ws, "err", err)
		}
		return
	}
	if rep != (memory.GovernReport{}) {
		d.log.Info("memory governance", "workspace", ws, "promoted", rep.Promoted, "merged", rep.Merged, "pruned", rep.Pruned,
			"stale", rep.MarkedStale, "archived", rep.Archived, "restored", rep.Restored)
	}
}

// --- code intelligence ---------------------------------------------------------

// codeIntel returns the language-server pool, creating it lazily. Server
// commands come only from the global configuration: language servers run
// outside the OS sandbox, so a repository must never choose what executes.
func (d *Daemon) codeIntel() *codeintel.Pool {
	cfg := d.globalConfig().CodeIntel
	hash := codeIntelHash(cfg)
	p := &d.sub.phase2
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	if p.pool != nil && p.poolHash == hash {
		return p.pool
	}
	if old := p.pool; old != nil {
		d.goJob("lsp-pool-close", func(context.Context) {
			if err := old.Close(); err != nil {
				d.log.Warn("close previous language server pool", "err", err)
			}
		})
	}
	p.pool = codeintel.NewPool(cfg, d.log.With("component", "codeintel"))
	p.poolHash = hash
	return p.pool
}

func (d *Daemon) currentPool() *codeintel.Pool {
	p := &d.sub.phase2
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	return p.pool
}

func codeIntelHash(cfg config.CodeIntelConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v|%v|%d", cfg.Enabled, cfg.IdleTTL.Duration, cfg.MaxServers)
	for _, k := range sortedKeys(cfg.Servers) {
		s := cfg.Servers[k]
		fmt.Fprintf(&b, "|%s=%q,%q,%s,%q,%v,%v", k, s.Command, s.Extensions, s.LanguageID, s.RootMarkers, s.Disabled, s.InitOptions)
	}
	return textutil.ShortHash(b.String())
}

// codeIntelEnabled honours the workspace's enable switch (the switch only
// disables; commands are global).
func (d *Daemon) codeIntelEnabled(ws string) bool {
	return d.globalConfig().CodeIntel.Enabled && d.workspaceConfig(ws).Config.CodeIntel.Enabled
}

// postWriteDiagnostics returns fresh diagnostics for files a patch touched.
type diagSummary struct {
	text string
	data any
}

const postWriteDiagBudget = 4 * time.Second

func (d *Daemon) postWriteDiagnostics(ctx context.Context, t *toolCtx, plan *patcher.Plan) *diagSummary {
	root := t.writableRoot()
	var changed, live []string
	for _, f := range plan.Files {
		changed = append(changed, f.Path)
		switch {
		case f.MoveTo != "":
			changed = append(changed, f.MoveTo)
			live = append(live, f.MoveTo)
		case f.Op != patcher.OpDelete:
			live = append(live, f.Path)
		}
	}
	d.sub.phase2.noteModified(root, changed)
	if !d.codeIntelEnabled(t.Workspace) {
		return nil
	}
	pool := d.codeIntel()
	pool.NotifyChanged(root, changed)
	live = d.serverBackedPaths(live)
	if len(live) == 0 {
		return nil
	}
	dctx, cancel := context.WithTimeout(ctx, postWriteDiagBudget)
	defer cancel()
	diags, err := pool.Diagnostics(dctx, root, live, 800*time.Millisecond)
	pending := pendingDiagPaths(err)
	if err != nil && pending == nil {
		if dctx.Err() != nil {
			return &diagSummary{text: "Diagnostics: language server still starting; call x_get_diagnostics shortly."}
		}
		return &diagSummary{text: "Diagnostics unavailable: " + err.Error()}
	}
	return &diagSummary{text: diagnosticsText(root, diags, pending, 40), data: diagRows(root, diags)}
}

// pendingDiagPaths returns the files a codeintel.ErrDiagnosticsPending
// names (nil for any other error).
func pendingDiagPaths(err error) []string {
	var pe *codeintel.PendingDiagnosticsError
	if errors.As(err, &pe) {
		return pe.Paths
	}
	return nil
}

// diagnosticsText formats diagnostics and names the files the language
// server has not finished checking, so their absence is not read as "no
// problems".
func diagnosticsText(root string, diags []codeintel.Diagnostic, pending []string, max int) string {
	if len(pending) == 0 {
		return formatDiagnostics(root, diags, max)
	}
	note := "not yet checked by the language server (call x_get_diagnostics again shortly): " + strings.Join(relAll(root, pending), ", ")
	if len(diags) == 0 {
		return "Diagnostics: " + note
	}
	return formatDiagnostics(root, diags, max) + "\nAlso " + note
}

// serverBackedPaths keeps paths whose language has a configured, installed
// server (diagnostics come only from language servers).
func (d *Daemon) serverBackedPaths(paths []string) []string {
	cfg := d.globalConfig().CodeIntel
	var out []string
	for _, p := range paths {
		ext := strings.ToLower(extOf(p))
		for _, k := range sortedKeys(cfg.Servers) {
			s := cfg.Servers[k]
			if s.Disabled || len(s.Command) == 0 || !containsFold(s.Extensions, ext) {
				continue
			}
			if _, ok := lookPathCached(s.Command[0]); ok {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// --- app state -------------------------------------------------------------------

func (d *Daemon) extendAppState(ctx context.Context, t *toolCtx, st map[string]any) {
	if t.HasConv {
		if tl := d.sub.phase2.tail(t.Conv.ID); tl != nil {
			lctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			if tl.acquire(lctx) {
				if tl.ledger != nil {
					r := tl.ledger.XRay(transcriptXRayOptions(d.workspaceConfig(t.Workspace).Config, nil))
					st["xray"] = map[string]any{
						"usedPct": r.UsedPct, "lastInputTokens": r.LastInputTokens, "contextWindow": r.ContextWindow,
						"cacheHitRatio": r.CacheHitRatio, "steps": r.Steps, "turns": r.Turns, "compactions": len(r.Compactions),
					}
				}
				tl.release()
			}
			cancel()
		}
		d.ingestAsync(t.Conv)
		d.sub.phase2.mu.Lock()
		if b, ok := d.sub.phase2.bundles[t.Conv.ID]; ok {
			st["bridge"] = b.Sources
		}
		d.sub.phase2.mu.Unlock()
	}
	if t.Workspace != "" {
		st["memory"] = d.memoryCounts(ctx, t.Workspace)
	}
	if pool := d.currentPool(); pool != nil {
		st["lsp"] = pool.Status()
	}
}

func (d *Daemon) memoryCounts(ctx context.Context, ws string) map[string]int {
	out := map[string]int{}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT status, COUNT(*) FROM memories WHERE workspace_root IN (?, '') GROUP BY status`, ws)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		var n int
		if rows.Scan(&s, &n) == nil {
			out[s] = n
		}
	}
	out["staged"] = d.stagedCount(ctx, ws)
	return out
}

// --- recently modified files ---------------------------------------------------------

type recentFiles struct {
	at map[string]time.Time
}

const recentFilesMax = 256

func (p *phase2) noteModified(root string, paths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.modified[root]
	if r == nil {
		r = &recentFiles{at: map[string]time.Time{}}
		p.modified[root] = r
	}
	now := time.Now()
	for _, f := range paths {
		if f != "" {
			r.at[f] = now
		}
	}
	if len(r.at) > recentFilesMax {
		type kv struct {
			k string
			t time.Time
		}
		all := make([]kv, 0, len(r.at))
		for k, t := range r.at {
			all = append(all, kv{k, t})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t.After(all[j].t) })
		for _, e := range all[recentFilesMax:] {
			delete(r.at, e.k)
		}
	}
}

// recent returns up to n most recently modified absolute paths under root.
func (p *phase2) recent(root string, n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.modified[root]
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.at))
	for k := range r.at {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if !r.at[out[i]].Equal(r.at[out[j]]) {
			return r.at[out[i]].After(r.at[out[j]])
		}
		return out[i] < out[j]
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func (p *phase2) pruneModified(now time.Time, maxAge time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for root, r := range p.modified {
		for k, t := range r.at {
			if now.Sub(t) > maxAge {
				delete(r.at, k)
			}
		}
		if len(r.at) == 0 {
			delete(p.modified, root)
		}
	}
}

func relAll(root string, ps []string) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, rel(root, p))
	}
	return out
}
