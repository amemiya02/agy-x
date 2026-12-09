package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/approval"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// subsystems holds the engines wired into the daemon.
type subsystems struct {
	exe  string // absolute agy-x executable (sandbox wrapper target)
	caps sandbox.Capabilities

	git    *vcs.Git
	gitErr error

	approvals *approval.Tracker

	enginesMu sync.Mutex
	engines   map[string]*policy.Engine

	shadowsMu     sync.Mutex
	shadows       map[string]*vcs.Shadow
	shadowBackoff map[string]time.Time

	phase2 phase2
	phase3 phase3
}

func (d *Daemon) initSubsystems() error {
	s := &d.sub
	s.engines = map[string]*policy.Engine{}
	s.shadows = map[string]*vcs.Shadow{}
	s.shadowBackoff = map[string]time.Time{}
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	s.exe = exe
	s.caps = sandbox.Probe()
	if b, err := sandbox.EncodeCache(s.caps); err == nil {
		// Read by the hook fail-open path (probing spawns processes).
		_ = state.WriteAtomic(filepath.Join(d.layout.State, "sandbox-caps.json"), b, 0o600)
	}
	d.log.Info("sandbox capabilities", "mechanism", s.caps.Mechanism, "available", s.caps.Available, "network", s.caps.Network, "detail", s.caps.Detail)
	if g, err := vcs.FindGit(); err != nil {
		s.gitErr = err
		d.log.Warn("git unavailable: checkpoints and worktrees disabled", "err", err)
	} else {
		s.git = g
	}
	ttl := d.globalConfig().Sandbox.EscalationTTL.Duration
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	s.approvals = approval.NewTracker(ttl, escalationPersister{d})
	d.register(protocol.MethodSandboxReport, d.rpcSandboxReport)
	d.register(protocol.MethodSandboxSpec, d.rpcSandboxSpec)
	d.registerHooks()
	d.registerTools()
	d.registerCtl()
	if err := d.initPhase2(); err != nil {
		return err
	}
	return d.initPhase3()
}

func (d *Daemon) closeSubsystems() {
	d.closePhase3()
	d.closePhase2()
}

func (d *Daemon) sweepSubsystems(now time.Time) {
	if n := d.sub.approvals.Sweep(now); n > 0 {
		d.log.Debug("escalations expired", "count", n)
	}
	d.convs.forget(now, 24*time.Hour)
	d.sweepPhase2(now)
	d.sweepPhase3(now)
}

// shedMemory drops rebuildable caches when the RSS budget is exceeded.
func (d *Daemon) shedMemory() {
	d.sub.enginesMu.Lock()
	d.sub.engines = map[string]*policy.Engine{}
	d.sub.enginesMu.Unlock()
	d.cfgs = config.NewCache()
	d.shedPhase2()
}

func (d *Daemon) onConversationFinalized(ctx context.Context, c *conversation) {
	d.finalizePhase2(ctx, c)
}

// escalationPersister mirrors approval transitions into SQLite (audit trail).
type escalationPersister struct{ d *Daemon }

func (p escalationPersister) SaveEscalation(r approval.Record) {
	if p.d.store == nil {
		return
	}
	p.d.store.WriteAsync(func(tx storeTx) error {
		res, err := tx.Exec(`UPDATE escalations SET state=?, tool_call_id=?, updated_at=? WHERE conversation_id=? AND command_hash=? AND created_at=?`,
			string(r.State), r.ToolCallID, r.UpdatedAt.UnixMilli(), r.ConversationID, r.CommandHash, r.CreatedAt.UnixMilli())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO escalations(conversation_id, workspace_root, command_hash, command, kind, detail, state, tool_call_id, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?)`, r.ConversationID, r.Workspace, r.CommandHash, truncateRunes(r.Command, 4000), r.Kind, truncateRunes(r.Detail, 2000), string(r.State), r.ToolCallID, r.CreatedAt.UnixMilli(), r.UpdatedAt.UnixMilli())
		return err
	})
}

func approvalRecord(p protocol.SandboxReportParams) approval.Record {
	now := time.Now()
	return approval.Record{
		ConversationID: p.ConversationID,
		Workspace:      p.Workspace,
		CommandHash:    p.CommandHash,
		Command:        p.Command,
		Kind:           p.Kind,
		Detail:         p.Detail,
		State:          approval.State("failed"),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

// rpcSandboxSpec returns the resolved sandbox spec (doctor / UI / debugging).
func (d *Daemon) rpcSandboxSpec(_ context.Context, raw json.RawMessage) (any, error) {
	var p protocol.SandboxSpecParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "sandbox.spec: %v", err)
	}
	cfg := d.workspaceConfig(p.Workspace).Config
	profile := p.Profile
	if profile == "" {
		profile, _ = d.profiles.resolve(p.Workspace)
	}
	wt := ""
	if p.ConversationID != "" {
		if c, ok := d.convs.get(p.ConversationID); ok {
			wt = c.Worktree
		}
	}
	spec, err := sandbox.SpecFor(cfg, profile, p.Workspace, wt, p.Cwd)
	if err != nil {
		return nil, err
	}
	return map[string]any{"spec": spec, "capabilities": d.sub.caps, "profile": profile}, nil
}

// lspCount reports running language servers (Phase 2 codeintel pool).
func (d *Daemon) lspCount() int { return d.lspServers() }

// recentConversation returns the most recently active conversation for a
// workspace (MCP calls carry no conversation id).
func (d *Daemon) recentConversation(ws string) (conversation, bool) {
	var best conversation
	found := false
	for _, c := range d.convs.all() {
		if ws != "" && c.Workspace != ws && !paths.IsWithin(ws, c.Workspace) {
			continue
		}
		if !found || c.LastSeen.After(best.LastSeen) {
			best, found = c, true
		}
	}
	return best, found
}

// recentWorkspace picks the workspace of the most recently active conversation.
func (d *Daemon) recentWorkspace() string {
	c, ok := d.recentConversation("")
	if !ok {
		return ""
	}
	return c.Workspace
}
