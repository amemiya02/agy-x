package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/store"
)

// profiles tracks hot-switched (/profile) overrides per workspace. They are
// persisted in SQLite and mirrored to <data>/state/profiles.json so the hook
// fallback path sees the same profile when the daemon is unreachable.
type profiles struct {
	d         *Daemon
	mu        sync.RWMutex
	overrides map[string]string
}

func newProfiles(d *Daemon) *profiles { return &profiles{d: d, overrides: map[string]string{}} }

func (p *profiles) load(ctx context.Context) error {
	rows, err := p.d.store.DB().QueryContext(ctx, `SELECT root, active_profile FROM workspaces WHERE active_profile IS NOT NULL AND active_profile != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for rows.Next() {
		var root, prof string
		if err := rows.Scan(&root, &prof); err != nil {
			return err
		}
		p.overrides[root] = prof
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Re-sync the mirror (it may have been lost or edited).
	for ws, prof := range p.overrides {
		if cur, ok := state.Profile(p.d.layout.State, ws); !ok || cur != prof {
			_ = state.SetProfile(p.d.layout.State, ws, prof)
		}
	}
	return rows.Err()
}

// resolve returns the active profile name for a workspace and its source.
func (p *profiles) resolve(ws string) (string, string) {
	return p.resolveWith(ws, p.d.workspaceConfig(ws).Config)
}

// resolveWith resolves the active profile using an already-loaded config so
// hot paths (PreToolUse) do not revalidate config layers twice.
func (p *profiles) resolveWith(ws string, cfg *config.Config) (string, string) {
	p.mu.RLock()
	o, ok := p.overrides[ws]
	p.mu.RUnlock()
	if ok {
		if _, exists := cfg.Profiles[o]; exists {
			return o, "session"
		}
	}
	if cfg.Profile != "" {
		return cfg.Profile, "config"
	}
	return "dev", "default"
}

// set switches (name != "") or clears (name == "") the override.
func (p *profiles) set(ctx context.Context, ws, name string) error {
	if ws == "" {
		return protocol.Errorf(protocol.CodeInvalidParams, "workspace required")
	}
	cfg := p.d.workspaceConfig(ws).Config
	if name != "" {
		if _, ok := cfg.Profiles[name]; !ok {
			return protocol.Errorf(protocol.CodeInvalidParams, "unknown profile %q (available: %v)", name, cfg.ProfileNames())
		}
	}
	now := store.Now()
	var val any = name
	if name == "" {
		val = nil
	}
	if err := p.d.store.Write(ctx, func(tx storeTx) error {
		_, err := tx.Exec(`INSERT INTO workspaces(root, active_profile, created_at, updated_at) VALUES(?,?,?,?)
ON CONFLICT(root) DO UPDATE SET active_profile=excluded.active_profile, updated_at=excluded.updated_at`, ws, val, now, now)
		return err
	}); err != nil {
		return err
	}
	if err := state.SetProfile(p.d.layout.State, ws, name); err != nil {
		return fmt.Errorf("mirror profile state: %w", err)
	}
	p.mu.Lock()
	if name == "" {
		delete(p.overrides, ws)
	} else {
		p.overrides[ws] = name
	}
	p.mu.Unlock()
	p.d.log.Info("profile switched", "workspace", ws, "profile", name)
	return nil
}

func (d *Daemon) profileResult(ws string) protocol.ProfileResult {
	cfg := d.workspaceConfig(ws).Config
	name, src := d.profiles.resolveWith(ws, cfg)
	avail := cfg.ProfileNames()
	slices.Sort(avail)
	return protocol.ProfileResult{Workspace: ws, Profile: name, Available: avail, Source: src}
}

func (d *Daemon) rpcProfileGet(_ context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ProfileParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "profile.get: %v", err)
	}
	return d.profileResult(p.Workspace), nil
}

func (d *Daemon) rpcProfileSet(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ProfileParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "profile.set: %v", err)
	}
	if err := d.profiles.set(ctx, p.Workspace, p.Profile); err != nil {
		return nil, err
	}
	return d.profileResult(p.Workspace), nil
}
