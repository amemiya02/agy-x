package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
)

// Cleanup removes the worktree directory (git worktree remove), deletes its
// branch and marks the record removed. Without force it refuses
// (ErrUnmerged) when the worktree has uncommitted changes or its branch is
// not merged: merged means the branch tip is an ancestor of the target
// worktree's HEAD, or the record is merged and the branch is still at the
// commit that was merged (a squash merge leaves no ancestry).
func (m *Manager) Cleanup(ctx context.Context, ws, name string, force bool) error {
	return m.cleanup(ctx, ws, name, force, nil)
}

// CleanupForcedAt removes the worktree as Cleanup with force does, but only
// while its branch tip is still tip (empty: the branch does not exist). A
// caller that saved the worktree's commits at tip uses it so that a commit
// made after the save is never deleted with the branch; it gets ErrTipMoved
// instead, and the worktree stays.
func (m *Manager) CleanupForcedAt(ctx context.Context, ws, name, tip string) error {
	return m.cleanup(ctx, ws, name, true, &tip)
}

func (m *Manager) cleanup(ctx context.Context, ws, name string, force bool, expectTip *string) error {
	if err := m.ready(); err != nil {
		return err
	}
	if err := validateName(name); err != nil {
		return err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return err
	}
	r, unlockTree, err := m.lockTree(ctx, rc, name)
	if err != nil {
		return err
	}
	defer unlockTree()
	unlockRepo, err := repoLocks.lock(ctx, rc.common)
	if err != nil {
		return err
	}
	defer unlockRepo()
	return m.cleanupLocked(ctx, rc, &r, force, expectTip)
}

func (m *Manager) cleanupLocked(ctx context.Context, rc *repoCtx, r *record, force bool, expectTip *string) error {
	tip, tipOK, err := m.resolveCommit(ctx, rc.top, "refs/heads/"+r.branch)
	if err != nil {
		return fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if expectTip != nil {
		cur := ""
		if tipOK {
			cur = tip
		}
		if cur != *expectTip {
			return fmt.Errorf("%w: %s is now at %s, not %s; nothing was removed", ErrTipMoved, r.branch, orNone(short(cur)), orNone(short(*expectTip)))
		}
	}
	_, statErr := os.Lstat(r.path)
	present := statErr == nil
	if !force {
		if err := m.checkMerged(ctx, rc, r, tip, tipOK, present); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The removal runs to completion regardless of cancellation, so that a
	// directory is never left half deleted with its record still live.
	dctx, cancel := detached(ctx, cleanupTimeout)
	defer cancel()
	if present {
		if err := m.g.WorktreeRemove(dctx, rc.top, r.path, true); err != nil {
			return fmt.Errorf("worktree %s: git worktree remove: %w", r.name, err)
		}
	} else if err := m.pruneIfRegistered(dctx, rc, r.path); err != nil {
		return fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if tipOK {
		if _, err := m.g.Run(dctx, rc.top, hardened("update-ref", "-d", "refs/heads/"+r.branch, tip)...); err != nil {
			return fmt.Errorf("worktree %s: delete branch %s: %w", r.name, r.branch, err)
		}
	}
	if err := m.setStatus(dctx, r, StatusRemoved, nil); err != nil {
		return err
	}
	m.log.Info("worktree: removed", "name", r.name, "branch", r.branch, "force", force)
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "(no branch)"
	}
	return s
}

// checkMerged returns ErrUnmerged unless removing the worktree loses nothing.
func (m *Manager) checkMerged(ctx context.Context, rc *repoCtx, r *record, tip string, tipOK, present bool) error {
	if present {
		env, err := m.treeEnv(rc, r)
		if err != nil {
			return fmt.Errorf("%w: cannot inspect %s (%v); use force to remove it", ErrUnmerged, r.name, err)
		}
		entries, err := m.status(ctx, r.path, env, true)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("%w: %s has %d uncommitted change(s) (%s); merge them or use force", ErrUnmerged, r.name, len(entries), listPreview(statusPaths(entries), 5))
		}
	}
	if !tipOK {
		return nil
	}
	if r.status == StatusMerged && r.meta.MergedHead == tip {
		return nil
	}
	head, err := m.g.HeadOID(ctx, rc.top)
	if err != nil {
		return fmt.Errorf("worktree %s: %w", r.name, err)
	}
	ok, err := m.isAncestor(ctx, rc.top, tip, head)
	if err != nil {
		return fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s (%s) is not merged into the target; merge it or use force", ErrUnmerged, r.branch, short(tip))
	}
	return nil
}

// pruneIfRegistered drops git's administrative entry for a worktree whose
// directory is gone.
func (m *Manager) pruneIfRegistered(ctx context.Context, rc *repoCtx, p string) error {
	list, err := m.g.WorktreeList(ctx, rc.top)
	if err != nil {
		return err
	}
	for _, w := range list {
		if samePath(w.Path, p) {
			return m.g.WorktreePrune(ctx, rc.top)
		}
	}
	return nil
}

// CleanupMerged removes every worktree of ws in status merged, as Cleanup
// without force, and returns the names it removed. Worktrees that cannot be
// removed (new work since the merge, git failures) are kept and reported in
// the joined error; the others are still removed.
func (m *Manager) CleanupMerged(ctx context.Context, ws string) ([]string, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return nil, err
	}
	all, err := m.loadAll(ctx, rc.ws)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, r := range all {
		if r.status != StatusMerged {
			continue
		}
		if err := m.Cleanup(ctx, rc.ws, r.name, false); err != nil {
			if ctx.Err() != nil {
				return removed, errors.Join(append(errs, err)...)
			}
			errs = append(errs, err)
			continue
		}
		removed = append(removed, r.name)
	}
	return removed, errors.Join(errs...)
}

