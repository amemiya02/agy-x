package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// preToolCheckpointWait bounds how long a mutating PreToolUse waits for the
// turn checkpoint still being written (so the snapshot precedes the command).
const preToolCheckpointWait = 90 * time.Millisecond

func (d *Daemon) registerHooks() {
	for _, ev := range protocol.AllEvents {
		ev := ev
		d.register(ev.Method(), func(ctx context.Context, raw json.RawMessage) (any, error) {
			var req protocol.HookRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, protocol.Errorf(protocol.CodeInvalidParams, "%s: %v", ev, err)
			}
			start := time.Now()
			out, warnings := d.dispatchHook(ctx, ev, &req.Input)
			b, err := json.Marshal(out)
			if err != nil {
				return nil, err
			}
			d.recordHookEvent(ev, &req.Input, out, time.Since(start))
			return protocol.HookResponse{Output: b, Warnings: warnings}, nil
		})
	}
}

// dispatchHook routes one event. It never returns an error: every failure is
// mapped to the event's safe output by the handler itself.
func (d *Daemon) dispatchHook(ctx context.Context, ev protocol.Event, in *protocol.HookInput) (any, []string) {
	ws := workspaceOf(in)
	c, isNew := d.convs.observe(in, ev, ws)
	if isNew {
		d.restoreConversation(ctx, c.ID)
		c, _ = d.convs.get(c.ID)
	}
	defer func() {
		cur, _ := d.convs.get(c.ID)
		d.persistConversation(cur)
	}()
	switch ev {
	case protocol.EventSessionStart:
		return d.onSessionStart(ctx, in, c, ws)
	case protocol.EventPreInvocation:
		return d.onPreInvocation(ctx, in, c, ws)
	case protocol.EventPostInvocation:
		return d.onPostInvocation(ctx, in, c, ws)
	case protocol.EventPreToolUse:
		return d.onPreToolUse(ctx, in, c, ws), nil
	case protocol.EventPostToolUse:
		return d.onPostToolUse(ctx, in, c, ws)
	case protocol.EventStop:
		return d.onStop(ctx, in, c, ws)
	}
	return struct{}{}, nil
}

func (d *Daemon) onSessionStart(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	out := protocol.InjectOutput{}
	if ws != "" {
		d.startTurnCheckpoint(c.ID, ws, 0, vcs.Kind("turn"), "session start")
	}
	steps, warnings := d.sessionInjections(ctx, in, c, ws)
	out.InjectSteps = append(out.InjectSteps, steps...)
	return out, warnings
}

func (d *Daemon) onPreInvocation(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	out := protocol.InjectOutput{}
	if turn, isNew := d.convs.beginTurn(c.ID, turnKey(in)); isNew && ws != "" {
		label := "turn " + itoa(turn)
		if u := strings.TrimSpace(textutil.FirstLine(in.LastUserInput, 200)); u != "" {
			label += ": " + truncateRunes(u, 80)
		}
		d.startTurnCheckpoint(c.ID, ws, turn, vcs.Kind("turn"), label)
		d.resetGateTurn(c.ID)
		c.Turn = turn
		steps, warnings := d.turnInjections(ctx, in, c, ws)
		out.InjectSteps = append(out.InjectSteps, steps...)
		return out, warnings
	}
	steps, warnings := d.invocationInjections(ctx, in, c, ws)
	out.InjectSteps = append(out.InjectSteps, steps...)
	return out, warnings
}

func (d *Daemon) onPostInvocation(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	d.afterInvocation(ctx, in, c, ws)
	return protocol.InjectOutput{}, nil
}

func (d *Daemon) onPostToolUse(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	if in.ToolCall != nil && in.ToolCall.ID != "" {
		d.sub.approvals.Complete(c.ID, in.ToolCall.ID, time.Now())
	}
	return d.afterToolUse(ctx, in, c, ws)
}

func (d *Daemon) onStop(ctx context.Context, in *protocol.HookInput, c conversation, ws string) (any, []string) {
	out, warnings := d.stopGate(ctx, in, c, ws)
	if out.Decision != protocol.DecisionContinue && ws != "" {
		// Snapshot the end-of-turn state so "after turn N" is rewindable.
		d.startTurnCheckpoint(c.ID, ws, c.Turn, vcs.Kind("stop"), "end of turn "+itoa(c.Turn))
		d.afterStop(ctx, in, c, ws)
	}
	return out, warnings
}

