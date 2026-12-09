package vcs

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Toplevel returns the root of the work tree containing dir.
func (g *Git) Toplevel(ctx context.Context, dir string) (string, error) {
	out, err := g.Run(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		if notRepoErr(err) {
			return "", fmt.Errorf("%w: %s: %v", ErrNotRepository, dir, err)
		}
		return "", err
	}
	top := strings.TrimRight(string(out), "\r\n")
	if top == "" {
		return "", fmt.Errorf("%w: %s has no work tree", ErrNotRepository, dir)
	}
	return filepath.Clean(filepath.FromSlash(top)), nil
}

// HeadOID returns the commit HEAD points at; ErrNoCommits on an unborn branch.
func (g *Git) HeadOID(ctx context.Context, dir string) (string, error) {
	out, err := g.Run(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if notRepoErr(err) {
			return "", fmt.Errorf("%w: %s: %v", ErrNotRepository, dir, err)
		}
		if isExit(err, 1) {
			return "", ErrNoCommits
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CurrentBranch returns the short branch name HEAD points at ("" when
// detached). An unborn branch still reports its name.
func (g *Git) CurrentBranch(ctx context.Context, dir string) (string, error) {
	out, err := g.Run(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		if notRepoErr(err) {
			return "", fmt.Errorf("%w: %s: %v", ErrNotRepository, dir, err)
		}
		if isExit(err, 1) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ChangedFiles: tracked changes vs HEAD (staged+unstaged) + untracked non-ignored, repo-relative, sorted.
// Both sides of a rename are reported.
func (g *Git) ChangedFiles(ctx context.Context, dir string) ([]string, error) {
	out, err := g.Run(ctx, dir, "-c", "core.quotepath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		if notRepoErr(err) {
			return nil, fmt.Errorf("%w: %s: %v", ErrNotRepository, dir, err)
		}
		return nil, err
	}
	return parseStatusZ(out)
}

func parseStatusZ(out []byte) ([]string, error) {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for len(out) > 0 {
		i := bytes.IndexByte(out, 0)
		if i < 0 {
			return nil, fmt.Errorf("vcs: malformed status output")
		}
		rec := out[:i]
		out = out[i+1:]
		if len(rec) < 4 || rec[2] != ' ' {
			return nil, fmt.Errorf("vcs: malformed status record %q", rec)
		}
		x, y := rec[0], rec[1]
		add(string(rec[3:]))
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			j := bytes.IndexByte(out, 0)
			if j < 0 {
				return nil, fmt.Errorf("vcs: malformed rename record")
			}
			orig := string(out[:j])
			out = out[j+1:]
			if x == 'R' || y == 'R' {
				add(orig)
			}
		}
	}
	sort.Strings(paths)
	return paths, nil
}

var excludeMu sync.Mutex

// EnsureExcluded appends pattern to <gitDir>/info/exclude unless a line with
// exactly that pattern is already present. Pass the common git dir so linked
// worktrees share the rule.
func EnsureExcluded(gitDir string, pattern string) error {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || strings.ContainsAny(pattern, "\r\n") {
		return fmt.Errorf("vcs: invalid exclude pattern %q", pattern)
	}
	excludeMu.Lock()
	defer excludeMu.Unlock()
	info := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		return fmt.Errorf("vcs: exclude: %w", err)
	}
	p := filepath.Join(info, "exclude")
	data, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("vcs: exclude: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}
	add := pattern + "\n"
	if len(data) > 0 && data[len(data)-1] != '\n' {
		add = "\n" + add
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("vcs: exclude: %w", err)
	}
	if _, err := f.WriteString(add); err != nil {
		f.Close()
		return fmt.Errorf("vcs: exclude: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("vcs: exclude: %w", err)
	}
	return nil
}

// CommonGitDir returns the absolute common git directory of the repository
// containing dir ("" when dir is not inside a usable repository). For a
// linked worktree this is the main repository's .git, where info/exclude lives.
func (g *Git) CommonGitDir(ctx context.Context, dir string) (string, error) {
	out, err := g.Run(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		if notRepoErr(err) {
			return "", nil
		}
		return "", err
	}
	p := strings.TrimRight(string(out), "\r\n")
	if p == "" {
		return "", nil
	}
	p = filepath.FromSlash(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p), nil
}
