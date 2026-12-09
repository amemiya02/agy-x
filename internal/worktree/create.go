package worktree

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
)

// cleanupTimeout bounds rollback and restore work that runs detached from the
// caller's cancellation.
const cleanupTimeout = 2 * time.Minute

// Create adds worktree name for workspace ws on a new branch
// cfg.Worktree.BranchPrefix+name, starting at base ("" = the target
// worktree's current branch, or its HEAD when detached). It refuses an
// existing live record, an existing branch or path, and more than
// cfg.Worktree.MaxActive records in status active, verified or conflict. A
// removed record of the same name is replaced. If git fails after the record
// was written, the record, directory and branch are rolled back.
func (m *Manager) Create(ctx context.Context, cfg *config.Config, ws, name, base, task, conv string) (Worktree, error) {
	if err := m.ready(); err != nil {
		return Worktree{}, err
	}
	if cfg == nil {
		return Worktree{}, errors.New("worktree: nil config")
	}
	if err := validateName(name); err != nil {
		return Worktree{}, err
	}
	if err := m.requireGit(ctx); err != nil {
		return Worktree{}, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return Worktree{}, err
	}
	lay, err := layoutFor(rc.top, rc.common, cfg.Worktree, true)
	if err != nil {
		return Worktree{}, err
	}
	m.rememberLayout(rc.ws, lay)
	branch := lay.prefix + name
	if err := m.checkBranchName(ctx, branch); err != nil {
		return Worktree{}, err
	}
	wtPath := filepath.Join(lay.base, name)

	unlockTree, err := treeLocks.lock(ctx, wtPath)
	if err != nil {
		return Worktree{}, err
	}
	defer unlockTree()
	unlockRepo, err := repoLocks.lock(ctx, rc.common)
	if err != nil {
		return Worktree{}, err
	}
	defer unlockRepo()

	baseRef, baseOID, err := m.resolveCreateBase(ctx, rc, base)
	if err != nil {
		return Worktree{}, err
	}
	if _, ok, err := m.resolveCommit(ctx, rc.top, "refs/heads/"+branch); err != nil {
		return Worktree{}, fmt.Errorf("worktree: %w", err)
	} else if ok {
		return Worktree{}, fmt.Errorf("%w: branch %s already exists", ErrExists, branch)
	}
	if _, err := worktreePath(lay.base, name); err != nil {
		return Worktree{}, err
	}

	now := store.Now()
	r := record{
		ws: rc.ws, name: name, path: wtPath, branch: branch, baseRef: baseRef, baseOID: baseOID,
		task: strings.TrimSpace(task), status: StatusActive, conv: conv, created: now, updated: now,
	}
	prev, err := m.insert(ctx, cfg.Worktree.MaxActive, &r)
	if err != nil {
		return Worktree{}, err
	}
	if err := ctx.Err(); err != nil {
		if uerr := m.undoRecord(ctx, &r, prev); uerr != nil {
			m.log.Error("worktree: undo record after cancelled create", "name", name, "err", uerr)
			return Worktree{}, errors.Join(err, fmt.Errorf("worktree: undo record: %w", uerr))
		}
		return Worktree{}, err
	}
	// From here on git runs to completion (or is rolled back) regardless of
	// cancellation, so no half-checked-out worktree or stale lock is left.
	actx, cancel := detached(ctx, mergeTimeout)
	defer cancel()
	if err := m.addWorktree(actx, rc, &r, lay); err != nil {
		if rerr := m.rollbackCreate(actx, rc, &r, prev); rerr != nil {
			m.log.Error("worktree: rollback after failed create", "name", name, "err", rerr)
			return Worktree{}, errors.Join(err, fmt.Errorf("worktree: rollback: %w", rerr))
		}
		return Worktree{}, err
	}
	m.log.Info("worktree: created", "workspace", rc.ws, "name", name, "branch", branch, "base", baseRef)
	return m.view(actx, rc, r), nil
}

// resolveCreateBase resolves the base revision in the target worktree.
func (m *Manager) resolveCreateBase(ctx context.Context, rc *repoCtx, base string) (string, string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		b, err := m.g.CurrentBranch(ctx, rc.top)
		if err != nil {
			return "", "", fmt.Errorf("worktree: current branch: %w", err)
		}
		base = b
		if base == "" {
			base = "HEAD"
		}
	}
	oid, ok, err := m.resolveBase(ctx, rc.top, base)
	if err != nil {
		return "", "", fmt.Errorf("worktree: base %q: %w", base, err)
	}
	if !ok {
		return "", "", fmt.Errorf("%w: base %q does not name a commit", ErrNotFound, base)
	}
	return base, oid, nil
}