// onPreToolUse is the security-critical path: policy decision, sandbox
// wrapping, escalation bookkeeping and lossless pre-write capture.
func (d *Daemon) onPreToolUse(ctx context.Context, in *protocol.HookInput, c conversation, ws string) protocol.PreToolUseOutput {
	tc := in.ToolCall
	if tc == nil || tc.Name == "" {
		return protocol.PreToolUseOutput{}
	}
	xName, xArgs, xOurs, isAgyx := agyxToolCall(tc)
	if isAgyx && xOurs && agyxAppOnly[xName] {
		// App-only tools (rewind from a card, config writes that are trusted
		// on save, profile switches) are for agy-x's views, whose calls
		// never pass through agent hooks. An agent naming one is refused,
		// whatever the host shows it.
		out := protocol.PreToolUseOutput{Decision: protocol.DecisionDeny,
			Reason: xName + " is an agy-x app-only tool: only agy-x's own views may call it (managed.app-only-tool)."}
		d.auditPolicy(c, ws, tc, policy.Result{Decision: out.Decision, RuleID: "managed.app-only-tool", Reason: out.Reason,
			Subject: policy.Subject{Tool: tc.Name, Class: policy.ClassMCP}}, out)
		return out
	}
	loaded := d.workspaceConfig(ws)
	cfg := loaded.Config
	profile, _ := d.profiles.resolveWith(ws, cfg)
	cwd := argString(tc.Args, "Cwd", "cwd", "WorkingDirectory")
	if cwd == "" {
		cwd = in.Cwd
	}
	if cwd == "" {
		cwd = ws
	}
	eng, err := d.engine(loaded)
	if err != nil {
		d.log.Error("policy engine", "err", err)
		_, prof := cfg.ActiveProfile(profile)
		if prof.FailMode == config.FailClosed {
			return protocol.PreToolUseOutput{Decision: protocol.DecisionDeny, Reason: "agy-x policy engine failed to load; profile " + profile + " fails closed."}
		}
		return protocol.PreToolUseOutput{}
	}
	subject := policy.ExtractSubject(tc.Name, tc.Args, cwd)
	now := time.Now()
	var esc *policy.Escalation
	hash := ""
	if subject.Command != "" {
		hash = policy.CommandHash(subject.Command)
		if r, ok := d.sub.approvals.Pending(c.ID, hash, now); ok {
			esc = &policy.Escalation{Kind: r.Kind, Detail: r.Detail, At: r.CreatedAt}
		}
	}
	_, prof := cfg.ActiveProfile(profile)
	fits, unfit := d.sub.caps.Fits(prof)
	res := eng.Evaluate(policy.Request{
		Tool:             tc.Name,
		Args:             tc.Args,
		Workspace:        ws,
		Worktree:         c.Worktree,
		Cwd:              cwd,
		Profile:          profile,
		ConversationID:   c.ID,
		SandboxAvailable: fits,
		Escalation:       esc,
	})
	out := protocol.PreToolUseOutput{}
	switch res.Decision {
	case protocol.DecisionDeny:
		out.Decision, out.Reason = protocol.DecisionDeny, res.Reason
	case protocol.DecisionAsk, protocol.DecisionForceAsk:
		out.Decision, out.Reason = res.Decision, res.Reason
		if res.Unsandboxed && hash != "" {
			d.sub.approvals.MarkRequested(c.ID, hash, tc.ID, now)
		}
	case protocol.DecisionAllow:
		if res.Wrap {
			out.Decision = protocol.DecisionAllow
		}
	}
	if res.Wrap && subject.Command != "" && out.Decision != protocol.DecisionDeny {
		if key := commandArgKey(tc.Args); key != "" {
			out.Overwrite = map[string]any{key: sandbox.WrapperCommandLine(sandbox.WrapParams{
				Exe:            d.sub.exe,
				Profile:        res.Profile,
				Workspace:      ws,
				Worktree:       c.Worktree,
				Cwd:            cwd,
				ConversationID: c.ID,
				CommandHash:    hash,
				Command:        subject.Command,
				GOOS:           runtime.GOOS,
				WindowsShell:   cfg.Sandbox.WindowsShell,
			})}
			if out.Reason == "" {
				out.Reason = "agy-x: running in the " + res.SandboxMode + " sandbox (profile " + res.Profile + ")."
			}
		}
	}
	if !fits && subject.Class == policy.ClassCommand && out.Decision != "" && out.Decision != protocol.DecisionAllow && !strings.Contains(out.Reason, unfit) {
		out.Reason = strings.TrimSpace(out.Reason + " (" + unfit + ")")
	}
	if out.Decision != protocol.DecisionDeny && ws != "" && subject.Class != policy.ClassRead {
		// Anything that may change the workspace waits (bounded, at most
		// once) for the turn-start snapshot, so the snapshot precedes the
		// change: a file the turn creates must not be part of "start of turn",
		// or the gate misses it and a rewind to the turn start keeps it.
		var pw preWriteCapture
		if subject.Class == policy.ClassWrite {
			if cur, ok := d.convs.get(c.ID); ok && (cur.turnCkpt == nil || isClosed(cur.turnCkpt)) {
				pw.knownCkpt = cur.lastCheckpoint
			}
			pw = d.capturePreWrite(ctx, ws, tc, subject, pw.knownCkpt)
			d.sub.phase3.noteTurnWrites(c.ID, subject.WritePaths)
		}
		d.waitTurnCheckpoint(ctx, c.ID, d.turnCheckpointWait())
		if len(pw.blobs) > 0 {
			cur, _ := d.convs.get(c.ID)
			if pw.skippedJournal && pw.sh != nil {
				gen, genOK := pw.sh.PruneGen()
				if cur.lastCheckpoint != pw.knownCkpt || !pw.pruneGenOK || !genOK || gen != pw.pruneGen {
					// The checkpoint changed or a Prune ran (or prune-gen
					// became unreadable) while we were capturing; the tool has
					// not run yet, so re-capture to write and journal the
					// pre-write bytes unconditionally.
					if fresh, err := pw.sh.CaptureFiles(pw.existing, pw.reason); err != nil {
						d.log.Warn("pre-write recapture failed", "tool", tc.Name, "err", err)
					} else {
						pw.blobs = fresh
					}
				}
			}
			d.attachBlobs(cur.lastCheckpoint, pw.blobs)
		}
	}
	if isAgyx && out.Decision != protocol.DecisionDeny {
		// Announce the call for tool.call attribution (attrib.go); a denied
		// call never reaches the MCP server, so it is not announced.
		d.attrib.note(c.ID, xName, xArgs, now)
	}
	d.auditPolicy(c, ws, tc, res, out)
	return out
}

