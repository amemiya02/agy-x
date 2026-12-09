package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// Identity of agy-x's internal commits.
const (
	identityName  = "agy-x"
	identityEmail = "agy-x@localhost"
)

var identityEnv = []string{
	"GIT_AUTHOR_NAME=" + identityName,
	"GIT_AUTHOR_EMAIL=" + identityEmail,
	"GIT_COMMITTER_NAME=" + identityName,
	"GIT_COMMITTER_EMAIL=" + identityEmail,
}

// hardened prefixes args with the configuration used for every internal
// commit and merge: no hooks, no signing, no automatic gc/maintenance, no
// signature verification of agy-x's own unsigned commits, no autostash, no
// fsmonitor command.
func hardened(args ...string) []string {
	out := []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "commit.gpgSign=false",
		"-c", "merge.verifySignatures=false",
		"-c", "merge.autoStash=false",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.quotePath=false",
	}
	return append(out, args...)
}

// detached returns a context that ignores the caller's cancellation but is
// bounded by d. It is used once a mutating git sequence has started, because
// killing git halfway leaves stale lock files and half-written state.
func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// exitCode returns the exit code of a failed git command, or -1.
func exitCode(err error) int {
	var ge *vcs.GitError
	if errors.As(err, &ge) {
		return ge.ExitCode
	}
	return -1
}

func samePath(a, b string) bool { return lockKey(a) == lockKey(b) }

// readGitPointer reads a "gitdir: <path>"-style file (or a bare path) and
// returns its target, resolved against base when relative.
func readGitPointer(file, prefix, base string) (string, error) {
	fi, err := os.Lstat(file)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return "", fmt.Errorf("%w: %s is not a small regular file", ErrUnsafe, file)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(b))
	if prefix != "" {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			return "", fmt.Errorf("%w: %s does not start with %q", ErrUnsafe, file, prefix)
		}
		line = strings.TrimSpace(rest)
	}
	if line == "" || strings.ContainsAny(line, "\x00\n") {
		return "", fmt.Errorf("%w: %s is malformed", ErrUnsafe, file)
	}
	p := filepath.FromSlash(line)
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p), nil
}

