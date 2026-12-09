package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/vcs"
	"github.com/amemiya02/agy-x/internal/worktree"
)

// phase3 holds the Stop gate, its circuit breaker and worktree orchestration.
type phase3 struct {
	breaker *gate.Breaker
	wt      *worktree.Manager // nil when git is unavailable

	gateMu sync.Mutex
	gating map[string]bool // conversations with a gate run in flight

	// writes holds, per conversation, the paths file tools were allowed (or
	// asked) to write this turn, each with its state before the first such
	// call. The gate unions the ones that changed since with the shadow
	// diff: a write that lands before the asynchronous turn-start snapshot
	// (the snapshot wait in PreToolUse is bounded) would otherwise look
	// unchanged, while a write the user rejected leaves its stamp as it was.
	writesMu sync.Mutex
	writes   map[string]map[string]fileStamp
}

// maxTurnWrites bounds the paths remembered per conversation and turn.
const maxTurnWrites = 4096

// fileStamp is a cheap (Lstat) fingerprint of a path: any write changes the
// modification time or size, a create or delete changes exists.
type fileStamp struct {
	exists bool
	mode   os.FileMode
	size   int64
	mtime  int64
}

func stampOf(p string) fileStamp {
	fi, err := os.Lstat(p)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, mode: fi.Mode(), size: fi.Size(), mtime: fi.ModTime().UnixNano()}
}

// noteTurnWrites records the paths a file-tool call that was not denied
// writes, with their state now (before the call runs). A path keeps the
// stamp of its first write this turn.
func (p *phase3) noteTurnWrites(conv string, paths []string) {
	if conv == "" || len(paths) == 0 {
		return
	}
	p.writesMu.Lock()
	defer p.writesMu.Unlock()
	if p.writes == nil {
		p.writes = map[string]map[string]fileStamp{}
	}
	set := p.writes[conv]
	if set == nil {
		set = map[string]fileStamp{}
		p.writes[conv] = set
	}
	for _, w := range paths {
		w = filepath.Clean(w)
		if _, ok := set[w]; ok {
			continue
		}
		if len(set) >= maxTurnWrites {
			return
		}
		set[w] = stampOf(w)
	}
}

