package worktree

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// Record statuses (worktrees.status). StatusMissing is never stored: Get and
// List report it for a live record whose directory is gone or no longer is a
// valid linked worktree.
const (
	StatusActive    = "active"
	StatusVerified  = "verified"
	StatusMerged    = "merged"
	StatusConflict  = "conflict"
	StatusAbandoned = "abandoned"
	StatusRemoved   = "removed"
	StatusMissing   = "missing"
)

// Merge strategies.
const (
	StrategyMerge  = "merge"
	StrategySquash = "squash"
)

// Sentinel errors. Callers match them with errors.Is.
var (
	ErrInvalidName = errors.New("worktree: invalid name")
	ErrInvalidPath = errors.New("worktree: invalid path")
	ErrNotFound    = errors.New("worktree: not found")
	ErrExists      = errors.New("worktree: already exists")
	ErrLimit       = errors.New("worktree: too many active worktrees")
	ErrUnsafe      = errors.New("worktree: unsafe worktree layout")
	ErrDetached    = errors.New("worktree: target worktree is on a detached HEAD")
	ErrWrongBranch = errors.New("worktree: worktree is not on its branch")
	ErrConflicts   = errors.New("worktree: merge would conflict")
	ErrNotVerified = errors.New("worktree: not verified at the current HEAD")
	ErrTargetDirty = errors.New("worktree: target worktree has local changes in paths the merge touches")
	ErrUnmerged    = errors.New("worktree: branch is not merged")
	ErrTipMoved    = errors.New("worktree: branch moved since it was saved")
	ErrGitTooOld   = errors.New("worktree: git is too old")
)

