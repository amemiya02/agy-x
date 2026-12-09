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
	"syscall"
	"time"
)

// mergeTimeout bounds a merge (and its rollback) once it has started
// changing the target worktree; from then on the caller's cancellation is
// not applied (see the package documentation).
const mergeTimeout = 10 * time.Minute

// maxMessage bounds a merge commit message (it is passed on the command line).
const maxMessage = 8 << 10

// Preflight describes what merging a worktree would do. Target is the target
// worktree's current branch, TargetOID its commit, MergeBase the merge base
// with the worktree branch and Commits the number of worktree-branch commits
// since then. Clean is false when Conflicts lists conflicting paths.
type Preflight struct {
	Clean                        bool
	Conflicts                    []string
	Target, TargetOID, MergeBase string
	Commits                      int
}

// MergeOpts controls Merge. Strategy is "merge" (default; a --no-ff merge
// commit) or "squash" (one commit). Message replaces the default commit
// message. SkipVerify waives the requirement that the last verification
// passed on the current worktree HEAD. DryRun reports what would happen
// without changing the target, the record or calling Checkpoint. Checkpoint,
// when set, is called once every check has passed and before the target
// worktree is touched; it must not call back into the Manager.
type MergeOpts struct {
	Strategy   string
	Message    string
	SkipVerify bool
	DryRun     bool
	Checkpoint func(ctx context.Context) (string, error)
}

// MergeResult is the outcome of Merge. Commit is the new target commit (the
// target commit when nothing needed merging).
type MergeResult struct {
	Merged       bool
	Commit       string
	Conflicts    []string
	CheckpointID string
	Summary      string
}

// plan is a computed preflight plus the commits and tree it was based on.
type plan struct {
	Preflight
	theirs string // worktree branch tip
	tree   string // merge-tree result tree (meaningful when Clean)
}

