package patcher

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// applyMu serialises Apply calls within the process.
var applyMu sync.Mutex

type journalKind int

const (
	jCreated  journalKind = iota // file created; rollback removes it
	jReplaced                    // file replaced; rollback restores orig
	jRemoved                     // file removed; rollback recreates orig
	jMkdir                       // directory created; rollback removes it
)

type journalEntry struct {
	kind  journalKind
	root  string
	dirs  []string
	name  string
	abs   string
	orig  []byte
	mode  fs.FileMode
	wrote string // sha256 of the content we wrote (created/replaced)
}

type applier struct {
	e       *env
	journal []journalEntry
}

// checked is the Apply-time state of one planned file.
type checked struct {
	src, dst *target
}

// Apply re-checks OldHash and boundaries for every file, calls BeforeApply,
// then writes atomically (temp file in the same dir, fsync, rename, preserve
// mode; delete = remove after all writes succeed). On any failure it rolls
// back already-applied files from the in-memory originals and returns an
// error describing both the failure and the rollback outcome.
func Apply(plan *Plan, opts Options, hooks Hooks) (*Result, error) {
	if plan == nil || len(plan.Files) == 0 {
		return nil, errors.New("patcher: empty plan")
	}
	e, err := newEnv(opts)
	if err != nil {
		return nil, err
	}
	applyMu.Lock()
	defer applyMu.Unlock()

	states := make([]checked, len(plan.Files))
	keys := map[string]bool{}
	for i := range plan.Files {
		pf := &plan.Files[i]
		st, err := e.recheck(pf)
		if err != nil {
			return nil, &ApplyError{Op: pf.Op, Path: pf.Path, Err: err, RolledBack: true}
		}
		for _, t := range []*target{st.src, st.dst} {
			if t == nil {
				continue
			}
			k := pathKey(t.real)
			if keys[k] {
				return nil, &ApplyError{Op: pf.Op, Path: pf.Path, Err: fmt.Errorf("%w: %s appears more than once in the plan", ErrConflict, t.real), RolledBack: true}
			}
			keys[k] = true
		}
		states[i] = st
	}
	if hooks.BeforeApply != nil {
		if err := hooks.BeforeApply(plan); err != nil {
			return nil, &ApplyError{Err: fmt.Errorf("BeforeApply hook: %w", err), RolledBack: true}
		}
	}

	a := &applier{e: e}
	fail := func(pf *PlannedFile, cause error) (*Result, error) {
		ae := &ApplyError{Op: pf.Op, Path: pf.Path, Err: cause, Written: len(a.journal) > 0}
		ae.RollbackErrs = a.rollback()
		ae.RolledBack = len(ae.RollbackErrs) == 0
		return nil, ae
	}
	// Phase 1: every write (adds, updates, move targets).
	for i := range plan.Files {
		pf := &plan.Files[i]
		st := states[i]
		var err error
		switch {
		case pf.Op == OpAdd:
			err = a.create(st.src, pf.New, addMode(pf.Mode))
		case pf.Op == OpUpdate && st.dst != nil:
			err = a.createMoved(st.src, st.dst, pf)
		case pf.Op == OpUpdate:
			err = a.replace(st.src, pf.New, pf.OldHash)
		}
		if err != nil {
			return fail(pf, err)
		}
	}
	// Phase 2: removals (deletions and move sources), only after every
	// write succeeded.
	for i := range plan.Files {
		pf := &plan.Files[i]
		st := states[i]
		if pf.Op == OpDelete || (pf.Op == OpUpdate && st.dst != nil) {
			if err := a.remove(st.src, pf.OldHash); err != nil {
				return fail(pf, err)
			}
		}
	}

	res := &Result{Added: plan.Added, Removed: plan.Removed, Diff: plan.Diff}
	for _, pf := range plan.Files {
		res.Files = append(res.Files, FileResult{Op: pf.Op, Path: pf.Path, MoveTo: pf.MoveTo, Added: pf.Added, Removed: pf.Removed})
	}
	return res, nil
}

func addMode(m fs.FileMode) fs.FileMode {
	if m.Perm() == 0 {
		return 0o644
	}
	return m.Perm()
}

