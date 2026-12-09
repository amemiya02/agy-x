package vcs

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// WorktreeInfo describes one entry of `git worktree list`.
type WorktreeInfo struct {
	Path, Branch, HEAD         string
	Detached, Locked, Prunable bool
}

func checkRevArg(what, v string) error {
	if v == "" {
		return fmt.Errorf("vcs: %s is empty", what)
	}
	if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\n\r") {
		return fmt.Errorf("vcs: invalid %s %q", what, v)
	}
	return nil
}

// WorktreeAdd creates a linked worktree of repo at path.
//
//   - branch == "": detached HEAD at base (HEAD when base is "").
//   - branch does not exist: a new branch is created at base (HEAD when "").
//   - branch exists: it is checked out; base must be "" or resolve to the
//     branch's current commit.
func (g *Git) WorktreeAdd(ctx context.Context, repo, path, branch, base string) error {
	if path == "" {
		return fmt.Errorf("vcs: worktree path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("vcs: worktree path: %w", err)
	}
	if base != "" {
		if err := checkRevArg("base", base); err != nil {
			return err
		}
	}
	args := []string{"worktree", "add"}
	switch {
	case branch == "":
		args = append(args, "--detach", "--", abs)
		if base != "" {
			args = append(args, base)
		}
	default:
		if err := checkRevArg("branch", branch); err != nil {
			return err
		}
		if _, err := g.Run(ctx, repo, "check-ref-format", "--branch", branch); err != nil {
			return fmt.Errorf("vcs: invalid branch name %q: %w", branch, err)
		}
		tip, exists, err := g.resolveCommit(ctx, repo, "refs/heads/"+branch)
		if err != nil {
			return err
		}
		if exists {
			if base != "" {
				b, ok, err := g.resolveCommit(ctx, repo, base)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("vcs: base %q does not name a commit", base)
				}
				if b != tip {
					return fmt.Errorf("vcs: branch %q already exists at %s, not at base %s", branch, tip, base)
				}
			}
			args = append(args, "--", abs, branch)
		} else {
			args = append(args, "-b", branch, "--", abs)
			if base != "" {
				args = append(args, base)
			}
		}
	}
	_, err = g.Run(ctx, repo, args...)
	return err
}

// resolveCommit resolves rev to a commit OID; ok=false when it does not exist.
func (g *Git) resolveCommit(ctx context.Context, repo, rev string) (string, bool, error) {
	out, err := g.Run(ctx, repo, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		if isExit(err, 1) {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

// WorktreeList lists the worktrees of repo (the main worktree first).
func (g *Git) WorktreeList(ctx context.Context, repo string) ([]WorktreeInfo, error) {
	v, err := g.version(ctx)
	if err != nil {
		return nil, err
	}
	nul := v.atLeast(2, 36)
	args := []string{"worktree", "list", "--porcelain"}
	if nul {
		args = append(args, "-z")
	}
	out, err := g.Run(ctx, repo, args...)
	if err != nil {
		return nil, err
	}
	sep := "\n"
	if nul {
		sep = "\x00"
	}
	return parseWorktreeList(string(out), sep), nil
}

func parseWorktreeList(out, sep string) []WorktreeInfo {
	var list []WorktreeInfo
	var cur *WorktreeInfo
	flush := func() {
		if cur != nil {
			list = append(list, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(out, sep) {
		if sep == "\n" {
			line = strings.TrimSuffix(line, "\r")
		}
		if line == "" {
			flush()
			continue
		}
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			flush()
			cur = &WorktreeInfo{Path: filepath.Clean(filepath.FromSlash(val))}
		case "HEAD":
			if cur != nil {
				cur.HEAD = val
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(val, "refs/heads/")
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "locked":
			if cur != nil {
				cur.Locked = true
			}
		case "prunable":
			if cur != nil {
				cur.Prunable = true
			}
		}
	}
	flush()
	return list
}

// WorktreeRemove removes the linked worktree at path. force discards local
// modifications and untracked files.
func (g *Git) WorktreeRemove(ctx context.Context, repo, path string, force bool) error {
	if path == "" {
		return fmt.Errorf("vcs: worktree path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", abs)
	_, err = g.Run(ctx, repo, args...)
	return err
}

// WorktreePrune drops administrative data of worktrees whose directory is gone.
func (g *Git) WorktreePrune(ctx context.Context, repo string) error {
	_, err := g.Run(ctx, repo, "worktree", "prune")
	return err
}

// MergeBase returns the best common ancestor of a and b.
func (g *Git) MergeBase(ctx context.Context, repo, a, b string) (string, error) {
	if err := checkRevArg("revision", a); err != nil {
		return "", err
	}
	if err := checkRevArg("revision", b); err != nil {
		return "", err
	}
	out, err := g.Run(ctx, repo, "merge-base", a, b)
	if err != nil {
		if isExit(err, 1) {
			return "", fmt.Errorf("%w between %s and %s", ErrNoMergeBase, a, b)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// MergeTree runs `git merge-tree --write-tree --name-only` (git ≥ 2.38) and
// returns the result tree and conflicted paths without touching any worktree.
// A non-empty base is passed as --merge-base (git ≥ 2.40). The result tree is
// written to repo's object database; on conflict it contains conflict markers.
func (g *Git) MergeTree(ctx context.Context, repo, base, ours, theirs string) (string, []string, error) {
	if err := g.requireVersion(ctx, 2, 38, "merge-tree --write-tree"); err != nil {
		return "", nil, err
	}
	if err := checkRevArg("ours", ours); err != nil {
		return "", nil, err
	}
	if err := checkRevArg("theirs", theirs); err != nil {
		return "", nil, err
	}
	args := []string{"merge-tree", "--write-tree", "--name-only", "-z"}
	if base != "" {
		if err := g.requireVersion(ctx, 2, 40, "merge-tree --merge-base"); err != nil {
			return "", nil, err
		}
		if err := checkRevArg("base", base); err != nil {
			return "", nil, err
		}
		args = append(args, "--merge-base="+base)
	}
	args = append(args, ours, theirs)
	out, err := g.Run(ctx, repo, args...)
	if err != nil && !isExit(err, 1) {
		return "", nil, err
	}
	clean := err == nil
	tree, conflicts, perr := parseMergeTree(out)
	if perr != nil {
		return "", nil, perr
	}
	if !clean && len(conflicts) == 0 {
		return "", nil, fmt.Errorf("vcs: merge-tree reported a conflict without paths: %w", err)
	}
	return tree, conflicts, nil
}

func parseMergeTree(out []byte) (string, []string, error) {
	tokens := strings.Split(string(out), "\x00")
	if len(tokens) == 0 || !isHexOID(strings.TrimSpace(tokens[0])) {
		return "", nil, fmt.Errorf("vcs: unexpected merge-tree output %q", firstLines(string(out), 2))
	}
	tree := strings.TrimSpace(tokens[0])
	var conflicts []string
	for _, t := range tokens[1:] {
		if t == "" {
			break // end of the conflicted-file section
		}
		conflicts = append(conflicts, t)
	}
	return tree, conflicts, nil
}