// Preflight auto-commits the worktree and computes, with git merge-tree
// --write-tree, whether its branch merges cleanly into the target worktree's
// current branch. No worktree, index or ref is changed (merge-tree only adds
// objects). A detached target is refused.
func (m *Manager) Preflight(ctx context.Context, ws, name string) (Preflight, error) {
	if err := m.ready(); err != nil {
		return Preflight{}, err
	}
	if err := validateName(name); err != nil {
		return Preflight{}, err
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return Preflight{}, err
	}
	r, unlock, err := m.lockTree(ctx, rc, name)
	if err != nil {
		return Preflight{}, err
	}
	defer unlock()
	head, err := m.autoCommit(ctx, rc, &r)
	if err != nil {
		return Preflight{}, err
	}
	p, err := m.preflight(ctx, rc, head)
	if err != nil {
		return Preflight{}, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	return p.Preflight, nil
}

func (m *Manager) preflight(ctx context.Context, rc *repoCtx, theirs string) (plan, error) {
	target, err := m.g.CurrentBranch(ctx, rc.top)
	if err != nil {
		return plan{}, err
	}
	if target == "" {
		return plan{}, fmt.Errorf("%w (%s); check out the branch to merge into", ErrDetached, rc.top)
	}
	targetOID, err := m.g.HeadOID(ctx, rc.top)
	if err != nil {
		return plan{}, err
	}
	mb, err := m.g.MergeBase(ctx, rc.top, targetOID, theirs)
	if err != nil {
		return plan{}, err
	}
	tree, conflicts, err := m.g.MergeTree(ctx, rc.top, "", targetOID, theirs)
	if err != nil {
		return plan{}, err
	}
	commits, err := m.countCommits(ctx, rc.top, mb, theirs)
	if err != nil {
		return plan{}, err
	}
	conflicts = dedupeSorted(conflicts)
	return plan{
		Preflight: Preflight{Clean: len(conflicts) == 0, Conflicts: conflicts, Target: target, TargetOID: targetOID, MergeBase: mb, Commits: commits},
		theirs:    theirs,
		tree:      tree,
	}, nil
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	j := 0
	for i := range out {
		if i == 0 || out[i] != out[j-1] {
			out[j] = out[i]
			j++
		}
	}
	return out[:j]
}

// Merge merges the worktree branch into the target worktree's current branch:
// auto-commit, preflight (conflicts refuse with ErrConflicts and set status
// conflict), the verification requirement (ErrNotVerified unless
// SkipVerify), the target check (ErrTargetDirty when the target has staged
// changes or unresolved conflicts, local changes in a path the merge
// touches, or an untracked or ignored file where the merge adds one), then
// Checkpoint, then the merge itself with hooks and signing disabled. Unrelated
// local changes in the target survive. If git fails midway, the target is
// restored to its previous state. On success the record becomes merged.
// A branch already contained in the target is recorded as merged without a
// new commit (Merged false). DryRun returns the same refusals and a summary
// of what would happen; like Preflight it still auto-commits the worktree.
// If the merge commit was made but the record could not be updated, the
// result still reports Merged and Commit alongside the error.
func (m *Manager) Merge(ctx context.Context, ws, name string, o MergeOpts) (MergeResult, error) {
	if err := m.ready(); err != nil {
		return MergeResult{}, err
	}
	if err := validateName(name); err != nil {
		return MergeResult{}, err
	}
	strategy := strings.TrimSpace(o.Strategy)
	if strategy == "" {
		strategy = StrategyMerge
	}
	if strategy != StrategyMerge && strategy != StrategySquash {
		return MergeResult{}, fmt.Errorf("worktree: unknown merge strategy %q (merge or squash)", o.Strategy)
	}
	rc, err := m.repo(ctx, ws)
	if err != nil {
		return MergeResult{}, err
	}
	r, unlockTree, err := m.lockTree(ctx, rc, name)
	if err != nil {
		return MergeResult{}, err
	}
	defer unlockTree()
	head, err := m.autoCommit(ctx, rc, &r)
	if err != nil {
		return MergeResult{}, err
	}
	unlockRepo, err := repoLocks.lock(ctx, rc.common)
	if err != nil {
		return MergeResult{}, err
	}
	defer unlockRepo()

	p, err := m.preflight(ctx, rc, head)
	if err != nil {
		return MergeResult{}, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	res := MergeResult{Conflicts: p.Conflicts}
	if p.Commits == 0 {
		res.Commit = p.TargetOID
		res.Summary = fmt.Sprintf("nothing to merge: %s is already contained in %s", r.branch, p.Target)
		if o.DryRun {
			res.Summary = "dry run: " + res.Summary
			return res, nil
		}
		meta := r.meta
		meta.MergedHead, meta.Strategy = head, strategy
		if err := m.setStatus(ctx, &r, StatusMerged, &meta); err != nil {
			return res, err
		}
		return res, nil
	}
	if !p.Clean {
		res.Summary = fmt.Sprintf("%s conflicts with %s in %d path(s): %s", r.branch, p.Target, len(p.Conflicts), listPreview(p.Conflicts, 10))
		if !o.DryRun {
			if err := m.setStatus(ctx, &r, StatusConflict, nil); err != nil {
				return res, err
			}
		}
		return res, fmt.Errorf("%w: %s", ErrConflicts, res.Summary)
	}
	if !o.SkipVerify && !r.verifiedAt(head) {
		res.Summary = verifyGap(&r, head)
		return res, fmt.Errorf("%w: %s", ErrNotVerified, res.Summary)
	}
	t, err := m.checkTarget(ctx, rc, p)
	if err != nil {
		res.Summary = err.Error()
		return res, err
	}
	msg := mergeMessage(&r, o.Message, strategy)
	if o.DryRun {
		res.Summary = fmt.Sprintf("dry run: would %s %d commit(s) from %s into %s, changing %d file(s)",
			strategyVerb(strategy), p.Commits, r.branch, p.Target, len(t.touched))
		return res, nil
	}
	if o.Checkpoint != nil {
		id, err := o.Checkpoint(ctx)
		if err != nil {
			return res, fmt.Errorf("worktree %s: checkpoint before merge: %w", r.name, err)
		}
		res.CheckpointID = id
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	mctx, cancel := detached(ctx, mergeTimeout)
	defer cancel()
	commit, merged, err := m.runMerge(mctx, rc, p, t, strategy, msg)
	if err != nil {
		err = fmt.Errorf("worktree %s: %w", r.name, err)
		res.Summary = err.Error()
		return res, err
	}
	res.Commit, res.Merged = commit, merged
	if merged {
		res.Summary = fmt.Sprintf("%s %d commit(s) from %s into %s as %s; %d file(s) changed",
			strategyPast(strategy), p.Commits, r.branch, p.Target, short(commit), len(t.touched))
		if res.CheckpointID != "" {
			res.Summary += "; checkpoint " + res.CheckpointID
		}
		m.log.Info("worktree: merged", "name", r.name, "target", p.Target, "commit", commit, "strategy", strategy)
	} else {
		res.Summary = fmt.Sprintf("nothing to merge: the changes of %s are already in %s", r.branch, p.Target)
	}
	meta := r.meta
	meta.MergedHead, meta.Strategy = head, strategy
	if err := m.setStatus(mctx, &r, StatusMerged, &meta); err != nil {
		// The target already has the merge; report it alongside the error.
		m.log.Error("worktree: merged but recording the merged status failed", "name", r.name, "commit", commit, "err", err)
		return res, fmt.Errorf("worktree %s: merged into %s as %s, but recording the merged status failed: %w", r.name, p.Target, short(commit), err)
	}
	return res, nil
}

func strategyVerb(s string) string {
	if s == StrategySquash {
		return "squash"
	}
	return "merge"
}

func strategyPast(s string) string {
	if s == StrategySquash {
		return "squashed"
	}
	return "merged"
}

func short(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

func listPreview(list []string, n int) string {
	if len(list) <= n {
		return strings.Join(list, ", ")
	}
	return strings.Join(list[:n], ", ") + fmt.Sprintf(" and %d more", len(list)-n)
}

func verifyGap(r *record, head string) string {
	switch {
	case r.meta.Result == nil:
		return fmt.Sprintf("worktree %s has not been verified; run verify (or skip_verify)", r.name)
	case r.meta.Head != head:
		return fmt.Sprintf("the last verify of %s ran on %s but the branch is now at %s; verify again (or skip_verify)", r.name, short(r.meta.Head), short(head))
	default:
		return fmt.Sprintf("the last verify of %s at %s has status %s; fix it and verify again (or skip_verify)", r.name, short(head), r.meta.Result.Status)
	}
}

func mergeMessage(r *record, msg, strategy string) string {
	msg = strings.TrimSpace(strings.ReplaceAll(msg, "\x00", ""))
	if msg == "" {
		subject := fmt.Sprintf("agy-x: merge worktree %s (%s)", r.name, r.branch)
		if strategy == StrategySquash {
			subject = fmt.Sprintf("agy-x: squash worktree %s (%s)", r.name, r.branch)
		}
		msg = subject
		if r.task != "" {
			msg += "\n\n" + r.task
		}
	}
	if len(msg) > maxMessage {
		msg = msg[:maxMessage]
	}
	return msg + "\n"
}

// targetPlan is what a merge would change in the target worktree.
type targetPlan struct {
	touched []string // paths whose target content changes
	added   []string // touched paths absent from the target commit
	newDirs []string // directories the merge would create, deepest first
	gitDir  string   // the target worktree's git directory
}

// checkTarget verifies that the merge can run in the target worktree without
// touching local changes.
func (m *Manager) checkTarget(ctx context.Context, rc *repoCtx, p plan) (targetPlan, error) {
	var t targetPlan
	var err error
	if t.touched, err = m.changedNames(ctx, rc.top, nil, p.TargetOID, p.tree, ""); err != nil {
		return t, fmt.Errorf("worktree: merge paths: %w", err)
	}
	if t.added, err = m.changedNames(ctx, rc.top, nil, p.TargetOID, p.tree, "A"); err != nil {
		return t, fmt.Errorf("worktree: merge paths: %w", err)
	}
	out, err := m.g.Run(ctx, rc.top, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return t, fmt.Errorf("worktree: git dir: %w", err)
	}
	t.gitDir = filepath.Clean(filepath.FromSlash(strings.TrimSpace(string(out))))
	for _, f := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply"} {
		if _, err := os.Lstat(filepath.Join(t.gitDir, f)); err == nil {
			return t, fmt.Errorf("%w: a merge, rebase or cherry-pick is in progress in %s (%s)", ErrTargetDirty, rc.top, f)
		}
	}
	entries, err := m.status(ctx, rc.top, nil, false)
	if err != nil {
		return t, err
	}
	touched := map[string]bool{}
	for _, p := range t.touched {
		touched[p] = true
	}
	var staged, overlap []string
	for _, e := range entries {
		if e.unmerged() {
			return t, fmt.Errorf("%w: %s has unresolved conflicts (%s)", ErrTargetDirty, rc.top, e.path)
		}
		if e.staged() {
			staged = append(staged, e.path)
		}
		for _, q := range []string{e.path, e.orig} {
			if q != "" && touched[q] {
				overlap = append(overlap, q)
			}
		}
	}
	if len(staged) > 0 {
		return t, fmt.Errorf("%w: %s has staged changes (%s); commit or unstage them first", ErrTargetDirty, rc.top, listPreview(dedupeSorted(staged), 10))
	}
	if len(overlap) > 0 {
		return t, fmt.Errorf("%w: %s", ErrTargetDirty, listPreview(dedupeSorted(overlap), 10))
	}
	// Paths the merge adds must not exist on disk (untracked or ignored files
	// would be overwritten), and their parents must be directories, absent, or
	// tracked files the merge removes.
	dirs := map[string]bool{}
	for _, p := range t.added {
		abs := filepath.Join(rc.top, filepath.FromSlash(p))
		if fi, err := os.Lstat(abs); err == nil {
			if fi.IsDir() {
				return t, fmt.Errorf("%w: %s is a directory in %s, but the merge puts a file there; merge this change by hand", ErrTargetDirty, p, rc.top)
			}
			return t, fmt.Errorf("%w: %s exists in %s but is not tracked; move it away first", ErrTargetDirty, p, rc.top)
		}
		for d := filepath.Dir(abs); len(d) > len(rc.top); d = filepath.Dir(d) {
			fi, err := os.Lstat(d)
			if absent(err) {
				dirs[d] = true
				continue
			}
			if err != nil {
				return t, fmt.Errorf("worktree: %s: %w", d, err)
			}
			if !fi.IsDir() {
				rel, _ := filepath.Rel(rc.top, d)
				if touched[filepath.ToSlash(rel)] {
					// The merge replaces this clean tracked file with a directory.
					dirs[d] = true
					continue
				}
				return t, fmt.Errorf("%w: %s is a file in %s, but the merge needs a directory there", ErrTargetDirty, filepath.ToSlash(rel), rc.top)
			}
			break
		}
	}
	for d := range dirs {
		t.newDirs = append(t.newDirs, d)
	}
	sort.Slice(t.newDirs, func(i, j int) bool { return len(t.newDirs[i]) > len(t.newDirs[j]) })
	return t, nil
}

// absent reports whether err from a file system call on a path means that
// nothing is there: the path does not exist or one of its parents is a file.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// runMerge performs the merge in the target worktree and returns the new
// HEAD. merged is false when a squash produced no change. On failure the
// target is restored.
func (m *Manager) runMerge(ctx context.Context, rc *repoCtx, p plan, t targetPlan, strategy, msg string) (string, bool, error) {
	env := identityEnv
	var err error
	if strategy == StrategySquash {
		_, err = m.g.RunEnv(ctx, rc.top, env, nil, hardened("merge", "--squash", "--no-autostash", "--no-verify", "--no-progress", "--no-stat", "-s", "ort", p.theirs)...)
		if err == nil {
			_, derr := m.g.Run(ctx, rc.top, "diff", "--cached", "--quiet", "--no-ext-diff")
			switch {
			case derr == nil:
				// The branch's changes are already in the target.
				_ = os.Remove(filepath.Join(t.gitDir, "SQUASH_MSG"))
				return p.TargetOID, false, nil
			case exitCode(derr) != 1:
				err = derr
			default:
				_, err = m.runInput(ctx, rc.top, env, msg, hardened("commit", "--no-verify", "--quiet", "--cleanup=whitespace", "-F", "-")...)
			}
		}
	} else {
		_, err = m.g.RunEnv(ctx, rc.top, env, nil, hardened("merge", "--no-ff", "--no-autostash", "--no-verify", "--no-edit", "--no-progress", "--no-stat", "-s", "ort", "-m", msg, p.theirs)...)
	}
	if err != nil {
		return m.recoverMerge(ctx, rc, p, t, strategy, err)
	}
	commit, err := m.g.HeadOID(ctx, rc.top)
	if err != nil {
		return "", false, err
	}
	return commit, true, nil
}

// recoverMerge handles a git failure during runMerge under a fresh context
// (the merge context may be the one that expired). If HEAD is a commit with
// the planned tree on top of the old target commit (and, for a merge, the
// branch tip as second parent), the merge landed and is reported as done.
// If HEAD moved to anything else, the target is left untouched. Otherwise the
// target is restored with restoreTarget.
func (m *Manager) recoverMerge(parent context.Context, rc *repoCtx, p plan, t targetPlan, strategy string, mergeErr error) (string, bool, error) {
	ctx, cancel := detached(parent, cleanupTimeout)
	defer cancel()
	head, err := m.g.HeadOID(ctx, rc.top)
	if err != nil {
		return "", false, errors.Join(fmt.Errorf("merge failed: %w", mergeErr), fmt.Errorf("reading HEAD of %s: %w; target left as is", rc.top, err))
	}
	if head != p.TargetOID {
		if m.landed(ctx, rc, p, strategy, head) {
			m.log.Warn("worktree: git reported an error but the merge commit exists", "top", rc.top, "commit", head, "err", mergeErr)
			return head, true, nil
		}
		return "", false, fmt.Errorf("merge failed: %w; HEAD of %s moved from %s to %s, which is not the planned merge, so the target was left as is",
			mergeErr, rc.top, short(p.TargetOID), short(head))
	}
	if err := m.restoreTarget(ctx, rc, p, t); err != nil {
		m.log.Error("worktree: restoring the target after a failed merge", "top", rc.top, "err", err)
		return "", false, errors.Join(fmt.Errorf("merge failed: %w", mergeErr), fmt.Errorf("restoring %s: %w", rc.top, err))
	}
	return "", false, fmt.Errorf("merge failed (target restored): %w", mergeErr)
}

// landed reports whether commit is the merge runMerge set out to create: its
// tree is the planned tree, its first parent the old target commit and, for
// the merge strategy, its second (and last) parent the branch tip.
func (m *Manager) landed(ctx context.Context, rc *repoCtx, p plan, strategy, commit string) bool {
	out, err := m.g.Run(ctx, rc.top, "cat-file", "commit", commit)
	if err != nil {
		return false
	}
	var tree string
	var parents []string
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			break // end of the header
		}
		if v, ok := strings.CutPrefix(line, "tree "); ok {
			tree = v
		} else if v, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, v)
		}
	}
	if tree != p.tree || len(parents) == 0 || parents[0] != p.TargetOID {
		return false
	}
	if strategy == StrategyMerge {
		return len(parents) == 2 && parents[1] == p.theirs
	}
	return len(parents) == 1
}

