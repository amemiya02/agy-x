package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// defaultDir is used when worktree.dir is empty (the built-in default).
const defaultDir = ".agy-x/worktrees"

var nameRE = lazyre.New(`^[a-z0-9][a-z0-9._-]{0,48}$`)

// windowsDevices are names Windows reserves in every directory, with or
// without an extension. They are refused everywhere so a worktree created on
// one platform can be checked out on another.
var windowsDevices = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// validateName checks a worktree name: ^[a-z0-9][a-z0-9._-]{0,48}$, plus
// git's ref-name rules for one path component (no "..", no trailing "." or
// ".lock") and no Windows device name.
func validateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("%w %q: use 1-49 characters from a-z, 0-9, '.', '_' and '-', starting with a letter or digit", ErrInvalidName, name)
	}
	switch {
	case strings.Contains(name, ".."):
		return fmt.Errorf("%w %q: must not contain \"..\"", ErrInvalidName, name)
	case strings.HasSuffix(name, ".lock"):
		return fmt.Errorf("%w %q: must not end with \".lock\"", ErrInvalidName, name)
	case strings.HasSuffix(name, "."):
		return fmt.Errorf("%w %q: must not end with \".\"", ErrInvalidName, name)
	}
	stem, _, _ := strings.Cut(name, ".")
	if windowsDevices[stem] {
		return fmt.Errorf("%w %q: %q is a reserved device name on Windows", ErrInvalidName, name, stem)
	}
	return nil
}

// checkBranchName asks git whether refs/heads/<branch> is a valid ref name.
func (m *Manager) checkBranchName(ctx context.Context, branch string) error {
	if strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, "\x00\r\n") {
		return fmt.Errorf("%w: branch %q", ErrInvalidName, branch)
	}
	if _, err := m.g.Run(ctx, "", "check-ref-format", "refs/heads/"+branch); err != nil {
		if exitCode(err) == 1 {
			return fmt.Errorf("%w: git refuses branch name %q", ErrInvalidName, branch)
		}
		return fmt.Errorf("worktree: check-ref-format: %w", err)
	}
	return nil
}

// layout is where a workspace's worktrees live.
type layout struct {
	base   string // canonical directory holding the worktrees
	prefix string // branch prefix
}

// isDotGit reports whether a path component names a git directory, including
// the spellings Windows treats as ".git" (trailing dots or spaces, the 8.3
// short name GIT~1).
func isDotGit(c string) bool {
	return strings.EqualFold(strings.TrimRight(c, ". "), ".git") || strings.EqualFold(c, "git~1")
}

// layoutFor resolves (creating it when create is set) the worktree directory
// for cfg. A relative directory must stay inside the toplevel: every existing
// component is checked, and a symlinked component must resolve inside the
// toplevel. No layout may resolve inside the git directory common. Without
// create, a missing directory is resolved lexically.
func layoutFor(top, common string, wc config.WorktreeConfig, create bool) (layout, error) {
	prefix := wc.BranchPrefix
	if prefix == "" {
		return layout{}, fmt.Errorf("%w: worktree.branch_prefix must not be empty", ErrInvalidName)
	}
	dir := strings.TrimSpace(wc.Dir)
	if dir == "" {
		dir = defaultDir
	}
	dir = paths.ExpandHome(dir)
	var base string
	var err error
	if filepath.IsAbs(dir) {
		if within(common, filepath.Clean(dir)) {
			return layout{}, fmt.Errorf("%w: worktree.dir %q is inside the git directory %s", ErrInvalidPath, wc.Dir, common)
		}
		base, err = absoluteBase(filepath.Clean(dir), create)
	} else {
		base, err = relativeBase(top, dir, create)
	}
	if err != nil {
		return layout{}, err
	}
	if lockKey(base) == lockKey(top) {
		return layout{}, fmt.Errorf("%w: worktree.dir %q resolves to the repository toplevel", ErrInvalidPath, wc.Dir)
	}
	if within(common, base) {
		return layout{}, fmt.Errorf("%w: worktree.dir %q resolves inside the git directory %s", ErrInvalidPath, wc.Dir, common)
	}
	return layout{base: base, prefix: prefix}, nil
}

func absoluteBase(dir string, create bool) (string, error) {
	if create {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("worktree: create %s: %w", dir, err)
		}
	}
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if !create && errors.Is(err, fs.ErrNotExist) {
			return dir, nil
		}
		return "", fmt.Errorf("worktree: %s: %w", dir, err)
	}
	fi, err := os.Stat(r)
	if err != nil {
		return "", fmt.Errorf("worktree: %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w: %s is not a directory", ErrInvalidPath, dir)
	}
	return filepath.Clean(r), nil
}