// Worktree is one agy-x worktree as reported by Get and List.
type Worktree struct {
	Name, Path, Branch, BaseRef, BaseOID, Task, Status, Conversation string
	// Ahead and Behind count the commits on the worktree branch that the
	// base ref lacks, and the commits on the base ref the branch lacks.
	Ahead, Behind int
	Dirty         []string // uncommitted changes in the worktree
	LastVerify    *gate.Result
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Manager creates and manages worktrees. It is safe for concurrent use.
type Manager struct {
	st  *store.Store
	g   *vcs.Git
	log *slog.Logger

	layouts sync.Map // workspace -> *layoutSet (seen by Create, used by Orphans)

	versionMu  sync.Mutex
	versionOK  bool
	versionErr error // sticky: git is too old
}

// New returns a Manager. A nil logger discards log output.
func New(st *store.Store, g *vcs.Git, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Manager{st: st, g: g, log: log}
}

func (m *Manager) ready() error {
	if m == nil || m.st == nil {
		return errors.New("worktree: no store")
	}
	if m.g == nil || m.g.Bin == "" {
		return vcs.ErrGitNotFound
	}
	return nil
}

// lifecycle is the JSON document kept in worktrees.last_verify: the last
// verification and the worktree HEAD it ran on, plus the HEAD that was last
// merged (needed to recognise a squash-merged branch).
type lifecycle struct {
	Head       string       `json:"head,omitempty"`
	Result     *gate.Result `json:"result,omitempty"`
	MergedHead string       `json:"merged_head,omitempty"`
	Strategy   string       `json:"strategy,omitempty"`
}

func (l lifecycle) encode() (string, error) {
	if l == (lifecycle{}) {
		return "", nil
	}
	b, err := json.Marshal(l)
	if err != nil {
		return "", fmt.Errorf("worktree: encode last_verify: %w", err)
	}
	return string(b), nil
}

// record is one worktrees row.
type record struct {
	ws, name, path, branch, baseRef, baseOID, task, status, conv string
	meta                                                         lifecycle
	created, updated                                             int64
}

// verifiedAt reports whether the last verification passed on head.
func (r *record) verifiedAt(head string) bool {
	return head != "" && r.meta.Head == head && r.meta.Result != nil && r.meta.Result.Status == gate.StatusPass
}

func (r *record) live() bool { return r.status != StatusRemoved }

const recordCols = `workspace_root, name, path, branch, base_ref, base_oid, task, status, conversation_id, last_verify, created_at, updated_at`

type scanner interface{ Scan(dest ...any) error }

func (m *Manager) scanRecord(s scanner) (record, error) {
	var r record
	var meta string
	if err := s.Scan(&r.ws, &r.name, &r.path, &r.branch, &r.baseRef, &r.baseOID, &r.task, &r.status, &r.conv, &meta, &r.created, &r.updated); err != nil {
		return record{}, err
	}
	if meta != "" {
		if err := json.Unmarshal([]byte(meta), &r.meta); err != nil {
			m.log.Warn("worktree: undecodable last_verify", "workspace", r.ws, "name", r.name, "err", err)
			r.meta = lifecycle{}
		}
	}
	return r, nil
}

// load reads one record; ErrNotFound when it does not exist or was removed.
func (m *Manager) load(ctx context.Context, ws, name string) (record, error) {
	row := m.st.DB().QueryRowContext(ctx, `SELECT `+recordCols+` FROM worktrees WHERE workspace_root=? AND name=?`, ws, name)
	r, err := m.scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !r.live()) {
		return record{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err != nil {
		return record{}, fmt.Errorf("worktree: load %s: %w", name, err)
	}
	return r, nil
}

// loadAll reads the records of ws, removed ones included, oldest first.
func (m *Manager) loadAll(ctx context.Context, ws string) ([]record, error) {
	rows, err := m.st.DB().QueryContext(ctx, `SELECT `+recordCols+` FROM worktrees WHERE workspace_root=? ORDER BY created_at, name`, ws)
	if err != nil {
		return nil, fmt.Errorf("worktree: list: %w", err)
	}
	defer rows.Close()
	var out []record
	for rows.Next() {
		r, err := m.scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("worktree: list: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("worktree: list: %w", err)
	}
	return out, nil
}

// setStatus updates a record's status (and, when meta is non-nil, its
// lifecycle document).
func (m *Manager) setStatus(ctx context.Context, r *record, status string, meta *lifecycle) error {
	now := store.Now()
	var doc string
	if meta != nil {
		var err error
		if doc, err = meta.encode(); err != nil {
			return err
		}
	}
	err := m.st.Write(ctx, func(tx *sql.Tx) error {
		if meta != nil {
			_, err := tx.ExecContext(ctx, `UPDATE worktrees SET status=?, last_verify=?, updated_at=? WHERE workspace_root=? AND name=?`,
				status, doc, now, r.ws, r.name)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE worktrees SET status=?, updated_at=? WHERE workspace_root=? AND name=?`, status, now, r.ws, r.name)
		return err
	})
	if err != nil {
		return fmt.Errorf("worktree: update %s: %w", r.name, err)
	}
	r.status = status
	r.updated = now
	if meta != nil {
		r.meta = *meta
	}
	return nil
}

// Get returns one live worktree with its git state filled in.
func (m *Manager) Get(ctx context.Context, ws, name string) (Worktree, error) {
	if err := m.ready(); err != nil {
		return Worktree{}, err
	}
	if err := validateName(name); err != nil {
		return Worktree{}, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return Worktree{}, err
	}
	r, err := m.load(ctx, rc.ws, name)
	if err != nil {
		return Worktree{}, err
	}
	return m.view(ctx, rc, r), nil
}

// List returns the live worktrees of ws (every status but removed), oldest
// first, with their git state filled in.
func (m *Manager) List(ctx context.Context, ws string) ([]Worktree, error) {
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
	var recs []record
	for _, r := range all {
		if r.live() {
			recs = append(recs, r)
		}
	}
	out := make([]Worktree, len(recs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i := range recs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i] = m.view(ctx, rc, recs[i])
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// view converts a record and fills in Dirty, Ahead and Behind. Git failures
// are logged and leave those fields empty; a vanished or invalid worktree is
// reported with StatusMissing.
func (m *Manager) view(ctx context.Context, rc *repoCtx, r record) Worktree {
	w := Worktree{
		Name: r.name, Path: r.path, Branch: r.branch, BaseRef: r.baseRef, BaseOID: r.baseOID,
		Task: r.task, Status: r.status, Conversation: r.conv, LastVerify: r.meta.Result,
		CreatedAt: time.UnixMilli(r.created), UpdatedAt: time.UnixMilli(r.updated),
	}
	if fi, err := os.Lstat(r.path); err != nil || !fi.IsDir() {
		w.Status = StatusMissing
		return w
	}
	env, err := m.treeEnv(rc, &r)
	if err != nil {
		m.log.Warn("worktree: not a valid linked worktree", "name", r.name, "path", r.path, "err", err)
		w.Status = StatusMissing
		return w
	}
	if entries, err := m.status(ctx, r.path, env, true); err != nil {
		m.log.Warn("worktree: status", "name", r.name, "err", err)
	} else {
		w.Dirty = statusPaths(entries)
	}
	tip, ok, err := m.resolveCommit(ctx, rc.top, "refs/heads/"+r.branch)
	if err != nil || !ok {
		m.log.Warn("worktree: branch tip", "name", r.name, "branch", r.branch, "err", err)
		return w
	}
	base, err := m.baseCommit(ctx, rc, &r)
	if err != nil {
		m.log.Warn("worktree: base", "name", r.name, "base", r.baseRef, "err", err)
		return w
	}
	behind, ahead, err := m.leftRight(ctx, rc.top, base, tip)
	if err != nil {
		m.log.Warn("worktree: ahead/behind", "name", r.name, "err", err)
		return w
	}
	w.Ahead, w.Behind = ahead, behind
	return w
}

// repoCtx is the repository a workspace belongs to.
type repoCtx struct {
	ws     string // cleaned workspace root (record key)
	top    string // canonical toplevel of the target worktree
	common string // canonical common git directory (repository lock key)
}

func (m *Manager) repo(ctx context.Context, ws string) (*repoCtx, error) {
	if ws == "" || !filepath.IsAbs(ws) {
		return nil, fmt.Errorf("%w: workspace %q is not an absolute path", ErrInvalidPath, ws)
	}
	ws = filepath.Clean(ws)
	top, err := m.g.Toplevel(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("worktree: workspace %s: %w", ws, err)
	}
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return nil, fmt.Errorf("worktree: workspace %s: %w", ws, err)
	}
	common, err := m.g.CommonGitDir(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("worktree: workspace %s: %w", ws, err)
	}
	if common == "" {
		return nil, fmt.Errorf("worktree: workspace %s: %w", ws, vcs.ErrNotRepository)
	}
	if common, err = filepath.EvalSymlinks(common); err != nil {
		return nil, fmt.Errorf("worktree: workspace %s: %w", ws, err)
	}
	return &repoCtx{ws: ws, top: filepath.Clean(top), common: filepath.Clean(common)}, nil
}

// lockTree takes the worktree lock for r and reloads the record under it, so
// the caller sees the state left by any operation that held the lock before.
func (m *Manager) lockTree(ctx context.Context, rc *repoCtx, name string) (record, func(), error) {
	for {
		first, err := m.load(ctx, rc.ws, name)
		if err != nil {
			return record{}, nil, err
		}
		unlock, err := treeLocks.lock(ctx, first.path)
		if err != nil {
			return record{}, nil, err
		}
		r, err := m.load(ctx, rc.ws, name)
		if err != nil {
			unlock()
			return record{}, nil, err
		}
		if lockKey(r.path) == lockKey(first.path) {
			return r, unlock, nil
		}
		// The record was recreated at another path while we waited.
		unlock()
	}
}
