package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/patcher"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/vcs"
)

func (d *Daemon) registerPhase1Tools() {
	d.tool("x_patch_apply", d.toolPatchApply)
	d.tool("x_checkpoint_list", d.toolCheckpointList)
	d.tool("x_checkpoint_create", d.toolCheckpointCreate)
	d.tool("x_rewind", d.toolRewind)
	d.tool("x_policy_explain", d.toolPolicyExplain)
	d.tool("x_profile", d.toolProfile)
	d.tool("app_checkpoints", d.toolAppCheckpoints)
	d.tool("app_rewind", d.toolRewind)
	d.tool("app_profile_set", d.toolAppProfileSet)
	d.tool("app_policy_audit", d.toolAppPolicyAudit)
	d.tool("app_ui_state", d.toolUIState)
	d.tool("app_diff_page", d.toolAppDiffPage)
	d.tool("app_state", d.toolAppState)
}

func (d *Daemon) requireWorkspace(t *toolCtx) error {
	if t.Workspace == "" {
		return userErrorf("no workspace: open a folder in Antigravity (or pass \"workspace\") first")
	}
	return nil
}

// writableRoot is the primary writable root for the call: the bound
// worktree when the conversation has one, otherwise the workspace.
func (t *toolCtx) writableRoot() string {
	if t.HasConv && t.Conv.Worktree != "" {
		return t.Conv.Worktree
	}
	return t.Workspace
}

// --- x_patch_apply ------------------------------------------------------------

type patchArgs struct {
	Patch  string `json:"patch"`
	DryRun bool   `json:"dry_run"`
	Cwd    string `json:"cwd"`
}

type patchCard struct {
	DryRun       bool               `json:"dryRun"`
	Files        []patchFileSummary `json:"files"`
	Added        int                `json:"added"`
	Removed      int                `json:"removed"`
	CheckpointID string             `json:"checkpointId,omitempty"`
	Diff         string             `json:"diff"`
	Warnings     []string           `json:"warnings,omitempty"`
	Diagnostics  any                `json:"diagnostics,omitempty"`
}