// insert writes r, enforcing uniqueness and max_active atomically. It returns
// the removed record r replaced, if any. That record is read before the write
// (and the write fails if the row changed meanwhile) so that a write whose
// outcome is unknown because ctx ended can be undone with undoRecord.
func (m *Manager) insert(ctx context.Context, maxActive int, r *record) (*record, error) {
	var prev *record
	row := m.st.DB().QueryRowContext(ctx, `SELECT `+recordCols+` FROM worktrees WHERE workspace_root=? AND name=?`, r.ws, r.name)
	switch old, err := m.scanRecord(row); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("worktree: insert %s: %w", r.name, err)
	case old.live():
		return nil, fmt.Errorf("%w: worktree %s (status %s)", ErrExists, r.name, old.status)
	default:
		prev = &old
	}
	err := m.st.Write(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+recordCols+` FROM worktrees WHERE workspace_root=? AND name=?`, r.ws, r.name)
		old, err := m.scanRecord(row)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if prev != nil {
				return fmt.Errorf("%w: worktree %s changed while being created", ErrExists, r.name)
			}
		case err != nil:
			return err
		case old.live():
			return fmt.Errorf("%w: worktree %s (status %s)", ErrExists, r.name, old.status)
		case prev == nil || old.created != prev.created || old.updated != prev.updated:
			return fmt.Errorf("%w: worktree %s changed while being created", ErrExists, r.name)
		}
		var clash int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM worktrees WHERE path=? AND status<>? AND NOT (workspace_root=? AND name=?)`,
			r.path, StatusRemoved, r.ws, r.name).Scan(&clash); err != nil {
			return err
		}
		if clash > 0 {
			return fmt.Errorf("%w: another worktree record uses %s", ErrExists, r.path)
		}
		if maxActive > 0 {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM worktrees WHERE workspace_root=? AND status IN (?,?,?)`,
				r.ws, StatusActive, StatusVerified, StatusConflict).Scan(&n); err != nil {
				return err
			}
			if n >= maxActive {
				return fmt.Errorf("%w: %d of worktree.max_active = %d in use; merge or clean up a worktree first", ErrLimit, n, maxActive)
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO worktrees(`+recordCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(workspace_root, name) DO UPDATE SET path=excluded.path, branch=excluded.branch, base_ref=excluded.base_ref,
  base_oid=excluded.base_oid, task=excluded.task, status=excluded.status, conversation_id=excluded.conversation_id,
  last_verify=excluded.last_verify, created_at=excluded.created_at, updated_at=excluded.updated_at`,
			r.ws, r.name, r.path, r.branch, r.baseRef, r.baseOID, r.task, r.status, r.conv, "", r.created, r.updated)
		return err
	})
	if err == nil {
		return prev, nil
	}
	if errors.Is(err, ErrExists) || errors.Is(err, ErrLimit) {
		return nil, err
	}
	err = fmt.Errorf("worktree: insert %s: %w", r.name, err)
	if ctx.Err() != nil {
		// The store may still commit a write whose caller gave up.
		if uerr := m.undoRecord(ctx, r, prev); uerr != nil {
			m.log.Error("worktree: undo record after cancelled insert", "name", r.name, "err", uerr)
			err = errors.Join(err, fmt.Errorf("worktree: undo record: %w", uerr))
		}
	}
	return nil, err
}