// recheck validates a planned file against the current filesystem: plan
// integrity, boundaries (re-resolved from scratch) and the original content.
func (e *env) recheck(pf *PlannedFile) (checked, error) {
	var st checked
	switch pf.Op {
	case OpAdd, OpUpdate, OpDelete:
	default:
		return st, fmt.Errorf("%w: unknown operation %q in plan", ErrInvalidPatch, pf.Op)
	}
	if !filepath.IsAbs(pf.Path) || filepath.Clean(pf.Path) != pf.Path {
		return st, fmt.Errorf("%w: plan path %q is not absolute and clean", ErrInvalidPatch, pf.Path)
	}
	if pf.MoveTo != "" && (pf.Op != OpUpdate || !filepath.IsAbs(pf.MoveTo) || filepath.Clean(pf.MoveTo) != pf.MoveTo) {
		return st, fmt.Errorf("%w: invalid move target %q in plan", ErrInvalidPatch, pf.MoveTo)
	}
	if pf.Op != OpAdd && hashBytes(pf.Old) != pf.OldHash {
		return st, fmt.Errorf("%w: plan for %s is inconsistent (Old does not match OldHash)", ErrInvalidPatch, pf.Path)
	}
	if pf.Op != OpDelete && int64(len(pf.New)) > e.max {
		return st, fmt.Errorf("%w: new content of %s exceeds the %d byte limit", ErrDenied, pf.Path, e.max)
	}
	src, err := e.recheckPath(pf.Path)
	if err != nil {
		return st, err
	}
	st.src = src
	if pf.Op == OpAdd {
		if src.exists() {
			return st, fmt.Errorf("%w: %s was created after verification", ErrStale, pf.Path)
		}
	} else {
		if !src.exists() {
			return st, fmt.Errorf("%w: %s no longer exists", ErrStale, pf.Path)
		}
		cur, _, err := readTarget(src, e.max)
		if err != nil {
			if errors.Is(err, errTooLarge) {
				return st, fmt.Errorf("%w: %s changed since verification: %v", ErrStale, pf.Path, err)
			}
			return st, fmt.Errorf("%w: cannot re-read %s: %v", classifyIOError(err), pf.Path, err)
		}
		if h := hashBytes(cur); h != pf.OldHash {
			return st, fmt.Errorf("%w: %s changed since verification (sha256 %s, expected %s)", ErrStale, pf.Path, short(h), short(pf.OldHash))
		}
	}
	if pf.MoveTo != "" {
		dst, err := e.recheckPath(pf.MoveTo)
		if err != nil {
			return st, err
		}
		if dst.exists() {
			return st, fmt.Errorf("%w: move target %s was created after verification", ErrStale, pf.MoveTo)
		}
		st.dst = dst
	}
	return st, nil
}