// treeEnv verifies that r.path is a linked worktree of rc's repository whose
// administrative directory points back at it, and returns the environment
// that pins git to that worktree (see the package documentation).
func (m *Manager) treeEnv(rc *repoCtx, r *record) ([]string, error) {
	wt, err := filepath.EvalSymlinks(r.path)
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if !samePath(wt, r.path) {
		return nil, fmt.Errorf("%w: %s now resolves to %s", ErrUnsafe, r.path, wt)
	}
	gitFile := filepath.Join(wt, ".git")
	gd, err := readGitPointer(gitFile, "gitdir:", wt)
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if gd, err = filepath.EvalSymlinks(gd); err != nil {
		return nil, fmt.Errorf("worktree %s: git dir: %w", r.name, err)
	}
	admin, err := filepath.EvalSymlinks(filepath.Join(rc.common, "worktrees"))
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if !samePath(filepath.Dir(gd), admin) {
		return nil, fmt.Errorf("%w: %s points at %s, outside %s", ErrUnsafe, gitFile, gd, admin)
	}
	back, err := readGitPointer(filepath.Join(gd, "gitdir"), "", gd)
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if b, err := filepath.EvalSymlinks(back); err == nil {
		back = b
	}
	if !samePath(back, gitFile) {
		return nil, fmt.Errorf("%w: %s belongs to %s, not %s", ErrUnsafe, gd, back, gitFile)
	}
	// GIT_COMMON_DIR pins configuration, hooks and objects, but git's ref
	// store reads the commondir file itself, so it must be intact as well.
	cd, err := readGitPointer(filepath.Join(gd, "commondir"), "", gd)
	if err != nil {
		return nil, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if c, err := filepath.EvalSymlinks(cd); err == nil {
		cd = c
	}
	if !samePath(cd, rc.common) {
		return nil, fmt.Errorf("%w: %s/commondir points at %s, not %s", ErrUnsafe, gd, cd, rc.common)
	}
	return []string{"GIT_DIR=" + gd, "GIT_COMMON_DIR=" + rc.common, "GIT_WORK_TREE=" + wt}, nil
}

// statusEntry is one porcelain v1 status record.
type statusEntry struct {
	x, y byte
	path string
	orig string // rename/copy source
}

func (e statusEntry) staged() bool { return e.x != ' ' && e.x != '?' && e.x != '!' }

func (e statusEntry) unmerged() bool {
	switch string([]byte{e.x, e.y}) {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	}
	return false
}

// status runs `git status --porcelain=v1 -z --untracked-files=all` in dir.
// exclState leaves out agy-x's own .agy-x directory.
func (m *Manager) status(ctx context.Context, dir string, env []string, exclState bool) ([]statusEntry, error) {
	args := []string{"-c", "core.quotePath=false", "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames"}
	if exclState {
		args = append(args, "--", ".", ":(exclude,top)"+paths.WorkspaceDirName)
	}
	out, err := m.g.RunEnv(ctx, dir, env, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("worktree: status %s: %w", dir, err)
	}
	return parseStatus(out)
}

func parseStatus(out []byte) ([]statusEntry, error) {
	var list []statusEntry
	for len(out) > 0 {
		i := bytes.IndexByte(out, 0)
		if i < 0 {
			return nil, errors.New("worktree: malformed status output")
		}
		rec := out[:i]
		out = out[i+1:]
		if len(rec) < 4 || rec[2] != ' ' {
			return nil, fmt.Errorf("worktree: malformed status record %q", rec)
		}
		e := statusEntry{x: rec[0], y: rec[1], path: string(rec[3:])}
		if e.x == 'R' || e.x == 'C' || e.y == 'R' || e.y == 'C' {
			j := bytes.IndexByte(out, 0)
			if j < 0 {
				return nil, errors.New("worktree: malformed rename status record")
			}
			e.orig = string(out[:j])
			out = out[j+1:]
		}
		list = append(list, e)
	}
	return list, nil
}

// statusPaths lists every path in entries (both sides of a rename), sorted.
func statusPaths(entries []statusEntry) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range entries {
		for _, p := range []string{e.path, e.orig} {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

// checkRev refuses revisions git could parse as options or that contain
// line breaks.
func checkRev(rev string) error {
	if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\x00\r\n") {
		return fmt.Errorf("%w: revision %q", ErrInvalidName, rev)
	}
	return nil
}

// resolveCommit resolves rev to a commit OID in dir; ok=false when it does
// not name a commit.
func (m *Manager) resolveCommit(ctx context.Context, dir, rev string) (string, bool, error) {
	if err := checkRev(rev); err != nil {
		return "", false, err
	}
	out, err := m.g.Run(ctx, dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		if exitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

// resolveBase resolves a base revision in the target worktree. A name that is
// also a local branch resolves to that branch.
func (m *Manager) resolveBase(ctx context.Context, top, rev string) (string, bool, error) {
	if !strings.HasPrefix(rev, "refs/") && rev != "HEAD" {
		if oid, ok, err := m.resolveCommit(ctx, top, "refs/heads/"+rev); err != nil || ok {
			return oid, ok, err
		}
	}
	return m.resolveCommit(ctx, top, rev)
}

// baseCommit is the commit the base ref names now (evaluated in the target
// worktree), or the recorded base OID when the ref no longer resolves.
func (m *Manager) baseCommit(ctx context.Context, rc *repoCtx, r *record) (string, error) {
	if r.baseRef != "" {
		oid, ok, err := m.resolveBase(ctx, rc.top, r.baseRef)
		if err != nil {
			return "", err
		}
		if ok {
			return oid, nil
		}
	}
	if r.baseOID == "" {
		return "", fmt.Errorf("worktree %s: base %q does not resolve", r.name, r.baseRef)
	}
	return r.baseOID, nil
}

// branchTip returns the commit the worktree branch points at.
func (m *Manager) branchTip(ctx context.Context, rc *repoCtx, r *record) (string, error) {
	oid, ok, err := m.resolveCommit(ctx, rc.top, "refs/heads/"+r.branch)
	if err != nil {
		return "", fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if !ok {
		return "", fmt.Errorf("%w: branch %s of worktree %s does not exist", ErrNotFound, r.branch, r.name)
	}
	return oid, nil
}

// leftRight counts commits reachable only from a and only from b.
func (m *Manager) leftRight(ctx context.Context, dir, a, b string) (int, int, error) {
	out, err := m.g.Run(ctx, dir, "rev-list", "--left-right", "--count", a+"..."+b, "--")
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("worktree: unexpected rev-list output %q", out)
	}
	l, err1 := strconv.Atoi(f[0])
	r, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("worktree: unexpected rev-list output %q", out)
	}
	return l, r, nil
}

func (m *Manager) countCommits(ctx context.Context, dir, from, to string) (int, error) {
	out, err := m.g.Run(ctx, dir, "rev-list", "--count", from+".."+to, "--")
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("worktree: unexpected rev-list output %q", out)
	}
	return n, nil
}

func (m *Manager) isAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	_, err := m.g.Run(ctx, dir, "merge-base", "--is-ancestor", a, b)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	default:
		return false, err
	}
}

// changedNames lists paths that differ between two tree-ishes, sorted.
func (m *Manager) changedNames(ctx context.Context, dir string, env []string, from, to string, filter string) ([]string, error) {
	args := []string{"-c", "core.quotePath=false", "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv"}
	if filter != "" {
		args = append(args, "--diff-filter="+filter)
	}
	args = append(args, from, to, "--")
	out, err := m.g.RunEnv(ctx, dir, env, nil, args...)
	if err != nil {
		return nil, err
	}
	list := splitNul(out)
	sort.Strings(list)
	return list, nil
}