// undoRecord deletes the record insert wrote for r, or restores prev when r
// replaced a removed record. It changes nothing unless the row is still the
// one insert wrote, so it is safe to call when that write may never have
// happened. It runs detached from the caller's cancellation.
func (m *Manager) undoRecord(parent context.Context, r, prev *record) error {
	ctx, cancel := detached(parent, cleanupTimeout)
	defer cancel()
	var doc string
	if prev != nil {
		var err error
		if doc, err = prev.meta.encode(); err != nil {
			return err
		}
	}
	return m.st.Write(ctx, func(tx *sql.Tx) error {
		var path, branch, oid string
		var created int64
		err := tx.QueryRowContext(ctx, `SELECT path, branch, base_oid, created_at FROM worktrees WHERE workspace_root=? AND name=?`,
			r.ws, r.name).Scan(&path, &branch, &oid, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if created != r.created || path != r.path || branch != r.branch || oid != r.baseOID {
			return nil
		}
		if prev == nil {
			_, err := tx.ExecContext(ctx, `DELETE FROM worktrees WHERE workspace_root=? AND name=?`, r.ws, r.name)
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE worktrees SET path=?, branch=?, base_ref=?, base_oid=?, task=?, status=?, conversation_id=?, last_verify=?, created_at=?, updated_at=? WHERE workspace_root=? AND name=?`,
			prev.path, prev.branch, prev.baseRef, prev.baseOID, prev.task, prev.status, prev.conv, doc, prev.created, prev.updated, r.ws, r.name)
		return err
	})
}

// addWorktree makes the directory ignored, runs git worktree add and checks
// the result. The caller holds the worktree and repository locks.
func (m *Manager) addWorktree(ctx context.Context, rc *repoCtx, r *record, lay layout) error {
	if err := m.ensureIgnored(ctx, rc, lay.base, r.name); err != nil {
		return err
	}
	if err := m.g.WorktreeAdd(ctx, rc.top, r.path, r.branch, r.baseOID); err != nil {
		return fmt.Errorf("worktree: git worktree add %s: %w", r.name, err)
	}
	if _, err := m.treeEnv(rc, r); err != nil {
		return err
	}
	return nil
}

// rollbackCreate undoes a failed Create: the directory git created (nothing
// existed there before), its administrative entry, the new branch, and the
// record (restoring the removed record it replaced). A directory that does
// not look like one git created, and a branch that no longer points at the
// base commit, are left in place and reported.
func (m *Manager) rollbackCreate(parent context.Context, rc *repoCtx, r *record, prev *record) error {
	ctx, cancel := detached(parent, cleanupTimeout)
	defer cancel()
	var errs []error
	if _, err := os.Lstat(r.path); err == nil {
		if err := m.g.WorktreeRemove(ctx, rc.top, r.path, true); err != nil {
			if why := m.notCreatedByGit(rc, r.path); why != "" {
				errs = append(errs, fmt.Errorf("left %s in place: %s", r.path, why))
			} else if err := os.RemoveAll(r.path); err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", r.path, err))
			}
		}
	}
	if err := m.pruneIfRegistered(ctx, rc, r.path); err != nil {
		errs = append(errs, err)
	}
	ref := "refs/heads/" + r.branch
	if oid, ok, err := m.resolveCommit(ctx, rc.top, ref); err != nil {
		errs = append(errs, err)
	} else if ok && oid != r.baseOID {
		errs = append(errs, fmt.Errorf("left branch %s in place: it points at %s, not the base %s", r.branch, oid, r.baseOID))
	} else if ok {
		if _, err := m.g.Run(ctx, rc.top, hardened("update-ref", "-d", ref, r.baseOID)...); err != nil {
			errs = append(errs, fmt.Errorf("delete branch %s: %w", r.branch, err))
		}
	}
	if err := m.undoRecord(ctx, r, prev); err != nil {
		errs = append(errs, fmt.Errorf("restore record: %w", err))
	}
	return errors.Join(errs...)
}

// notCreatedByGit returns why the directory p does not look like one git
// worktree add created for this repository, or "" when it does: it must be a
// real directory that is empty or whose .git file points into
// <common>/worktrees.
func (m *Manager) notCreatedByGit(rc *repoCtx, p string) string {
	fi, err := os.Lstat(p)
	if err != nil {
		return err.Error()
	}
	if !fi.IsDir() {
		return "not a directory"
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return err.Error()
	}
	if len(entries) == 0 {
		return ""
	}
	gd, err := readGitPointer(filepath.Join(p, ".git"), "gitdir:", p)
	if err != nil {
		return "no git worktree link: " + err.Error()
	}
	if !samePath(filepath.Dir(gd), filepath.Join(rc.common, "worktrees")) {
		return "its .git file points at " + gd
	}
	return ""
}

// layoutSet records the layouts seen for one workspace.
type layoutSet struct {
	mu   sync.Mutex
	list []layout
}

func (m *Manager) rememberLayout(ws string, l layout) {
	v, _ := m.layouts.LoadOrStore(ws, &layoutSet{})
	s := v.(*layoutSet)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if samePath(e.base, l.base) && e.prefix == l.prefix {
			return
		}
	}
	s.list = append(s.list, l)
}

func (m *Manager) rememberedLayouts(ws string) []layout {
	v, ok := m.layouts.Load(ws)
	if !ok {
		return nil
	}
	s := v.(*layoutSet)
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]layout(nil), s.list...)
}