// Orphans reports, for doctor, leftovers that no live record accounts for:
// directories in a worktree directory, branches with a worktree branch prefix,
// and git worktree entries git considers prunable. The layouts searched are
// those of the workspace's records, of Create calls seen by this Manager, and
// of the workspace's current configuration. Nothing is changed.
func (m *Manager) Orphans(ctx context.Context, ws string) ([]string, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return nil, err
	}
	all, err := m.loadAll(ctx, rc.ws)
	if err != nil {
		return nil, err
	}
	livePaths := map[string]bool{}
	liveBranches := map[string]bool{}
	var lays []layout
	addLayout := func(l layout) {
		for _, e := range lays {
			if samePath(e.base, l.base) && e.prefix == l.prefix {
				return
			}
		}
		lays = append(lays, l)
	}
	for _, r := range all {
		if r.live() {
			livePaths[lockKey(r.path)] = true
			liveBranches[r.branch] = true
		}
		if prefix, ok := strings.CutSuffix(r.branch, r.name); ok && prefix != "" {
			addLayout(layout{base: filepath.Dir(r.path), prefix: prefix})
		}
	}
	for _, l := range m.rememberedLayouts(rc.ws) {
		addLayout(l)
	}
	if loaded, err := config.Load(rc.ws); err != nil {
		m.log.Debug("worktree: orphans: config", "workspace", rc.ws, "err", err)
	} else if l, err := layoutFor(rc.top, rc.common, loaded.Config.Worktree, false); err != nil {
		m.log.Debug("worktree: orphans: layout", "workspace", rc.ws, "err", err)
	} else {
		addLayout(l)
	}

	var out []string
	seenDir := map[string]bool{}
	for _, l := range lays {
		if seenDir[lockKey(l.base)] {
			continue
		}
		seenDir[lockKey(l.base)] = true
		entries, err := os.ReadDir(l.base)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("worktree: orphans: %w", err)
		}
		for _, e := range entries {
			if e.Name() == ".gitignore" && !e.IsDir() {
				continue
			}
			p := filepath.Join(l.base, e.Name())
			if !livePaths[lockKey(p)] {
				out = append(out, "directory without a live worktree record: "+p)
			}
		}
	}

	refs, err := m.g.Run(ctx, rc.top, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return nil, fmt.Errorf("worktree: orphans: %w", err)
	}
	for _, ref := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
		branch, ok := strings.CutPrefix(strings.TrimSpace(ref), "refs/heads/")
		if !ok || liveBranches[branch] {
			continue
		}
		for _, l := range lays {
			if strings.HasPrefix(branch, l.prefix) {
				out = append(out, "branch without a live worktree record: "+branch)
				break
			}
		}
	}

	list, err := m.g.WorktreeList(ctx, rc.top)
	if err != nil {
		return nil, fmt.Errorf("worktree: orphans: %w", err)
	}
	for _, w := range list {
		if w.Prunable {
			out = append(out, "prunable git worktree entry (directory gone): "+w.Path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Stale reports, for doctor, the live records of ws whose worktree
// directory no longer exists (removed by hand, not through agy-x).
func (m *Manager) Stale(ctx context.Context, ws string) ([]string, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return nil, err
	}
	all, err := m.loadAll(ctx, rc.ws)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range all {
		if !r.live() {
			continue
		}
		if _, err := os.Lstat(r.path); errors.Is(err, fs.ErrNotExist) {
			out = append(out, r.name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DropStale marks the live records whose directory is gone as removed and
// drops git's administrative entries for them (git worktree prune). The
// branches are kept: they may hold commits that were never merged. Each
// record is re-checked under its worktree lock, so a worktree being
// created or cleaned up concurrently is left alone. It returns the names it
// dropped.
func (m *Manager) DropStale(ctx context.Context, ws string) ([]string, error) {
	names, err := m.Stale(ctx, ws)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return nil, err
	}
	var dropped []string
	var errs []error
	for _, name := range names {
		r, unlock, err := m.lockTree(ctx, rc, name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		func() {
			defer unlock()
			if _, err := os.Lstat(r.path); !errors.Is(err, fs.ErrNotExist) {
				return // recreated meanwhile
			}
			if err := m.pruneIfRegistered(ctx, rc, r.path); err != nil {
				errs = append(errs, fmt.Errorf("worktree %s: prune: %w", name, err))
				return
			}
			if err := m.setStatus(ctx, &r, StatusRemoved, nil); err != nil {
				errs = append(errs, err)
				return
			}
			dropped = append(dropped, name)
		}()
	}
	return dropped, errors.Join(errs...)
}