func splitNul(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	parts := strings.Split(string(b), "\x00")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// ensureOnBranch refuses to work in a worktree whose HEAD is not its branch
// (the agent switched branches or detached HEAD inside it).
func (m *Manager) ensureOnBranch(ctx context.Context, r *record, env []string) error {
	out, err := m.g.RunEnv(ctx, r.path, env, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if exitCode(err) == 1 {
			return fmt.Errorf("%w: %s has a detached HEAD, expected branch %s", ErrWrongBranch, r.name, r.branch)
		}
		return fmt.Errorf("worktree %s: %w", r.name, err)
	}
	if got := strings.TrimSpace(string(out)); got != "refs/heads/"+r.branch {
		return fmt.Errorf("%w: %s is on %s, expected refs/heads/%s", ErrWrongBranch, r.name, got, r.branch)
	}
	return nil
}

// commitMessage is the message of an automatic commit.
func commitMessage(r *record) string {
	subject := strings.TrimSpace(strings.ReplaceAll(r.task, "\x00", ""))
	if subject == "" {
		subject = r.name
	}
	return "agy-x: " + subject + "\n"
}

// autoCommit commits every uncommitted change in the worktree on its branch
// and returns the branch tip afterwards. The caller holds the worktree lock.
// A new commit moves a verified, merged or conflict record back to active,
// since what was verified or merged is no longer the branch tip.
func (m *Manager) autoCommit(ctx context.Context, rc *repoCtx, r *record) (string, error) {
	if fi, err := os.Lstat(r.path); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%w: directory of worktree %s is missing (%s)", ErrNotFound, r.name, r.path)
	}
	env, err := m.treeEnv(rc, r)
	if err != nil {
		return "", err
	}
	if err := m.ensureOnBranch(ctx, r, env); err != nil {
		return "", err
	}
	entries, err := m.status(ctx, r.path, env, true)
	if err != nil {
		return "", err
	}
	if len(entries) > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// From here on the commit runs to completion: a killed git add or
		// commit would leave the worktree's index.lock behind.
		dctx, cancel := detached(ctx, mergeTimeout)
		defer cancel()
		committed, err := m.commitAll(dctx, r, env)
		if err != nil {
			return "", err
		}
		if committed {
			switch r.status {
			case StatusVerified, StatusMerged, StatusConflict:
				if err := m.setStatus(dctx, r, StatusActive, nil); err != nil {
					return "", err
				}
			}
		}
	}
	return m.branchTip(ctx, rc, r)
}

// commitAll stages everything (except .agy-x) and commits it when anything
// ended up staged.
func (m *Manager) commitAll(ctx context.Context, r *record, env []string) (bool, error) {
	if _, err := m.g.RunEnv(ctx, r.path, env, nil, hardened("add", "-A", "--", ".", ":(exclude,top)"+paths.WorkspaceDirName)...); err != nil {
		return false, fmt.Errorf("worktree %s: stage changes: %w", r.name, err)
	}
	_, err := m.g.RunEnv(ctx, r.path, env, nil, hardened("diff", "--cached", "--quiet", "--no-ext-diff")...)
	switch {
	case err == nil:
		return false, nil // nothing stageable (e.g. only dirty submodule contents)
	case exitCode(err) != 1:
		return false, fmt.Errorf("worktree %s: %w", r.name, err)
	}
	cenv := append(append([]string{}, env...), identityEnv...)
	if _, err := m.g.RunEnv(ctx, r.path, cenv, strings.NewReader(commitMessage(r)),
		hardened("commit", "--no-verify", "--quiet", "--no-edit", "--cleanup=whitespace", "-F", "-")...); err != nil {
		return false, fmt.Errorf("worktree %s: commit: %w", r.name, err)
	}
	m.log.Debug("worktree: auto-committed", "name", r.name)
	return true, nil
}

// runInput runs git with data on stdin.
func (m *Manager) runInput(ctx context.Context, dir string, env []string, data string, args ...string) ([]byte, error) {
	var in io.Reader
	if data != "" {
		in = strings.NewReader(data)
	}
	return m.g.RunEnv(ctx, dir, env, in, args...)
}

// requireGit checks that git supports merge-tree --write-tree. Success and a
// too-old version are remembered; other failures are retried next time.
func (m *Manager) requireGit(ctx context.Context) error {
	m.versionMu.Lock()
	defer m.versionMu.Unlock()
	if m.versionOK || m.versionErr != nil {
		return m.versionErr
	}
	v, err := m.g.Version(ctx)
	if err != nil {
		return fmt.Errorf("worktree: git version: %w", err)
	}
	major, minor, ok := parseMajorMinor(v)
	if !ok {
		return fmt.Errorf("worktree: unparseable git version %q", v)
	}
	if major < 2 || (major == 2 && minor < 38) {
		m.versionErr = fmt.Errorf("%w: worktrees need git >= 2.38 (merge-tree --write-tree), found %s", ErrGitTooOld, v)
		return m.versionErr
	}
	m.versionOK = true
	return nil
}

func parseMajorMinor(v string) (int, int, bool) {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	num := func(s string) (int, bool) {
		end := 0
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
		}
		if end == 0 {
			return 0, false
		}
		n, err := strconv.Atoi(s[:end])
		return n, err == nil
	}
	major, ok1 := num(parts[0])
	minor, ok2 := num(parts[1])
	return major, minor, ok1 && ok2
}