type patchFileSummary struct {
	Op      string `json:"op"`
	Path    string `json:"path"`
	MoveTo  string `json:"moveTo,omitempty"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

func (d *Daemon) toolPatchApply(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a patchArgs
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	return d.applyPatchText(ctx, t, a, "x_patch_apply")
}

// applyPatchText verifies and atomically applies a patch for any daemon
// writer (x_patch_apply, x_semantic_rename): project-only writable roots, a
// Shadow Git checkpoint with captured originals first, fresh diagnostics after.
func (d *Daemon) applyPatchText(ctx context.Context, t *toolCtx, a patchArgs, origin string) (*protocol.ToolCallResult, error) {
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Patch) == "" {
		return nil, userErrorf("patch is empty")
	}
	loaded := d.workspaceConfig(t.Workspace)
	cfg := loaded.Config
	profile, _ := d.profiles.resolve(t.Workspace)
	_, prof := cfg.ActiveProfile(profile)
	if prof.Sandbox == config.SandboxReadOnly && !a.DryRun {
		return nil, userErrorf("profile %q is read-only: file writes are disabled (switch with /profile dev)", profile)
	}
	root := t.writableRoot()
	spec, err := sandbox.SpecFor(cfg, profile, t.Workspace, worktreeOf(t), root)
	if err != nil {
		return nil, err
	}
	cwd := root
	if a.Cwd != "" {
		cwd = a.Cwd
		if !filepath.IsAbs(cwd) {
			cwd = filepath.Join(root, cwd)
		}
	}
	p, err := patcher.Parse(a.Patch)
	if err != nil {
		return nil, userErrorf("patch parse error: %v", err)
	}
	opts := patcher.Options{
		Root:          root,
		Cwd:           cwd,
		WritableRoots: patchWritableRoots(cfg, spec, root, t.Workspace),
		DenyWrite:     cfg.Sandbox.DenyWrite,
	}
	plan, err := patcher.Verify(p, opts)
	if err != nil {
		var ve *patcher.VerifyError
		if errors.As(err, &ve) {
			return errorResultData("Patch verification failed; nothing was written.\n"+formatProblems(ve, root), "patch", t.Workspace, ve.Problems), nil
		}
		return nil, userErrorf("patch rejected; nothing was written: %v", err)
	}
	card := patchCard{DryRun: a.DryRun, Added: plan.Added, Removed: plan.Removed, Diff: textutil.Truncate(plan.Diff, 200<<10)}
	for _, f := range plan.Files {
		card.Files = append(card.Files, patchFileSummary{Op: string(f.Op), Path: rel(t.Workspace, f.Path), MoveTo: rel(t.Workspace, f.MoveTo), Added: f.Added, Removed: f.Removed})
	}
	if a.DryRun {
		return result(fmt.Sprintf("Dry run OK: %d file(s), +%d -%d. Nothing written.\n\n%s", len(plan.Files), plan.Added, plan.Removed, plan.Diff), "patch", t.Workspace, card), nil
	}
	var ckID string
	hooks := patcher.Hooks{BeforeApply: func(pl *patcher.Plan) error {
		ck, warn := d.prePatchCheckpoint(ctx, t, pl, origin)
		if warn != "" {
			card.Warnings = append(card.Warnings, warn)
		}
		if ck != nil {
			ckID = ck.ID
		}
		return nil
	}}
	res, err := patcher.Apply(plan, opts, hooks)
	if err != nil {
		return nil, userErrorf("patch failed: %v", err)
	}
	card.CheckpointID = ckID
	card.Added, card.Removed = res.Added, res.Removed
	var b strings.Builder
	fmt.Fprintf(&b, "Applied %d file(s), +%d -%d.", len(res.Files), res.Added, res.Removed)
	if ckID != "" {
		fmt.Fprintf(&b, " Undo with x_rewind checkpoint_id=%s.", shortID(ckID))
	}
	for _, w := range card.Warnings {
		fmt.Fprintf(&b, "\nWarning: %s", w)
	}
	for _, f := range card.Files {
		fmt.Fprintf(&b, "\n  %s %s (+%d -%d)", f.Op, f.Path, f.Added, f.Removed)
	}
	if diag := d.postWriteDiagnostics(ctx, t, plan); diag != nil {
		card.Diagnostics = diag.data
		b.WriteString("\n\n")
		b.WriteString(diag.text)
	}
	return result(b.String(), "patch", t.Workspace, card), nil
}

// prePatchCheckpoint snapshots the workspace and captures every original
// (including gitignored files and deletions) before the patch writes.
func (d *Daemon) prePatchCheckpoint(ctx context.Context, t *toolCtx, pl *patcher.Plan, origin string) (*vcs.Checkpoint, string) {
	ws := t.writableRoot()
	sh := d.shadow(ctx, ws)
	if sh == nil {
		return nil, "no checkpoint taken (git unavailable or workspace not snapshot-safe); the change cannot be rewound"
	}
	label := fmt.Sprintf("before %s (%d file(s))", origin, len(pl.Files))
	ck, err := d.checkpoint(ctx, ws, vcs.CheckpointOpts{ConversationID: t.Conv.ID, TurnIndex: t.Conv.Turn, Kind: vcs.Kind("patch"), Label: label})
	if err != nil {
		return nil, "checkpoint failed: " + err.Error()
	}
	var existing []string
	for _, f := range pl.Files {
		if f.Existed {
			existing = append(existing, f.Path)
		}
	}
	if len(existing) > 0 {
		reason := "pre-write"
		blobs, err := sh.CaptureFiles(existing, reason)
		if err != nil {
			return ck, "capturing originals failed: " + err.Error()
		}
		for i := range blobs {
			for _, f := range pl.Files {
				if f.Op == patcher.OpDelete && rel(ws, f.Path) == blobs[i].Path {
					blobs[i].Reason = "delete"
				}
			}
		}
		d.attachBlobs(ck.ID, blobs)
	}
	if t.HasConv {
		d.convs.update(t.Conv.ID, func(c *conversation) { c.lastCheckpoint = ck.ID })
	}
	return ck, ""
}

// patchWritableRoots bounds x_patch_apply to the project: the workspace (or
// bound worktree) plus explicitly configured writable_roots that the sandbox
// also grants. The sandbox's extra_writable scratch and cache locations
// (temp dirs, build caches) are for commands, never for source edits.
func patchWritableRoots(cfg *config.Config, spec sandbox.Spec, root, ws string) []string {
	granted := map[string]bool{}
	for _, r := range spec.WritableRoots {
		granted[r] = true
	}
	roots := []string{root}
	for _, w := range cfg.Sandbox.WritableRoots {
		p := paths.ExpandVars(w)
		if !filepath.IsAbs(p) {
			p = filepath.Join(ws, p)
		}
		c, err := paths.CanonicalDir(p)
		if err != nil || c == root || !granted[c] {
			continue
		}
		roots = append(roots, c)
	}
	return roots
}

func worktreeOf(t *toolCtx) string {
	if t.HasConv {
		return t.Conv.Worktree
	}
	return ""
}

func formatProblems(ve *patcher.VerifyError, root string) string {
	var b strings.Builder
	for _, p := range ve.Problems {
		fmt.Fprintf(&b, "- %s", rel(root, p.Path))
		if p.Hunk > 0 {
			fmt.Fprintf(&b, " (hunk %d)", p.Hunk)
		}
		fmt.Fprintf(&b, ": %s", p.Reason)
		if p.Nearest != "" {
			fmt.Fprintf(&b, "\n  nearest match:\n%s", indent(textutil.Truncate(p.Nearest, 1200), "    "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func errorResultData(text, card, ws string, data any) *protocol.ToolCallResult {
	r := result(text, card, ws, data)
	r.IsError = true
	return r
}

// --- checkpoints ----------------------------------------------------------------

type checkpointRow struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Label          string `json:"label"`
	ConversationID string `json:"conversationId"`
	TurnIndex      int    `json:"turnIndex"`
	FilesChanged   int    `json:"filesChanged"`
	CreatedAt      int64  `json:"createdAt"`
	Blobs          int    `json:"blobs"`
}

func (d *Daemon) listCheckpoints(ctx context.Context, ws, conv string, offset, limit int) ([]checkpointRow, error) {
	q := `SELECT c.id, c.kind, c.label, c.conversation_id, c.turn_index, c.files_changed, c.created_at,
  (SELECT COUNT(*) FROM checkpoint_blobs b WHERE b.checkpoint_id=c.id)
FROM checkpoints c WHERE c.workspace_root=?`
	args := []any{ws}
	if conv != "" {
		q += ` AND c.conversation_id=?`
		args = append(args, conv)
	}
	q += ` ORDER BY c.created_at DESC, c.rowid DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := d.store.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []checkpointRow
	for rows.Next() {
		var r checkpointRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.Label, &r.ConversationID, &r.TurnIndex, &r.FilesChanged, &r.CreatedAt, &r.Blobs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *Daemon) toolCheckpointList(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Limit            int  `json:"limit"`
		ConversationOnly bool `json:"conversation_only"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	conv := ""
	if a.ConversationOnly && t.HasConv {
		conv = t.Conv.ID
	}
	ws := t.writableRoot()
	rows, err := d.listCheckpoints(ctx, ws, conv, 0, clampLimit(a.Limit, 20, 100))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return result("No checkpoints yet for "+ws+". They are taken automatically at the start of every turn and before x_patch_apply.", "checkpoints", ws, map[string]any{"items": []any{}}), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d checkpoint(s), newest first:\n", len(rows))
	for _, r := range rows {
		fmt.Fprintf(&b, "%s  %-13s turn %-3d %3d file(s)  %s  %s\n", shortID(r.ID), r.Kind, r.TurnIndex, r.FilesChanged,
			time.UnixMilli(r.CreatedAt).Format("15:04:05"), r.Label)
	}
	return result(b.String(), "checkpoints", ws, map[string]any{"items": rows}), nil
}

func (d *Daemon) toolAppCheckpoints(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	off, lim := parseCursor(a.Cursor), clampLimit(a.Limit, 50, 500)
	rows, err := d.listCheckpoints(ctx, t.writableRoot(), "", off, lim)
	if err != nil {
		return nil, err
	}
	return result("", "checkpoints", t.Workspace, map[string]any{"items": rows, "nextCursor": nextCursor(off, len(rows), lim)}), nil
}

func (d *Daemon) toolCheckpointCreate(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Label string `json:"label"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	if a.Label == "" {
		a.Label = "manual"
	}
	ws := t.writableRoot()
	if d.shadow(ctx, ws) == nil {
		return nil, userErrorf("checkpoints unavailable: %s", d.shadowUnavailableReason(ws))
	}
	ck, err := d.checkpoint(ctx, ws, vcs.CheckpointOpts{ConversationID: t.Conv.ID, TurnIndex: t.Conv.Turn, Kind: vcs.Kind("manual"), Label: a.Label})
	if err != nil {
		return nil, err
	}
	row := checkpointRow{ID: ck.ID, Kind: string(ck.Kind), Label: ck.Label, ConversationID: ck.ConversationID, TurnIndex: ck.TurnIndex, FilesChanged: ck.FilesChanged, CreatedAt: ck.CreatedAt.UnixMilli()}
	return result(fmt.Sprintf("Checkpoint %s created (%s, %d file(s) changed since the previous one).", shortID(ck.ID), a.Label, ck.FilesChanged), "checkpoints", ws, map[string]any{"items": []checkpointRow{row}, "created": row}), nil
}

func (d *Daemon) shadowUnavailableReason(ws string) string {
	if d.sub.git == nil {
		if d.sub.gitErr != nil {
			return "git not found (" + d.sub.gitErr.Error() + ")"
		}
		return "git not found"
	}
	if !snapshotSafe(ws) {
		return ws + " is not snapshot-safe (home or filesystem root)"
	}
	return "shadow repository could not be opened (see daemon log)"
}

// --- rewind ------------------------------------------------------------------------

type rewindCard struct {
	Target   string   `json:"target"`
	SafetyID string   `json:"safetyId,omitempty"`
	Restored []string `json:"restored"`
	Removed  []string `json:"removed"`
	Skipped  []string `json:"skipped,omitempty"`
	DryRun   bool     `json:"dryRun"`
}

func (d *Daemon) toolRewind(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		CheckpointID string   `json:"checkpoint_id"`
		Paths        []string `json:"paths"`
		DryRun       bool     `json:"dry_run"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	ws := t.writableRoot()
	profile, _ := d.profiles.resolve(t.Workspace)
	_, prof := d.workspaceConfig(t.Workspace).Config.ActiveProfile(profile)
	if prof.Sandbox == config.SandboxReadOnly && !a.DryRun {
		return nil, userErrorf("profile %q is read-only: rewind is disabled (use dry_run, or /profile dev)", profile)
	}
	sh := d.shadow(ctx, ws)
	if sh == nil {
		return nil, userErrorf("rewind unavailable: %s", d.shadowUnavailableReason(ws))
	}
	id, err := d.resolveCheckpointID(ctx, ws, t, a.CheckpointID)
	if err != nil {
		return nil, err
	}
	extra, err := d.checkpointBlobs(ctx, id)
	if err != nil {
		return nil, err
	}
	res, err := sh.Rewind(ctx, id, vcs.RewindOpts{Paths: a.Paths, DryRun: a.DryRun, ConversationID: t.Conv.ID, ExtraBlobs: extra})
	if err != nil {
		return nil, userErrorf("rewind failed: %v", err)
	}
	if res.SafetyID != "" {
		if ck, err := sh.Get(ctx, res.SafetyID); err == nil {
			if err := d.recordCheckpointSync(ctx, ws, ck); err != nil {
				d.log.Warn("record safety checkpoint", "err", err)
			}
		}
	}
	if !a.DryRun {
		changed := make([]string, 0, len(res.Restored)+len(res.Removed))
		for _, p := range append(append([]string(nil), res.Restored...), res.Removed...) {
			changed = append(changed, filepath.Join(ws, filepath.FromSlash(p)))
		}
		d.afterWorkspaceWrite(ws, changed)
	}
	var skipped []string
	for _, sp := range res.Skipped {
		skipped = append(skipped, sp.Path+" ("+sp.Reason+")")
	}
	card := rewindCard{Target: id, SafetyID: res.SafetyID, Restored: res.Restored, Removed: res.Removed, Skipped: skipped, DryRun: a.DryRun}
	var b strings.Builder
	verb := "Rewound"
	if a.DryRun {
		verb = "Dry run: would rewind"
	}
	fmt.Fprintf(&b, "%s to %s: %d file(s) restored, %d removed, %d unchanged.", verb, shortID(id), len(res.Restored), len(res.Removed), res.Unchanged)
	if res.SafetyID != "" {
		fmt.Fprintf(&b, " Undo with x_rewind checkpoint_id=%s.", shortID(res.SafetyID))
	}
	listPaths(&b, "restored", res.Restored, 50)
	listPaths(&b, "removed", res.Removed, 50)
	listPaths(&b, "skipped for safety (left unchanged)", skipped, 50)
	return result(b.String(), "rewind", ws, card), nil
}

// resolveCheckpointID accepts a full id, a unique prefix, or "" (start of
// the current turn).
func (d *Daemon) resolveCheckpointID(ctx context.Context, ws string, t *toolCtx, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		if !t.HasConv {
			return "", userErrorf("checkpoint_id required (no active conversation)")
		}
		if t.Conv.turnStart != "" {
			return t.Conv.turnStart, nil
		}
		var got string
		err := d.store.DB().QueryRowContext(ctx, `SELECT id FROM checkpoints WHERE workspace_root=? AND conversation_id=? AND turn_index<=? AND kind IN ('turn','stop') ORDER BY turn_index DESC, created_at DESC LIMIT 1`,
			ws, t.Conv.ID, t.Conv.Turn).Scan(&got)
		if errors.Is(err, sql.ErrNoRows) {
			return "", userErrorf("no checkpoint for the start of turn %d; pass checkpoint_id (see x_checkpoint_list)", t.Conv.Turn)
		}
		return got, err
	}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT id FROM checkpoints WHERE workspace_root=? AND id LIKE ? LIMIT 2`, ws, id+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", err
		}
		ids = append(ids, s)
	}
	switch len(ids) {
	case 0:
		// Not (yet) recorded in the DB: ask Shadow Git, which also resolves
		// unique prefixes and rejects commits that are not checkpoints.
		if sh := d.shadow(ctx, ws); sh != nil {
			if ck, err := sh.Get(ctx, id); err == nil {
				d.recordCheckpoint(ws, ck)
				return ck.ID, nil
			}
		}
		return "", userErrorf("unknown checkpoint %q (see x_checkpoint_list)", id)
	case 1:
		return ids[0], nil
	}
	return "", userErrorf("checkpoint prefix %q is ambiguous", id)
}

