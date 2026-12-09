package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// doctorTimeout bounds the daemon side of `agy-x doctor` (integrity_check
// reads the whole database).
const doctorTimeout = 60 * time.Second

// rpcDoctor runs the checks of `agy-x doctor` that belong to the daemon:
// the database (store.CheckHealth: the memory index check and rebuild on the
// single writer, integrity_check on a connection of its own) and the
// workspace's worktrees.
func (d *Daemon) rpcDoctor(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.DoctorParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "daemon.doctor: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	res := protocol.DoctorResult{
		MaxRSSMB:    d.globalConfig().Daemon.MaxRSSMB,
		RSSBytes:    rssBytes(),
		Version:     buildinfo.Version,
		ProtocolVer: buildinfo.ProtocolVersion,
	}
	if d.sub.gitErr != nil {
		res.GitError = d.sub.gitErr.Error()
	}
	h, err := d.store.CheckHealth(ctx, p.Fix)
	if b, merr := json.Marshal(h); merr == nil {
		res.Store = b
	}
	if err != nil {
		res.StoreError = err.Error()
	}
	if h.FTSRebuilt {
		d.log.Warn("doctor rebuilt the memory search index", "check", h.FTSError)
	}

	ws, werr := doctorWorkspace(p.Workspace)
	if werr == nil && ws != "" {
		res.Profile, _ = d.profiles.resolve(ws)
		res.Worktrees = d.doctorWorktrees(ctx, ws, p.Fix)
	} else {
		res.Profile, _ = d.profiles.resolve("")
	}
	return res, nil
}

// doctorWorkspace returns the workspace root for p (absolute, existing), or
// "" when none was given.
func doctorWorkspace(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(paths.ExpandHome(p))
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("not a directory")
	}
	return abs, nil
}

func (d *Daemon) doctorWorktrees(ctx context.Context, ws string, fix bool) *protocol.DoctorWorktrees {
	out := &protocol.DoctorWorktrees{Workspace: ws}
	m := d.sub.phase3.wt
	if m == nil {
		out.Error = "worktrees need git"
		return out
	}
	orphans, err := m.Orphans(ctx, ws)
	if errors.Is(err, vcs.ErrNotRepository) {
		out.Error = "not a git repository"
		return out
	}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Orphans = orphans
	stale, err := m.Stale(ctx, ws)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Stale = stale
	if fix && len(stale) > 0 {
		dropped, err := m.DropStale(ctx, ws)
		out.Dropped = dropped
		if err != nil {
			out.Error = err.Error()
		}
		if len(dropped) > 0 {
			d.log.Info("doctor dropped worktree records whose directory is gone", "workspace", ws, "names", dropped)
		}
	}
	return out
}