func relativeBase(top, dir string, create bool) (string, error) {
	rel := filepath.Clean(dir)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("%w: worktree.dir %q must stay inside the repository", ErrInvalidPath, dir)
	}
	comps := strings.Split(rel, string(filepath.Separator))
	for _, c := range comps {
		if isDotGit(c) {
			return "", fmt.Errorf("%w: worktree.dir %q is inside a .git directory", ErrInvalidPath, dir)
		}
	}
	cur := top
	for i := 0; i < len(comps); i++ {
		next := filepath.Join(cur, comps[i])
		fi, err := os.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if !create {
				return filepath.Join(append([]string{cur}, comps[i:]...)...), nil
			}
			if err := os.Mkdir(next, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", fmt.Errorf("worktree: create %s: %w", next, err)
			}
			i-- // re-examine what is there now (it may have been created concurrently)
			continue
		case err != nil:
			return "", fmt.Errorf("worktree: %s: %w", next, err)
		case fi.Mode()&os.ModeSymlink != 0:
			r, err := filepath.EvalSymlinks(next)
			if err != nil {
				return "", fmt.Errorf("%w: %s: %v", ErrInvalidPath, next, err)
			}
			if !paths.IsWithin(top, r) {
				return "", fmt.Errorf("%w: %s is a symlink to %s, outside the repository", ErrInvalidPath, next, r)
			}
			if st, err := os.Stat(r); err != nil || !st.IsDir() {
				return "", fmt.Errorf("%w: %s does not resolve to a directory", ErrInvalidPath, next)
			}
			next = r
		case !fi.IsDir():
			return "", fmt.Errorf("%w: %s is not a directory", ErrInvalidPath, next)
		}
		cur = next
	}
	final, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", fmt.Errorf("worktree: %s: %w", cur, err)
	}
	if !paths.IsWithin(top, final) {
		return "", fmt.Errorf("%w: %s resolves outside the repository", ErrInvalidPath, cur)
	}
	return filepath.Clean(final), nil
}

// within reports whether p is root or inside it, folding case where the
// default file systems do (lockKey).
func within(root, p string) bool { return paths.IsWithin(lockKey(root), lockKey(p)) }

// worktreePath joins base and a validated name and checks that the result is
// a direct child of base with nothing (not even a dangling symlink) there.
func worktreePath(base, name string) (string, error) {
	p := filepath.Join(base, name)
	if filepath.Dir(p) != base {
		return "", fmt.Errorf("%w: %s is not inside %s", ErrInvalidPath, p, base)
	}
	if _, err := os.Lstat(p); err == nil {
		return "", fmt.Errorf("%w: %s already exists on disk", ErrExists, p)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("worktree: %s: %w", p, err)
	}
	return p, nil
}

// ignoreContent is the .gitignore agy-x writes into the worktree directory.
const ignoreContent = "# Written by agy-x: worktrees in this directory are never part of the repository.\n*\n"

// ensureIgnored makes the main repository ignore base/<name>. See the package
// documentation for the strategy.
func (m *Manager) ensureIgnored(ctx context.Context, rc *repoCtx, base, name string) error {
	if !paths.IsWithin(rc.top, base) {
		return nil
	}
	gi := filepath.Join(base, ".gitignore")
	if _, err := os.Lstat(gi); errors.Is(err, fs.ErrNotExist) {
		f, err := os.OpenFile(gi, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		switch {
		case err == nil:
			_, werr := f.WriteString(ignoreContent)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return fmt.Errorf("worktree: write %s: %w", gi, werr)
			}
		case !errors.Is(err, fs.ErrExist):
			return fmt.Errorf("worktree: write %s: %w", gi, err)
		}
	} else if err != nil {
		return fmt.Errorf("worktree: %s: %w", gi, err)
	}
	relBase, err := filepath.Rel(rc.top, base)
	if err != nil {
		return fmt.Errorf("worktree: %w", err)
	}
	probe := path.Join(filepath.ToSlash(relBase), name)
	ignored, err := m.checkIgnored(ctx, rc.top, probe)
	if err != nil {
		return err
	}
	if ignored {
		return nil
	}
	pattern := "/" + filepath.ToSlash(relBase) + "/"
	if err := vcs.EnsureExcluded(rc.common, pattern); err != nil {
		return fmt.Errorf("worktree: exclude %s: %w", pattern, err)
	}
	if ignored, err = m.checkIgnored(ctx, rc.top, probe); err != nil {
		return err
	}
	if !ignored {
		return fmt.Errorf("worktree: %s is still not ignored by the repository", probe)
	}
	return nil
}

func (m *Manager) checkIgnored(ctx context.Context, top, rel string) (bool, error) {
	_, err := m.g.Run(ctx, top, "check-ignore", "-q", "--no-index", "--", rel)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	default:
		return false, fmt.Errorf("worktree: check-ignore %s: %w", rel, err)
	}
}

// cleanRelPath validates a diff path: root-relative (or absolute inside
// root), no escape, not inside .git. "" or "." select the whole tree.
func cleanRelPath(root, p string) (string, error) {
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", fmt.Errorf("%w: %q", ErrInvalidPath, p)
	}
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if filepath.IsAbs(p) {
		abs := filepath.Clean(p)
		if !paths.IsWithin(root, abs) {
			return "", fmt.Errorf("%w: %s is outside the worktree", ErrInvalidPath, p)
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrInvalidPath, p, err)
		}
		p = rel
	} else if filepath.VolumeName(p) != "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", fmt.Errorf("%w: %s is not a root-relative path", ErrInvalidPath, p)
	}
	c := path.Clean(filepath.ToSlash(p))
	if c == "." {
		return "", nil
	}
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("%w: %s escapes the worktree", ErrInvalidPath, p)
	}
	for _, comp := range strings.Split(c, "/") {
		if isDotGit(comp) {
			return "", fmt.Errorf("%w: %s is inside a .git directory", ErrInvalidPath, p)
		}
	}
	return c, nil
}