func (e *env) recheckPath(p string) (*target, error) {
	t, pr := e.resolveAbs(p, p)
	if pr != nil {
		return nil, fmt.Errorf("%w: %s", pr.err, pr.Reason)
	}
	if t.real != p {
		return nil, fmt.Errorf("%w: %s now resolves to %s", ErrStale, p, t.real)
	}
	return t, nil
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// openParent opens the target's parent directory, creating missing
// directories (journaled) when mkdirs is set.
func (a *applier) openParent(t *target, phase string, mkdirs bool) (*os.Root, error) {
	var made []string
	mk := &made
	if !mkdirs {
		mk = nil
	}
	dir, err := openDirChain(t.root, t.dirs, phase, mk)
	for _, m := range made {
		rel, rerr := filepath.Rel(t.root, m)
		if rerr != nil {
			continue
		}
		comps := splitRel(rel)
		a.journal = append(a.journal, journalEntry{kind: jMkdir, root: t.root, dirs: comps[:len(comps)-1], name: comps[len(comps)-1], abs: m})
	}
	if err != nil && (errors.Is(err, errLinkInPath) || errors.Is(err, errNotDir) || errors.Is(err, fs.ErrNotExist)) {
		// Verify saw a clean, existing chain: something changed since.
		err = fmt.Errorf("%w: parent directory of %s changed since verification: %v", ErrStale, t.real, err)
	}
	return dir, err
}

func (a *applier) create(t *target, data []byte, mode fs.FileMode) error {
	dir, err := a.openParent(t, "apply", true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.Lstat(t.name); err == nil {
		return fmt.Errorf("%w: %s appeared after verification", ErrStale, t.real)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	renamed, err := writeEntry(dir, t.name, t.real, data, mode, "apply", nil)
	if renamed {
		a.journal = append(a.journal, journalEntry{kind: jCreated, root: t.root, dirs: t.dirs, name: t.name, abs: t.real, wrote: hashBytes(data)})
	}
	return err
}

// createMoved writes the new content of a moved file at its target with the
// source's current mode, after confirming the source is unchanged.
func (a *applier) createMoved(src, dst *target, pf *PlannedFile) error {
	sdir, err := a.openParent(src, "apply", false)
	if err != nil {
		return err
	}
	cur, fi, err := readEntry(sdir, src.name, a.e.max)
	sdir.Close()
	if err != nil {
		return fmt.Errorf("%w: cannot re-read %s: %v", ErrStale, src.real, err)
	}
	if hashBytes(cur) != pf.OldHash {
		return fmt.Errorf("%w: %s changed since verification", ErrStale, src.real)
	}
	return a.create(dst, pf.New, fi.Mode().Perm())
}

func (a *applier) replace(t *target, data []byte, oldHash string) error {
	dir, err := a.openParent(t, "apply", false)
	if err != nil {
		return err
	}
	defer dir.Close()
	cur, fi, err := readEntry(dir, t.name, a.e.max)
	if err != nil {
		return fmt.Errorf("%w: cannot re-read %s: %v", ErrStale, t.real, err)
	}
	if hashBytes(cur) != oldHash {
		return fmt.Errorf("%w: %s changed since verification", ErrStale, t.real)
	}
	mode := fi.Mode().Perm()
	renamed, err := writeEntry(dir, t.name, t.real, data, mode, "apply", fi)
	if renamed {
		a.journal = append(a.journal, journalEntry{kind: jReplaced, root: t.root, dirs: t.dirs, name: t.name, abs: t.real, orig: cur, mode: mode, wrote: hashBytes(data)})
	}
	return err
}

func (a *applier) remove(t *target, oldHash string) error {
	dir, err := a.openParent(t, "apply", false)
	if err != nil {
		return err
	}
	defer dir.Close()
	cur, fi, err := readEntry(dir, t.name, a.e.max)
	if err != nil {
		return fmt.Errorf("%w: cannot re-read %s: %v", ErrStale, t.real, err)
	}
	if hashBytes(cur) != oldHash {
		return fmt.Errorf("%w: %s changed since verification", ErrStale, t.real)
	}
	removed, err := removeEntry(dir, t.name, t.real, "apply", fi)
	if removed {
		a.journal = append(a.journal, journalEntry{kind: jRemoved, root: t.root, dirs: t.dirs, name: t.name, abs: t.real, orig: cur, mode: fi.Mode().Perm()})
	}
	return err
}

// rollback undoes the journal in reverse order and returns every step that
// could not be undone.
func (a *applier) rollback() []error {
	var errs []error
	for i := len(a.journal) - 1; i >= 0; i-- {
		if err := a.undo(&a.journal[i]); err != nil {
			errs = append(errs, err)
		}
	}
	a.journal = nil
	return errs
}

func (a *applier) undo(j *journalEntry) error {
	dir, err := openDirChain(j.root, j.dirs, "rollback", nil)
	if err != nil {
		return fmt.Errorf("rollback %s: %w", j.abs, err)
	}
	defer dir.Close()
	switch j.kind {
	case jCreated:
		cur, fi, err := readEntry(dir, j.name, a.e.max)
		if err != nil {
			return fmt.Errorf("rollback: cannot remove created file %s: %w", j.abs, err)
		}
		if hashBytes(cur) != j.wrote {
			return fmt.Errorf("rollback: created file %s was modified concurrently; left in place", j.abs)
		}
		if _, err := removeEntry(dir, j.name, j.abs, "rollback", fi); err != nil {
			return fmt.Errorf("rollback: %w", err)
		}
	case jReplaced:
		cur, fi, err := readEntry(dir, j.name, a.e.max)
		if err != nil {
			return fmt.Errorf("rollback: cannot restore %s: %w", j.abs, err)
		}
		if hashBytes(cur) != j.wrote {
			return fmt.Errorf("rollback: %s was modified concurrently; original not restored", j.abs)
		}
		if _, err := writeEntry(dir, j.name, j.abs, j.orig, j.mode, "rollback", fi); err != nil {
			return fmt.Errorf("rollback: restore %s: %w", j.abs, err)
		}
	case jRemoved:
		if _, err := dir.Lstat(j.name); err == nil {
			return fmt.Errorf("rollback: %s was recreated concurrently; original not restored", j.abs)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("rollback: cannot restore %s: %w", j.abs, err)
		}
		if _, err := writeEntry(dir, j.name, j.abs, j.orig, j.mode, "rollback", nil); err != nil {
			return fmt.Errorf("rollback: restore %s: %w", j.abs, err)
		}
	case jMkdir:
		if err := runTestHook("rollback", "rmdir", j.abs); err != nil {
			return fmt.Errorf("rollback: remove directory %s: %w", j.abs, err)
		}
		fi, err := dir.Lstat(j.name)
		if err != nil {
			return fmt.Errorf("rollback: remove directory %s: %w", j.abs, err)
		}
		if !isPlainDir(fi) {
			return fmt.Errorf("rollback: %s is no longer a directory; left in place", j.abs)
		}
		if err := dir.Remove(j.name); err != nil {
			return fmt.Errorf("rollback: remove directory %s: %w", j.abs, err)
		}
	}
	return nil
}