func (d *Daemon) checkpointBlobs(ctx context.Context, id string) ([]vcs.PathBlob, error) {
	rows, err := d.store.DB().QueryContext(ctx, `SELECT path, blob_oid, mode, reason FROM checkpoint_blobs WHERE checkpoint_id=? ORDER BY created_at, path`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vcs.PathBlob
	for rows.Next() {
		var b vcs.PathBlob
		if err := rows.Scan(&b.Path, &b.OID, &b.Mode, &b.Reason); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- policy explain / profile ------------------------------------------------------

func (d *Daemon) toolPolicyExplain(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Command string `json:"command"`
		Path    string `json:"path"`
		Tool    string `json:"tool"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if a.Command == "" && a.Path == "" {
		return nil, userErrorf("command or path required")
	}
	loaded := d.workspaceConfig(t.Workspace)
	eng, err := d.engine(loaded)
	if err != nil {
		return nil, err
	}
	profile, src := d.profiles.resolve(t.Workspace)
	args := map[string]any{}
	tool := a.Tool
	if a.Command != "" {
		if tool == "" {
			tool = "run_command"
		}
		args["CommandLine"] = a.Command
	} else {
		if tool == "" {
			tool = "view_file"
		}
		args["AbsolutePath"] = a.Path
	}
	res := eng.Evaluate(policy.Request{Tool: tool, Args: args, Workspace: t.Workspace, Worktree: worktreeOf(t), Cwd: t.Workspace, Profile: profile,
		ConversationID: t.Conv.ID, SandboxAvailable: d.sub.caps.Available})
	var b strings.Builder
	fmt.Fprintf(&b, "Decision: %s", res.Decision)
	if res.RuleID != "" {
		fmt.Fprintf(&b, " (rule %s)", res.RuleID)
	}
	fmt.Fprintf(&b, "\nProfile: %s (%s); sandbox %s; network %v; wrapped %v\n", res.Profile, src, res.SandboxMode, res.Network, res.Wrap)
	if res.Reason != "" {
		fmt.Fprintf(&b, "Reason: %s\n", res.Reason)
	}
	if !d.sub.caps.Available {
		fmt.Fprintf(&b, "Note: OS sandbox unavailable here (%s).\n", d.sub.caps.Detail)
	}
	b.WriteString("Trace:\n")
	for _, s := range res.Trace {
		fmt.Fprintf(&b, "  %-10s %-34s %-9s %s\n", s.Stage, s.RuleID, s.Decision, s.Note)
	}
	return result(b.String(), "policy", t.Workspace, res), nil
}

func (d *Daemon) toolProfile(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Set string `json:"set"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	if a.Set != "" {
		if err := d.profiles.set(ctx, t.Workspace, a.Set); err != nil {
			return nil, err
		}
	}
	return d.profileText(t.Workspace, a.Set != ""), nil
}

func (d *Daemon) toolAppProfileSet(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Profile string `json:"profile"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	if err := d.profiles.set(ctx, t.Workspace, a.Profile); err != nil {
		return nil, err
	}
	return d.profileText(t.Workspace, true), nil
}

func (d *Daemon) profileText(ws string, switched bool) *protocol.ToolCallResult {
	pr := d.profileResult(ws)
	cfg := d.workspaceConfig(ws).Config
	_, prof := cfg.ActiveProfile(pr.Profile)
	verb := "Active profile"
	if switched {
		verb = "Switched to profile"
	}
	text := fmt.Sprintf("%s: %s (%s)\n%s\nSandbox %s, network %v, approval %s, fail %s, gate %v.\nAvailable: %s",
		verb, pr.Profile, pr.Source, prof.Description, prof.Sandbox, prof.Network, prof.Approval, prof.FailMode, prof.Gate, strings.Join(pr.Available, ", "))
	return result(text, "profile", ws, map[string]any{"profile": pr, "settings": prof})
}

// --- policy audit / diff / state -------------------------------------------------

func (d *Daemon) toolAppPolicyAudit(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ConversationID string `json:"conversation_id"`
		Cursor         string `json:"cursor"`
		Limit          int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	off, lim := parseCursor(a.Cursor), clampLimit(a.Limit, 100, 500)
	q := `SELECT id, conversation_id, workspace_root, tool_name, subject, decision, rule_id, reason, profile, sandbox_mode, wrapped, created_at FROM policy_audit`
	var args []any
	if a.ConversationID != "" {
		q += ` WHERE conversation_id=?`
		args = append(args, a.ConversationID)
	} else if t.Workspace != "" {
		q += ` WHERE workspace_root=?`
		args = append(args, t.Workspace)
	}
	q += ` ORDER BY id DESC LIMIT ? OFFSET ?`
	args = append(args, lim, off)
	rows, err := d.store.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		ID           int64  `json:"id"`
		Conversation string `json:"conversationId"`
		Workspace    string `json:"workspace"`
		Tool         string `json:"tool"`
		Subject      string `json:"subject"`
		Decision     string `json:"decision"`
		RuleID       string `json:"ruleId"`
		Reason       string `json:"reason"`
		Profile      string `json:"profile"`
		SandboxMode  string `json:"sandboxMode"`
		Wrapped      bool   `json:"wrapped"`
		CreatedAt    int64  `json:"createdAt"`
	}
	var out []row
	for rows.Next() {
		var r row
		var wrapped int
		if err := rows.Scan(&r.ID, &r.Conversation, &r.Workspace, &r.Tool, &r.Subject, &r.Decision, &r.RuleID, &r.Reason, &r.Profile, &r.SandboxMode, &wrapped, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Wrapped = wrapped != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result("", "policy-audit", t.Workspace, map[string]any{"items": out, "nextCursor": nextCursor(off, len(out), lim)}), nil
}

func (d *Daemon) toolAppDiffPage(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Source       string `json:"source"`
		Name         string `json:"name"`
		CheckpointID string `json:"checkpoint_id"`
		File         string `json:"file"`
		Cursor       string `json:"cursor"`
		Limit        int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	var diff string
	var err error
	switch a.Source {
	case "checkpoint", "working":
		ws := t.writableRoot()
		sh := d.shadow(ctx, ws)
		if sh == nil {
			return nil, userErrorf("diff unavailable: %s", d.shadowUnavailableReason(ws))
		}
		from := a.CheckpointID
		if from == "" {
			rows, lerr := d.listCheckpoints(ctx, ws, "", 0, 1)
			if lerr != nil || len(rows) == 0 {
				return nil, userErrorf("no checkpoint to diff against")
			}
			from = rows[0].ID
		} else if from, err = d.resolveCheckpointID(ctx, ws, t, from); err != nil {
			return nil, err
		}
		var ps []string
		if a.File != "" {
			ps = []string{a.File}
		}
		diff, err = sh.Diff(ctx, from, "", ps)
	case "worktree":
		diff, err = d.worktreeDiffText(ctx, t, a.Name, a.File)
	default:
		return nil, userErrorf("unknown diff source %q", a.Source)
	}
	if err != nil {
		return nil, err
	}
	return result("", "diff", t.Workspace, pageLines(diff, parseCursor(a.Cursor), clampLimit(a.Limit, 400, 5000))), nil
}

// pageLines slices text into line pages for the UI.
func pageLines(text string, offset, limit int) map[string]any {
	lines := strings.Split(text, "\n")
	if offset > len(lines) {
		offset = len(lines)
	}
	end := offset + limit
	if end > len(lines) {
		end = len(lines)
	}
	next := ""
	if end < len(lines) {
		next = fmt.Sprintf("o%d", end)
	}
	return map[string]any{"lines": lines[offset:end], "total": len(lines), "nextCursor": next}
}

func (d *Daemon) toolAppState(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		View string `json:"view"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	st := map[string]any{
		"view":      a.View,
		"workspace": t.Workspace,
		"sandbox":   d.sub.caps,
		"daemon":    d.status(),
	}
	if t.Workspace != "" {
		st["profile"] = d.profileResult(t.Workspace)
		rows, err := d.listCheckpoints(ctx, t.writableRoot(), "", 0, 5)
		if err == nil {
			st["checkpoints"] = rows
		}
	}
	if t.HasConv {
		st["conversation"] = map[string]any{"id": t.Conv.ID, "turn": t.Conv.Turn, "worktree": t.Conv.Worktree, "model": t.Conv.Model, "lastSeen": t.Conv.LastSeen.UnixMilli()}
	}
	d.extendAppState(ctx, t, st)
	return result("", "state", t.Workspace, st), nil
}

// --- helpers -------------------------------------------------------------------------

func rel(root, p string) string {
	if p == "" || root == "" {
		return p
	}
	if r, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(r, "..") {
		return filepath.ToSlash(r)
	}
	return p
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func indent(s, pfx string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = pfx + lines[i]
	}
	return strings.Join(lines, "\n")
}

func listPaths(b *strings.Builder, label string, ps []string, max int) {
	if len(ps) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s:", label)
	for i, p := range ps {
		if i == max {
			fmt.Fprintf(b, "\n  … %d more", len(ps)-max)
			break
		}
		fmt.Fprintf(b, "\n  %s", p)
	}
}

func nowMS() int64 { return store.Now() }