// engine returns the compiled policy engine for a loaded config (cached by hash).
func (d *Daemon) engine(l *config.Loaded) (*policy.Engine, error) {
	d.sub.enginesMu.Lock()
	defer d.sub.enginesMu.Unlock()
	if e, ok := d.sub.engines[l.Hash]; ok && l.Hash != "" {
		return e, nil
	}
	e, err := policy.New(l.Config)
	if err != nil {
		return nil, err
	}
	if len(d.sub.engines) > 32 {
		d.sub.engines = map[string]*policy.Engine{}
	}
	if l.Hash != "" {
		d.sub.engines[l.Hash] = e
	}
	return e, nil
}

type preWriteCapture struct {
	sh             *vcs.Shadow
	existing       []string
	reason         string
	blobs          []vcs.PathBlob
	knownCkpt      string
	pruneGen       string
	pruneGenOK     bool
	skippedJournal bool
}

// capturePreWrite stores the current bytes of every file the tool is about
// to modify or delete (including gitignored files) as shadow blobs so the
// caller can attach them to the conversation's latest checkpoint once any
// in-flight turn checkpoint has settled.
func (d *Daemon) capturePreWrite(ctx context.Context, ws string, tc *protocol.ToolCall, s policy.Subject, knownCheckpoint string) preWriteCapture {
	out := preWriteCapture{knownCkpt: knownCheckpoint}
	if len(s.WritePaths) == 0 {
		return out
	}
	sh := d.shadow(ctx, ws)
	if sh == nil {
		return out
	}
	out.sh = sh
	out.reason = "pre-write"
	if strings.Contains(strings.ToLower(tc.Name), "delete") || strings.Contains(strings.ToLower(tc.Name), "remove") {
		out.reason = "delete"
	}
	for _, p := range s.WritePaths {
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			out.existing = append(out.existing, p)
		}
	}
	if len(out.existing) == 0 {
		return out
	}
	out.pruneGen, out.pruneGenOK = sh.PruneGen()
	ckpt := knownCheckpoint
	if !out.pruneGenOK {
		ckpt = ""
	}
	blobs, skippedJournal, err := sh.CaptureFilesForCheckpoint(out.existing, out.reason, ckpt)
	if err != nil {
		d.log.Warn("pre-write capture failed", "tool", tc.Name, "err", err)
		return out
	}
	out.blobs = blobs
	out.skippedJournal = skippedJournal
	return out
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// attachBlobs records captured blobs against a checkpoint (first capture of a
// path wins: it is the state closest to the checkpoint).
func (d *Daemon) attachBlobs(checkpointID string, blobs []vcs.PathBlob) {
	if checkpointID == "" || len(blobs) == 0 {
		return
	}
	now := store.Now()
	d.store.WriteAsync(func(tx storeTx) error {
		for _, b := range blobs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO checkpoint_blobs(checkpoint_id, path, blob_oid, mode, reason, created_at) VALUES(?,?,?,?,?,?)`,
				checkpointID, b.Path, b.OID, b.Mode, b.Reason, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// startTurnCheckpoint snapshots the workspace asynchronously; PreToolUse
// waits (bounded) on it so the snapshot precedes the turn's first mutation.
func (d *Daemon) startTurnCheckpoint(convID, ws string, turn int, kind vcs.Kind, label string) {
	r, start := d.ckpts.enqueue(convID, &ckptReq{ws: ws, turn: turn, kind: kind, label: label})
	d.convs.update(convID, func(c *conversation) { c.turnCkpt = r.done })
	if start {
		d.goJob("checkpoint", func(ctx context.Context) { d.runCheckpoints(ctx, convID) })
	}
}

// runCheckpoints drains a conversation's checkpoint queue.
func (d *Daemon) runCheckpoints(ctx context.Context, convID string) {
	defer func() {
		if p := recover(); p != nil {
			// Release every waiter so a later request starts afresh;
			// goJob logs the panic.
			for _, r := range d.ckpts.abort(convID) {
				close(r.done)
			}
			panic(p)
		}
	}()
	for {
		r := d.ckpts.next(convID)
		if r == nil {
			return
		}
		func() {
			defer close(r.done)
			d.runTurnCheckpoint(ctx, convID, r.ws, r.turn, r.kind, r.label)
		}()
	}
}

// ckptReq is one queued checkpoint of a conversation.
type ckptReq struct {
	ws    string
	turn  int
	kind  vcs.Kind
	label string
	done  chan struct{} // closed when the checkpoint finished (or failed)
}

// ckptQueues runs each conversation's checkpoints one at a time, in order.
// A request with the same workspace, kind and turn as the newest
// queued-but-unstarted one is merged into it: a snapshot captures the tree
// when it runs, so both would record the same state, and a burst of Stop
// hooks cannot build a queue that delays the next command. A request leaves
// the queue before it runs, so nothing merges into a snapshot under way.
type ckptQueues struct {
	mu sync.Mutex
	m  map[string]*ckptQueue
}

type ckptQueue struct {
	running bool
	queue   []*ckptReq
}

// enqueue adds r (or merges it) and returns the request whose completion
// covers it, and whether the caller must start the runner.
func (cq *ckptQueues) enqueue(conv string, r *ckptReq) (*ckptReq, bool) {
	cq.mu.Lock()
	defer cq.mu.Unlock()
	if cq.m == nil {
		cq.m = map[string]*ckptQueue{}
	}
	q := cq.m[conv]
	if q == nil {
		q = &ckptQueue{}
		cq.m[conv] = q
	}
	if n := len(q.queue); n > 0 {
		if t := q.queue[n-1]; t.ws == r.ws && t.turn == r.turn && t.kind == r.kind {
			t.label = r.label
			return t, false
		}
	}
	r.done = make(chan struct{})
	q.queue = append(q.queue, r)
	start := !q.running
	q.running = true
	return r, start
}

// next removes and returns the oldest request (a copy, so a later merge
// cannot change what runs), or nil when the queue is drained (the runner
// then exits and the queue is dropped).
func (cq *ckptQueues) next(conv string) *ckptReq {
	cq.mu.Lock()
	defer cq.mu.Unlock()
	q := cq.m[conv]
	if q == nil {
		return nil
	}
	if len(q.queue) == 0 {
		delete(cq.m, conv)
		return nil
	}
	r := q.queue[0]
	q.queue[0] = nil
	q.queue = q.queue[1:]
	c := *r
	return &c
}

// abort empties a conversation's queue after a runner failure and returns
// the requests that will not run.
func (cq *ckptQueues) abort(conv string) []*ckptReq {
	cq.mu.Lock()
	defer cq.mu.Unlock()
	q := cq.m[conv]
	if q == nil {
		return nil
	}
	delete(cq.m, conv)
	return q.queue
}

func (d *Daemon) runTurnCheckpoint(ctx context.Context, convID, ws string, turn int, kind vcs.Kind, label string) {
	ck, err := d.checkpoint(ctx, ws, vcs.CheckpointOpts{ConversationID: convID, TurnIndex: turn, Kind: kind, Label: label})
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("checkpoint failed", "workspace", ws, "kind", kind, "err", err)
		}
		return
	}
	if ck != nil {
		d.convs.update(convID, func(c *conversation) {
			c.lastCheckpoint = ck.ID
			if kind == vcs.Kind("turn") {
				c.turnStart = ck.ID
			}
		})
	}
}

func (d *Daemon) turnCheckpointWait() time.Duration {
	if d.checkpointWait > 0 {
		return d.checkpointWait
	}
	return preToolCheckpointWait
}

func (d *Daemon) waitTurnCheckpoint(ctx context.Context, convID string, max time.Duration) {
	c, ok := d.convs.get(convID)
	if !ok || c.turnCkpt == nil {
		return
	}
	t := time.NewTimer(max)
	defer t.Stop()
	select {
	case <-c.turnCkpt:
	case <-t.C:
	case <-ctx.Done():
	}
}

// checkpoint creates and records a checkpoint (nil, nil when the workspace
// cannot be snapshotted, e.g. git missing or an unsafe root like $HOME).
func (d *Daemon) checkpoint(ctx context.Context, ws string, o vcs.CheckpointOpts) (*vcs.Checkpoint, error) {
	sh := d.shadow(ctx, ws)
	if sh == nil {
		return nil, nil
	}
	ck, err := sh.Checkpoint(ctx, o)
	if err != nil {
		return nil, err
	}
	// Recorded before returning: callers hand the id to the model or chain
	// blob captures to it.
	if err := d.recordCheckpointSync(ctx, ws, ck); err != nil {
		d.log.Warn("record checkpoint", "id", ck.ID, "err", err)
	}
	return ck, nil
}

func (d *Daemon) recordCheckpoint(ws string, ck *vcs.Checkpoint) {
	if ck == nil {
		return
	}
	d.store.WriteAsync(func(tx storeTx) error { return insertCheckpoint(tx, ws, ck) })
}

// recordCheckpointSync records ck before returning, for tool results that
// hand the id to the caller (who may use it in the very next call).
func (d *Daemon) recordCheckpointSync(ctx context.Context, ws string, ck *vcs.Checkpoint) error {
	if ck == nil {
		return nil
	}
	return d.store.Write(ctx, func(tx storeTx) error { return insertCheckpoint(tx, ws, ck) })
}

func insertCheckpoint(tx storeTx, ws string, ck *vcs.Checkpoint) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO checkpoints(id, workspace_root, conversation_id, turn_index, kind, label, tree_oid, commit_oid, parent_id, files_changed, created_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, ck.ID, ws, ck.ConversationID, ck.TurnIndex, string(ck.Kind), ck.Label, ck.Tree, ck.ID, ck.Parent, ck.FilesChanged, ck.CreatedAt.UnixMilli()); err != nil {
		return err
	}
	for _, b := range ck.Blobs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO checkpoint_blobs(checkpoint_id, path, blob_oid, mode, reason, created_at) VALUES(?,?,?,?,?,?)`,
			ck.ID, b.Path, b.OID, b.Mode, b.Reason, ck.CreatedAt.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// shadow returns (opening lazily) the shadow repository for ws, or nil when
// git is unavailable or the root is unsafe to snapshot.
func (d *Daemon) shadow(ctx context.Context, ws string) *vcs.Shadow {
	if d.sub.git == nil || !snapshotSafe(ws) {
		return nil
	}
	d.sub.shadowsMu.Lock()
	defer d.sub.shadowsMu.Unlock()
	if s, ok := d.sub.shadows[ws]; ok {
		return s
	}
	if until, ok := d.sub.shadowBackoff[ws]; ok && time.Now().Before(until) {
		return nil
	}
	s, err := vcs.OpenShadow(ctx, d.sub.git, ws)
	if err != nil {
		d.log.Warn("open shadow repository", "workspace", ws, "err", err)
		d.sub.shadowBackoff[ws] = time.Now().Add(time.Minute)
		return nil
	}
	d.sub.shadows[ws] = s
	return s
}

// snapshotSafe refuses roots whose snapshot would be unbounded or wrong.
func snapshotSafe(ws string) bool {
	if ws == "" || !filepath.IsAbs(ws) {
		return false
	}
	clean := filepath.Clean(ws)
	if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return false
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.Clean(home) == clean {
		return false
	}
	fi, err := os.Stat(clean)
	return err == nil && fi.IsDir()
}

func (d *Daemon) auditPolicy(c conversation, ws string, tc *protocol.ToolCall, res policy.Result, out protocol.PreToolUseOutput) {
	subject := res.Subject.Command
	if subject == "" && len(res.Subject.Paths) > 0 {
		subject = strings.Join(res.Subject.Paths, ", ")
	}
	decision := out.Decision
	if decision == "" {
		decision = res.Decision
	}
	now := store.Now()
	d.store.WriteAsync(func(tx storeTx) error {
		_, err := tx.Exec(`INSERT INTO policy_audit(conversation_id, workspace_root, tool_call_id, tool_name, subject, decision, rule_id, reason, profile, sandbox_mode, wrapped, created_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, c.ID, ws, tc.ID, tc.Name, truncateRunes(subject, 2000), decision, res.RuleID, res.Reason, res.Profile, res.SandboxMode, boolInt(out.Overwrite != nil), now)
		return err
	})
}

func (d *Daemon) recordHookEvent(ev protocol.Event, in *protocol.HookInput, out any, lat time.Duration) {
	tool, decision := "", ""
	if in.ToolCall != nil {
		tool = in.ToolCall.Name
	}
	switch o := out.(type) {
	case protocol.PreToolUseOutput:
		decision = o.Decision
	case protocol.StopOutput:
		decision = o.Decision
	}
	now := store.Now()
	d.store.WriteAsync(func(tx storeTx) error {
		_, err := tx.Exec(`INSERT INTO hook_events(conversation_id, event, tool_name, decision, latency_us, created_at) VALUES(?,?,?,?,?,?)`,
			in.ConversationID, string(ev), tool, decision, lat.Microseconds(), now)
		return err
	})
}

// rpcSandboxReport records a sandbox denial reported by `agy-x sbx`.
func (d *Daemon) rpcSandboxReport(_ context.Context, raw json.RawMessage) (any, error) {
	var p protocol.SandboxReportParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "sandbox.report: %v", err)
	}
	if p.ConversationID == "" || p.CommandHash == "" {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "sandbox.report: conversationId and commandHash required")
	}
	d.sub.approvals.ReportFailure(approvalRecord(p))
	d.log.Info("sandbox denial recorded", "conversation", p.ConversationID, "kind", p.Kind, "hash", p.CommandHash)
	return map[string]bool{"ok": true}, nil
}

// commandArgKey returns the arg key holding the command line, preserving case.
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

func argString(args map[string]any, keys ...string) string {
	for _, want := range keys {
		for k, v := range args {
			if strings.EqualFold(k, want) {
				if s, ok := v.(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func itoa(i int) string { return strconv.Itoa(i) }