// restoreTarget returns the target worktree to its pre-merge state after a
// failed merge that left HEAD in place: abort an in-progress merge, remove
// the paths and directories the merge created, put every other touched path
// whose index entry or file differs from the target commit back, and delete
// leftover merge state files. checkTarget guaranteed that the index matched
// HEAD and that no touched path had local changes, so nothing of the user's
// is overwritten. A stale index.lock is reported, not removed: another git
// process may own it.
func (m *Manager) restoreTarget(ctx context.Context, rc *repoCtx, p plan, t targetPlan) error {
	var errs []error
	if _, err := os.Lstat(filepath.Join(t.gitDir, "MERGE_HEAD")); err == nil {
		if _, err := m.g.Run(ctx, rc.top, hardened("merge", "--abort")...); err != nil {
			errs = append(errs, fmt.Errorf("merge --abort: %w", err))
		}
	}
	// Added paths go first: a tracked file the merge replaced by a directory
	// can only be checked out again once that directory is gone.
	if len(t.added) > 0 {
		if _, err := m.runInput(ctx, rc.top, nil, strings.Join(t.added, "\x00")+"\x00",
			hardened("update-index", "--force-remove", "-z", "--stdin")...); err != nil {
			errs = append(errs, fmt.Errorf("unstage added paths: %w", err))
		}
		for _, q := range t.added {
			abs := filepath.Join(rc.top, filepath.FromSlash(q))
			if err := os.Remove(abs); err != nil && !absent(err) {
				errs = append(errs, err)
			}
		}
		for _, d := range t.newDirs {
			// Only a directory is removed: d may still be the tracked file the
			// merge was going to replace.
			if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
				continue
			}
			if err := os.Remove(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	added := map[string]bool{}
	for _, a := range t.added {
		added[a] = true
	}
	touched := map[string]bool{}
	for _, q := range t.touched {
		if !added[q] {
			touched[q] = true
		}
	}
	differs := map[string]bool{}
	for _, cached := range []bool{false, true} {
		args := []string{"-c", "core.quotePath=false", "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv"}
		if cached {
			args = append(args, "--cached")
		}
		out, err := m.g.Run(ctx, rc.top, append(args, p.TargetOID, "--")...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, q := range splitNul(out) {
			if touched[q] {
				differs[q] = true
			}
		}
	}
	if len(differs) > 0 {
		list := make([]string, 0, len(differs))
		for q := range differs {
			list = append(list, q)
		}
		sort.Strings(list)
		if _, err := m.runInput(ctx, rc.top, []string{"GIT_LITERAL_PATHSPECS=1"}, strings.Join(list, "\x00")+"\x00",
			hardened("checkout", p.TargetOID, "--pathspec-from-file=-", "--pathspec-file-nul")...); err != nil {
			errs = append(errs, fmt.Errorf("restore %d path(s): %w", len(list), err))
		}
	}
	for _, f := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "AUTO_MERGE", "SQUASH_MSG"} {
		if err := os.Remove(filepath.Join(t.gitDir, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(t.gitDir, "index.lock")); err == nil {
		errs = append(errs, fmt.Errorf("%s remains; remove it once no git process is running in %s", filepath.Join(t.gitDir, "index.lock"), rc.top))
	}
	return errors.Join(errs...)
}