// turnWrites returns the recorded paths under root that changed since they
// were recorded, root-relative with forward slashes.
func (p *phase3) turnWrites(conv, root string) []string {
	p.writesMu.Lock()
	noted := make(map[string]fileStamp, len(p.writes[conv]))
	for w, st := range p.writes[conv] {
		noted[w] = st
	}
	p.writesMu.Unlock()
	var out []string
	for w, before := range noted {
		rel, err := filepath.Rel(root, w)
		if err != nil || rel == "." || !filepath.IsLocal(rel) || stampOf(w) == before {
			continue
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

func (p *phase3) resetTurnWrites(conv string) {
	p.writesMu.Lock()
	delete(p.writes, conv)
	p.writesMu.Unlock()
}

// forgetTurnWrites drops the entries of conversations the registry no
// longer knows (reaped).
func (d *Daemon) forgetTurnWrites() {
	p := &d.sub.phase3
	p.writesMu.Lock()
	defer p.writesMu.Unlock()
	for conv := range p.writes {
		if _, ok := d.convs.get(conv); !ok {
			delete(p.writes, conv)
		}
	}
}

// gateRetention bounds gate history: rows older than this are dropped by the
// sweeper, and each conversation keeps at most gateKeepPerConv rows.
const (
	gateRetention   = 30 * 24 * time.Hour
	gateKeepPerConv = 200
)

func (d *Daemon) initPhase3() error {
	p := &d.sub.phase3
	p.breaker = gate.NewBreaker(d.store, d.log.With("component", "gate"))
	if d.sub.git != nil {
		p.wt = worktree.New(d.store, d.sub.git, d.log.With("component", "worktree"))
	}
	p.gating = map[string]bool{}
	d.registerPhase3Tools()
	d.registerGateTools()
	d.registerWorktreeTools()
	return nil
}

func (d *Daemon) closePhase3() {}

// sweepPhase3 starts the daily retention run (see retention.go).
func (d *Daemon) sweepPhase3(now time.Time) {
	d.forgetTurnWrites()
	d.maybeRetention(now)
}

// --- Stop gate ----------------------------------------------------------------

// stopGate runs the diff-scoped quality gate when the agent tries to finish
// a turn and decides, through the circuit breaker, whether it may stop. It
// runs only when the turn ended without a tool call, the profile enables the
// gate, [gate] is enabled, files changed this turn and the circuit is not
// released. Infrastructure problems never trap the agent: they allow the
// stop and are reported as warnings.
func (d *Daemon) stopGate(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (protocol.StopOutput, []string) {
	if ws == "" {
		return protocol.StopOutput{}, nil
	}
	switch in.TerminationReason {
	case "", "NO_TOOL_CALL":
	default:
		return protocol.StopOutput{}, nil
	}
	p := &d.sub.phase3
	loaded := d.workspaceConfig(ws)
	cfg := loaded.Config
	profile, _ := d.profiles.resolve(ws)
	_, prof := cfg.ActiveProfile(profile)
	if !prof.Gate || !cfg.Gate.Enabled {
		return protocol.StopOutput{}, nil
	}
	if st, _, err := p.breaker.State(ctx, c.ID); err == nil && st == gate.CircuitReleased {
		return protocol.StopOutput{}, nil
	}
	if !p.beginGate(c.ID) {
		return protocol.StopOutput{}, []string{"agy-x gate: a gate run for this conversation is already in progress"}
	}
	defer p.endGate(c.ID)

	root := ws
	if c.Worktree != "" {
		root = c.Worktree
	}
	changed, err := d.turnChangedFiles(ctx, c, ws, root)
	if err != nil {
		return protocol.StopOutput{}, []string{"agy-x gate skipped: " + err.Error()}
	}
	if len(changed) == 0 {
		return protocol.StopOutput{}, nil
	}
	spec, err := sandbox.SpecFor(cfg, profile, ws, c.Worktree, root)
	if err != nil {
		return protocol.StopOutput{}, []string{"agy-x gate skipped: sandbox: " + err.Error()}
	}
	res, err := gate.Run(ctx, gate.Input{
		ConversationID: c.ID, Workspace: ws, Root: root, Profile: profile, Config: cfg,
		Changed: changed, Spec: spec,
	})
	if err != nil {
		return protocol.StopOutput{}, []string{"agy-x gate failed to run: " + err.Error()}
	}
	dec, err := p.breaker.Decide(ctx, c.ID, ws, cfg.Gate.MaxAttempts, res)
	if err != nil {
		return protocol.StopOutput{}, []string{"agy-x gate: recording the result failed: " + err.Error()}
	}
	if dec.Continue {
		return protocol.StopOutput{Decision: protocol.DecisionContinue, Reason: dec.Reason}, nil
	}
	if dec.Reason != "" && res.Status != gate.StatusPass {
		return protocol.StopOutput{}, []string{"agy-x gate: " + textutil.FirstLine(dec.Reason, 400)}
	}
	return protocol.StopOutput{}, nil
}

func (p *phase3) beginGate(conv string) bool {
	p.gateMu.Lock()
	defer p.gateMu.Unlock()
	if p.gating[conv] {
		return false
	}
	p.gating[conv] = true
	return true
}

func (p *phase3) endGate(conv string) {
	p.gateMu.Lock()
	delete(p.gating, conv)
	p.gateMu.Unlock()
}

// turnChangedFiles lists root-relative files changed during the current
// turn. For the workspace it compares the turn-start Shadow Git checkpoint
// with the working tree (this includes untracked and deleted files and
// excludes changes the user had before the turn). A worktree-bound
// conversation, or a workspace without a turn checkpoint, falls back to the
// uncommitted changes git reports under root.
func (d *Daemon) turnChangedFiles(ctx context.Context, c conversation, ws, root string) ([]string, error) {
	files, err := d.turnDiffFiles(ctx, c, ws, root)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f] = true
	}
	for _, f := range d.sub.phase3.turnWrites(c.ID, root) {
		if !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	sort.Strings(files)
	return files, nil
}

// turnDiffFiles is the turn's diff: the shadow diff since the turn-start
// checkpoint for the workspace, else git's changed files under root.
func (d *Daemon) turnDiffFiles(ctx context.Context, c conversation, ws, root string) ([]string, error) {
	if root == ws {
		d.waitTurnCheckpoint(ctx, c.ID, 10*time.Second)
		cur, _ := d.convs.get(c.ID)
		if cur.turnStart != "" {
			if sh := d.shadow(ctx, ws); sh != nil {
				stats, err := sh.DiffStat(ctx, cur.turnStart, "")
				if err == nil {
					out := make([]string, 0, len(stats))
					for _, s := range stats {
						out = append(out, s.Path)
					}
					return out, nil
				}
				d.log.Warn("gate: shadow diff failed; using git status", "workspace", ws, "err", err)
			}
		}
	}
	if d.sub.git == nil {
		return nil, fmt.Errorf("git is unavailable (%v)", d.sub.gitErr)
	}
	files, err := d.sub.git.ChangedFiles(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("listing changed files: %w", err)
	}
	return files, nil
}

// resetGateTurn closes the circuit for a new user turn (off the hook path).
func (d *Daemon) resetGateTurn(conv string) {
	d.sub.phase3.resetTurnWrites(conv)
	d.goJob("gate-reset", func(ctx context.Context) {
		if err := d.sub.phase3.breaker.ResetTurn(ctx, conv); err != nil && !errors.Is(err, store.ErrClosed) {
			d.log.Warn("gate: reset circuit", "conversation", conv, "err", err)
		}
	})
}

// --- gate tools -------------------------------------------------------------------

func (d *Daemon) registerGateTools() {
	d.tool("x_gate_run", d.toolGateRun)
	d.tool("app_gate_history", d.toolGateHistory)
}

func (d *Daemon) toolGateRun(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		All bool `json:"all"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	cfg := d.workspaceConfig(t.Workspace).Config
	profile, _ := d.profiles.resolve(t.Workspace)
	wt := worktreeOf(t)
	root := t.writableRoot()
	spec, err := sandbox.SpecFor(cfg, profile, t.Workspace, wt, root)
	if err != nil {
		return nil, userErrorf("sandbox: %v", err)
	}
	var changed []string
	if !a.All && t.HasConv && root == t.Workspace {
		if changed, err = d.turnChangedFiles(ctx, t.Conv, t.Workspace, root); err != nil {
			return nil, userErrorf("%v", err)
		}
		if changed == nil {
			changed = []string{}
		}
	}
	res, err := gate.Run(ctx, gate.Input{
		ConversationID: t.Conv.ID, Workspace: t.Workspace, Root: root, Profile: profile, Config: cfg,
		Changed: changed, Spec: spec, All: a.All,
	})
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	return result(gateText(res), "gate", t.Workspace, res), nil
}

// gateText is the model-facing summary of a gate result.
func gateText(r gate.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Quality gate: %s (%d check(s), %d file(s), %s).\n", r.Status, len(r.Checks), len(r.Files), r.Duration.Round(time.Millisecond))
	if r.Report != "" {
		b.WriteString(r.Report)
		if !strings.HasSuffix(r.Report, "\n") {
			b.WriteString("\n")
		}
		return b.String()
	}
	for _, c := range r.Checks {
		line := fmt.Sprintf("- %s: %s", c.Name, c.Status)
		if c.Reason != "" {
			line += " (" + c.Reason + ")"
		}
		b.WriteString(line + "\n")
	}
	if len(r.Checks) == 0 {
		b.WriteString("No check applies to the changed files.\n")
	}
	return b.String()
}

func (d *Daemon) toolGateHistory(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ConversationID string `json:"conversation_id"`
		Limit          int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	conv := a.ConversationID
	if conv == "" && t.HasConv {
		conv = t.Conv.ID
	}
	if conv == "" {
		return result("No conversation yet.", "gate-history", t.Workspace, map[string]any{"runs": []gate.RunRecord{}}), nil
	}
	runs, err := d.sub.phase3.breaker.History(ctx, conv, clampLimit(a.Limit, 20, 200))
	if err != nil {
		return nil, err
	}
	st, attempt, err := d.sub.phase3.breaker.State(ctx, conv)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"conversation": conv, "runs": runs, "circuit": st, "attempt": attempt}
	return result(fmt.Sprintf("%d gate run(s); circuit %s", len(runs), st), "gate-history", t.Workspace, data), nil
}

// --- worktree tools -----------------------------------------------------------

func (d *Daemon) registerWorktreeTools() {
	d.tool("x_worktree_create", d.toolWorktreeCreate)
	d.tool("x_worktree_list", d.toolWorktreeList)
	d.tool("x_worktree_diff", d.toolWorktreeDiff)
	d.tool("x_worktree_verify", d.toolWorktreeVerify)
	d.tool("x_worktree_merge", d.toolWorktreeMerge)
	d.tool("x_worktree_cleanup", d.toolWorktreeCleanup)
	d.tool("app_worktrees", d.toolAppWorktrees)
	d.tool("app_worktree_action", d.toolAppWorktreeAction)
}

func (d *Daemon) worktrees(t *toolCtx) (*worktree.Manager, error) {
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	m := d.sub.phase3.wt
	if m == nil {
		return nil, userErrorf("worktrees need git: %v", d.sub.gitErr)
	}
	return m, nil
}

func (d *Daemon) toolWorktreeCreate(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name    string `json:"name"`
		Base    string `json:"base"`
		Task    string `json:"task"`
		Bind    *bool  `json:"bind"`
		Restore string `json:"restore"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	if t.HasConv && t.Conv.Worktree != "" && (a.Bind == nil || *a.Bind) {
		return nil, userErrorf("this conversation is already bound to the worktree at %s; a worker handles one worktree", t.Conv.Worktree)
	}
	var w worktree.Worktree
	var restored *vcs.Archive
	if a.Restore != "" {
		if a.Base != "" {
			return nil, userErrorf("give base or restore, not both")
		}
		if w, restored, err = d.restoreWorktree(ctx, t, m, a.Restore, a.Name, a.Task); err != nil {
			return nil, userErrorf("%v", err)
		}
	} else {
		cfg := d.workspaceConfig(t.Workspace).Config
		if w, err = m.Create(ctx, cfg, t.Workspace, a.Name, a.Base, a.Task, t.Conv.ID); err != nil {
			return nil, userErrorf("%v", err)
		}
	}
	bound := false
	if t.HasConv && (a.Bind == nil || *a.Bind) {
		d.bindWorktree(t.Conv.ID, w.Path)
		bound = true
	}
	text := fmt.Sprintf("Created worktree %s at %s on branch %s from %s (%s).", w.Name, w.Path, w.Branch, w.BaseRef, shortOID(w.BaseOID))
	if restored != nil {
		text = fmt.Sprintf("Restored worktree %s at %s on branch %s from archive %s (%d file(s), archived %s).", w.Name, w.Path, w.Branch, shortOID(restored.ID), restored.Files, restored.CreatedAt.Format(time.RFC3339))
	}
	if bound {
		text += " This conversation is now bound to it: write files only under " + w.Path + "; changes elsewhere need approval."
	}
	data := map[string]any{"worktree": w, "bound": bound}
	if restored != nil {
		data["restored_from"] = restored
	}
	return result(text, "worktree", t.Workspace, data), nil
}

// bindWorktree binds a conversation to a worktree path: from now on its
// sandbox writable root is that worktree.
func (d *Daemon) bindWorktree(conv, path string) {
	d.convs.update(conv, func(c *conversation) { c.Worktree = path })
	if c, ok := d.convs.get(conv); ok {
		d.persistConversation(c)
	}
}

// unbindWorktree releases every conversation bound to path (after a merge
// or cleanup removes the worktree).
func (d *Daemon) unbindWorktree(path string) {
	for _, c := range d.convs.all() {
		if c.Worktree == path {
			d.convs.update(c.ID, func(c *conversation) { c.Worktree = "" })
			if cur, ok := d.convs.get(c.ID); ok {
				d.persistConversation(cur)
			}
		}
	}
	d.store.WriteAsync(func(tx storeTx) error {
		_, err := tx.Exec(`UPDATE conversations SET worktree='' WHERE worktree=?`, path)
		return err
	})
}

func (d *Daemon) toolWorktreeList(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	list, err := m.List(ctx, t.Workspace)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return result("No agy-x worktrees.", "worktrees", t.Workspace, map[string]any{"worktrees": list}), nil
	}
	var b strings.Builder
	for _, w := range list {
		fmt.Fprintf(&b, "%s  %s  %s  +%d/-%d", w.Name, w.Branch, w.Status, w.Ahead, w.Behind)
		if len(w.Dirty) > 0 {
			fmt.Fprintf(&b, "  %d uncommitted", len(w.Dirty))
		}
		if w.LastVerify != nil {
			fmt.Fprintf(&b, "  verify %s", w.LastVerify.Status)
		}
		if w.Task != "" {
			b.WriteString("  — " + textutil.FirstLine(w.Task, 100))
		}
		b.WriteString("\n")
	}
	return result(b.String(), "worktrees", t.Workspace, map[string]any{"worktrees": list}), nil
}

func (d *Daemon) toolWorktreeDiff(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name     string `json:"name"`
		StatOnly bool   `json:"stat_only"`
		Path     string `json:"path"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	stat, err := m.Diff(ctx, t.Workspace, a.Name, true, a.Path)
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	text := stat
	if !a.StatOnly {
		patch, err := m.Diff(ctx, t.Workspace, a.Name, false, a.Path)
		if err != nil {
			return nil, userErrorf("%v", err)
		}
		budget := textutil.ModelCap - len(stat) - 256
		if len(patch) > budget {
			patch = textutil.Truncate(patch, budget) + "\n… diff truncated; open the worktree board (x_dashboard) for the full diff, or pass path to narrow it.\n"
		}
		text = stat + "\n" + patch
	}
	if strings.TrimSpace(text) == "" {
		text = "No changes in worktree " + a.Name + "."
	}
	return result(text, "worktree-diff", t.Workspace, map[string]any{"name": a.Name, "stat": stat}), nil
}

// worktreeDiffText is the full diff the app pages through (app_diff_page).
func (d *Daemon) worktreeDiffText(ctx context.Context, t *toolCtx, name, path string) (string, error) {
	m, err := d.worktrees(t)
	if err != nil {
		return "", err
	}
	out, err := m.Diff(ctx, t.Workspace, name, false, path)
	if err != nil {
		return "", userErrorf("%v", err)
	}
	return out, nil
}

func (d *Daemon) worktreeSpec(ctx context.Context, t *toolCtx, m *worktree.Manager, name string) (*config.Config, sandbox.Spec, error) {
	cfg := d.workspaceConfig(t.Workspace).Config
	w, err := m.Get(ctx, t.Workspace, name)
	if err != nil {
		return nil, sandbox.Spec{}, userErrorf("%v", err)
	}
	profile, _ := d.profiles.resolve(t.Workspace)
	spec, err := sandbox.SpecFor(cfg, profile, t.Workspace, w.Path, w.Path)
	if err != nil {
		return nil, sandbox.Spec{}, userErrorf("sandbox: %v", err)
	}
	return cfg, spec, nil
}

func (d *Daemon) toolWorktreeVerify(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name   string   `json:"name"`
		Checks []string `json:"checks"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	cfg, spec, err := d.worktreeSpec(ctx, t, m, a.Name)
	if err != nil {
		return nil, err
	}
	res, err := m.Verify(ctx, cfg, t.Workspace, a.Name, a.Checks, spec)
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	return result("Worktree "+a.Name+": "+gateText(res), "gate", t.Workspace, map[string]any{"name": a.Name, "result": res}), nil
}

func (d *Daemon) toolWorktreeMerge(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name       string `json:"name"`
		Strategy   string `json:"strategy"`
		Message    string `json:"message"`
		SkipVerify bool   `json:"skip_verify"`
		DryRun     bool   `json:"dry_run"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	if t.HasConv && t.Conv.Worktree != "" {
		if w, gerr := m.Get(ctx, t.Workspace, a.Name); gerr == nil && w.Path == t.Conv.Worktree {
			return nil, userErrorf("a worker cannot merge its own worktree; the parent conversation or the user decides about the merge")
		}
	}
	return d.mergeWorktree(ctx, t, m, a.Name, worktree.MergeOpts{Strategy: a.Strategy, Message: a.Message, SkipVerify: a.SkipVerify, DryRun: a.DryRun})
}

func (d *Daemon) mergeWorktree(ctx context.Context, t *toolCtx, m *worktree.Manager, name string, o worktree.MergeOpts) (*protocol.ToolCallResult, error) {
	ws := t.Workspace
	o.Checkpoint = func(ctx context.Context) (string, error) {
		ck, err := d.checkpoint(ctx, ws, vcs.CheckpointOpts{ConversationID: t.Conv.ID, TurnIndex: t.Conv.Turn, Kind: vcs.KindMerge, Label: "before merging worktree " + name})
		if err != nil {
			return "", err
		}
		if ck == nil {
			return "", nil
		}
		return ck.ID, nil
	}
	w, _ := m.Get(ctx, ws, name)
	res, err := m.Merge(ctx, ws, name, o)
	if err != nil {
		data := map[string]any{"name": name, "result": res}
		return errorResultData(fmt.Sprintf("Merge of %s refused: %v", name, err), "worktree-merge", ws, data), nil
	}
	if res.Merged && w.Path != "" {
		d.unbindWorktree(w.Path)
	}
	text := res.Summary
	if text == "" {
		text = fmt.Sprintf("Worktree %s: merged=%v", name, res.Merged)
	}
	if res.CheckpointID != "" {
		text += fmt.Sprintf(" Workspace checkpoint before the merge: %s (x_rewind restores it).", shortOID(res.CheckpointID))
	}
	return result(text, "worktree-merge", ws, map[string]any{"name": name, "result": res}), nil
}

func (d *Daemon) toolWorktreeCleanup(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name      string `json:"name"`
		AllMerged bool   `json:"all_merged"`
		Force     bool   `json:"force"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	switch {
	case a.AllMerged:
		before, _ := m.List(ctx, t.Workspace)
		names, err := m.CleanupMerged(ctx, t.Workspace)
		if err != nil {
			return nil, userErrorf("%v", err)
		}
		removed := map[string]bool{}
		for _, n := range names {
			removed[n] = true
		}
		for _, w := range before {
			if removed[w.Name] {
				d.unbindWorktree(w.Path)
			}
		}
		if len(names) == 0 {
			return result("No merged worktrees to remove.", "worktrees", t.Workspace, map[string]any{"removed": names}), nil
		}
		return result("Removed merged worktrees: "+strings.Join(names, ", "), "worktrees", t.Workspace, map[string]any{"removed": names}), nil
	case a.Name == "":
		return nil, userErrorf("give name, or all_merged=true")
	}
	return d.cleanupWorktree(ctx, t, m, a.Name, a.Force)
}

// cleanupWorktree removes one worktree. A forced removal first pins the
// branch tip in the user's repository and captures the worktree's files
// losslessly into the workspace's Shadow Git, refuses when they cannot be
// captured in full, and removes nothing if the branch moved meanwhile.
func (d *Daemon) cleanupWorktree(ctx context.Context, t *toolCtx, m *worktree.Manager, name string, force bool) (*protocol.ToolCallResult, error) {
	ws := t.Workspace
	w, err := m.Get(ctx, ws, name)
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	if t.HasConv && t.Conv.Worktree == w.Path {
		return nil, userErrorf("a worker cannot remove its own worktree")
	}
	if !force {
		if err := m.Cleanup(ctx, ws, name, false); err != nil {
			return nil, userErrorf("%v", err)
		}
		d.unbindWorktree(w.Path)
		return result("Removed worktree "+name+".", "worktrees", ws, map[string]any{"removed": []string{name}}), nil
	}
	tip, pin, err := d.pinWorktreeTip(ctx, ws, w.Branch)
	if err != nil {
		return nil, userErrorf("not removed: %v", err)
	}
	archive, err := d.archiveWorktree(ctx, t, w, tip, pin)
	if err != nil {
		return nil, userErrorf("not removed: %v", err)
	}
	if err := m.CleanupForcedAt(ctx, ws, name, tip); err != nil {
		if errors.Is(err, worktree.ErrTipMoved) {
			return nil, userErrorf("%v (a commit landed while the worktree was being saved); run the cleanup again", err)
		}
		return nil, userErrorf("%v", err)
	}
	d.unbindWorktree(w.Path)
	keep := int(vcs.ArchiveRetention.Hours() / 24)
	text := "Removed worktree " + name + "."
	data := map[string]any{"removed": []string{name}}
	if pin != "" {
		text += fmt.Sprintf(" Its branch tip %s is kept as %s for %d days.", shortOID(tip), pin, keep)
		data["pinned"] = map[string]string{"ref": pin, "tip": tip}
	}
	if archive != nil {
		text += fmt.Sprintf(" Its %d file(s) were archived first in Shadow Git as %s (kept %d days); x_worktree_create with restore=%s recreates it exactly.",
			archive.Files, shortOID(archive.ID), keep, shortOID(archive.ID))
		data["archive"] = archive
	}
	return result(text, "worktrees", ws, data), nil
}

// worktreeArchiveRef prefixes the pins that keep a force-removed worktree's
// branch tip reachable in the user's repository (outside refs/heads, so they
// are no branches): refs/agy-x/archive/<unix>-<tip>. Each expires on its own
// clock, a day after the worktree's Shadow Git archive does, so the archive's
// restore always finds its commit.
const worktreeArchiveRef = "refs/agy-x/archive/"

// worktreePinRetention is how long a pin outlives its creation.
const worktreePinRetention = vcs.ArchiveRetention + 24*time.Hour

// pinWorktreeTip resolves branch and pins its tip. It returns the tip and
// the pin ref, both empty when the branch does not exist.
func (d *Daemon) pinWorktreeTip(ctx context.Context, ws, branch string) (tip, ref string, err error) {
	if d.sub.git == nil {
		return "", "", fmt.Errorf("git is unavailable")
	}
	out, err := d.sub.git.Run(ctx, ws, hardenedGit("for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)...)
	if err != nil {
		return "", "", fmt.Errorf("resolve %s: %w", branch, err)
	}
	if tip = strings.TrimSpace(string(out)); tip == "" {
		return "", "", nil
	}
	if out, err = d.sub.git.Run(ctx, ws, hardenedGit("rev-parse", "--verify", "--quiet", tip+"^{commit}")...); err != nil {
		return "", "", fmt.Errorf("%s does not point at a commit: %w", branch, err)
	}
	tip = strings.TrimSpace(string(out))
	ref = fmt.Sprintf("%s%d-%s", worktreeArchiveRef, time.Now().Unix(), tip)
	// No old value: re-pinning the same tip in the same second is a no-op.
	if _, err := d.sub.git.Run(ctx, ws, hardenedGit("update-ref", ref, tip)...); err != nil {
		return "", "", fmt.Errorf("pin the tip of %s: %w", branch, err)
	}
	return tip, ref, nil
}

// archiveWorktree stores the worktree's files (tracked, untracked and
// ignored; not empty directories) in the workspace's Shadow Git before a
// forced removal. It returns nil when the directory is already gone, and
// refuses what it cannot archive in full; the worktree is then left in place.
func (d *Daemon) archiveWorktree(ctx context.Context, t *toolCtx, w worktree.Worktree, tip, pin string) (*vcs.Archive, error) {
	if _, err := os.Lstat(w.Path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	sh := d.shadow(ctx, t.Workspace)
	if sh == nil {
		return nil, fmt.Errorf("Shadow Git is unavailable for %s (%s)", t.Workspace, d.shadowUnavailableReason(t.Workspace))
	}
	meta := map[string]string{"worktree": w.Name, "branch": w.Branch, "base_ref": w.BaseRef, "base_oid": w.BaseOID}
	if w.Task != "" {
		meta["task"] = textutil.FirstLine(w.Task, 200)
	}
	if tip != "" {
		meta["tip"] = tip
		meta["pin"] = pin
	}
	a, err := sh.ArchiveDir(ctx, w.Path, vcs.ArchiveOpts{Label: "worktree " + w.Name + " before forced removal", ConversationID: t.Conv.ID, Meta: meta})
	switch {
	case errors.Is(err, vcs.ErrCaptureLimit):
		return nil, fmt.Errorf("worktree %s is too large to archive losslessly (%v); merge it, or save it yourself and remove it with git", w.Name, err)
	case errors.Is(err, vcs.ErrUnarchivable):
		return nil, fmt.Errorf("%v; save it yourself and remove it with git", err)
	case err != nil:
		return nil, err
	}
	return a, nil
}

// restoreWorktree recreates an archived worktree: a new worktree at the
// archived branch tip (or its base when the branch had no commit of its
// own), whose files are then made identical to the archive.
func (d *Daemon) restoreWorktree(ctx context.Context, t *toolCtx, m *worktree.Manager, id, name, task string) (worktree.Worktree, *vcs.Archive, error) {
	sh := d.shadow(ctx, t.Workspace)
	if sh == nil {
		return worktree.Worktree{}, nil, fmt.Errorf("Shadow Git is unavailable for %s", t.Workspace)
	}
	a, err := sh.GetArchive(ctx, id)
	if err != nil {
		return worktree.Worktree{}, nil, err
	}
	if a.Meta["worktree"] == "" {
		return worktree.Worktree{}, nil, fmt.Errorf("archive %s is not a worktree archive", shortOID(a.ID))
	}
	if name == "" {
		name = a.Meta["worktree"]
	}
	if task == "" {
		task = a.Meta["task"]
	}
	base := a.Meta["tip"]
	if base == "" {
		base = a.Meta["base_oid"]
	}
	cfg := d.workspaceConfig(t.Workspace).Config
	w, err := m.Create(ctx, cfg, t.Workspace, name, base, task, t.Conv.ID)
	if err != nil {
		return worktree.Worktree{}, nil, err
	}
	if _, err := sh.RestoreArchive(ctx, a.ID, w.Path, true); err != nil {
		return w, a, fmt.Errorf("worktree %s was created but its files could not be restored: %w", name, err)
	}
	if w2, err := m.Get(ctx, t.Workspace, name); err == nil {
		w = w2
	}
	return w, a, nil
}

// pruneWorktreeArchiveRefs drops the branch pins older than
// worktreePinRetention. A pin's age is in its name, so this needs nothing
// from Shadow Git; names it cannot parse are left alone.
func (d *Daemon) pruneWorktreeArchiveRefs(ctx context.Context, ws string, now time.Time) error {
	if d.sub.git == nil {
		return nil
	}
	out, err := d.sub.git.Run(ctx, ws, hardenedGit("for-each-ref", "--format=%(refname)%00%(objectname)", strings.TrimSuffix(worktreeArchiveRef, "/"))...)
	if err != nil {
		return err
	}
	cutoff := now.Add(-worktreePinRetention).Unix()
	var errs []error
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		ref, oid, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		stamp, _, ok := strings.Cut(strings.TrimPrefix(ref, worktreeArchiveRef), "-")
		sec, err := strconv.ParseInt(stamp, 10, 64)
		if !ok || err != nil || sec >= cutoff {
			continue
		}
		if _, err := d.sub.git.Run(ctx, ws, hardenedGit("update-ref", "-d", ref, oid)...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// hardenedGit runs git in the user's repository without its hooks.
func hardenedGit(args ...string) []string {
	return append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.fsmonitor=false"}, args...)
}

func (d *Daemon) toolAppWorktrees(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	list, err := m.List(ctx, t.Workspace)
	if err != nil {
		return nil, err
	}
	cfg := d.workspaceConfig(t.Workspace).Config
	data := map[string]any{"worktrees": list, "maxActive": cfg.Worktree.MaxActive}
	return result(fmt.Sprintf("%d worktree(s)", len(list)), "worktrees", t.Workspace, data), nil
}

// toolAppWorktreeAction runs a board action. Board actions are the user's
// own clicks, so a worker-bound conversation does not restrict them.
func (d *Daemon) toolAppWorktreeAction(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Name     string `json:"name"`
		Action   string `json:"action"`
		Strategy string `json:"strategy"`
		Force    bool   `json:"force"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	m, err := d.worktrees(t)
	if err != nil {
		return nil, err
	}
	user := *t
	user.HasConv, user.Conv = false, conversation{}
	switch a.Action {
	case "refresh":
		w, err := m.Get(ctx, t.Workspace, a.Name)
		if err != nil {
			return nil, userErrorf("%v", err)
		}
		return result(w.Name+": "+w.Status, "worktree", t.Workspace, map[string]any{"worktree": w}), nil
	case "verify":
		cfg, spec, err := d.worktreeSpec(ctx, t, m, a.Name)
		if err != nil {
			return nil, err
		}
		res, err := m.Verify(ctx, cfg, t.Workspace, a.Name, nil, spec)
		if err != nil {
			return nil, userErrorf("%v", err)
		}
		return result(gateText(res), "gate", t.Workspace, map[string]any{"name": a.Name, "result": res}), nil
	case "preflight":
		pf, err := m.Preflight(ctx, t.Workspace, a.Name)
		if err != nil {
			return nil, userErrorf("%v", err)
		}
		text := fmt.Sprintf("%s → %s: %d commit(s), clean=%v", a.Name, pf.Target, pf.Commits, pf.Clean)
		if len(pf.Conflicts) > 0 {
			text += ", conflicts: " + strings.Join(pf.Conflicts, ", ")
		}
		return result(text, "worktree", t.Workspace, map[string]any{"name": a.Name, "preflight": pf}), nil
	case "merge":
		return d.mergeWorktree(ctx, &user, m, a.Name, worktree.MergeOpts{Strategy: a.Strategy})
	case "cleanup":
		return d.cleanupWorktree(ctx, &user, m, a.Name, a.Force)
	}
	return nil, userErrorf("unknown action %q", a.Action)
}

// --- ctl ------------------------------------------------------------------------

// registerCtl registers control methods used by `agy-x ctl`.
func (d *Daemon) registerCtl() {
	d.register(protocol.MethodCtlGC, d.rpcCtlGC)
	d.register(protocol.MethodDoctor, d.rpcDoctor)
}
