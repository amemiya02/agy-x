package vcs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// FileStat is one changed path between two snapshots.
type FileStat struct {
	Path           string
	Added, Removed int
	Status         string // A (added) | D (deleted) | M (modified) | T (type changed)
	Binary         bool   // line counts are unavailable
}

// resolveTree maps a checkpoint/commit/tree ID to a tree OID; "" is the empty tree.
func (s *Shadow) resolveTree(ctx context.Context, id string) (string, error) {
	if id == "" {
		return emptyTreeOID, nil
	}
	if len(id) < 4 || len(id) > 40 || !isHex(id) {
		return "", fmt.Errorf("%w: invalid id %q", ErrCheckpointNotFound, id)
	}
	out, err := s.run(ctx, nil, "rev-parse", "--verify", "--quiet", id+"^{tree}")
	if err != nil {
		if isExit(err, 1) || isExit(err, 128) {
			return "", fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// resolvePair resolves from and to; to "" snapshots the current work tree
// (under the shadow lock) without creating a checkpoint.
func (s *Shadow) resolvePair(ctx context.Context, from, to string) (string, string, error) {
	a, err := s.resolveTree(ctx, from)
	if err != nil {
		return "", "", err
	}
	if to != "" {
		b, err := s.resolveTree(ctx, to)
		return a, b, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	b, _, err := s.snapshotTree(ctx)
	return a, b, err
}

var diffBaseArgs = []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames"}

// Diff returns a unified diff between two checkpoints (to "" = current
// worktree), optionally limited to workspace-relative paths.
func (s *Shadow) Diff(ctx context.Context, from, to string, paths []string) (string, error) {
	filter, err := s.normalizeFilter(paths)
	if err != nil {
		return "", err
	}
	a, b, err := s.resolvePair(ctx, from, to)
	if err != nil {
		return "", err
	}
	args := append(append([]string{}, diffBaseArgs...), "--src-prefix=a/", "--dst-prefix=b/", a, b, "--")
	args = append(args, literalPathspecs(filter)...)
	out, err := s.run(ctx, nil, args...)
	if err != nil {
		return "", fmt.Errorf("vcs: diff: %w", err)
	}
	return string(out), nil
}

// DiffStat returns per-file line counts between two checkpoints (to "" =
// current worktree), sorted by path.
func (s *Shadow) DiffStat(ctx context.Context, from, to string) ([]FileStat, error) {
	a, b, err := s.resolvePair(ctx, from, to)
	if err != nil {
		return nil, err
	}
	statusOut, err := s.run(ctx, nil, append(append([]string{}, diffBaseArgs...), "--name-status", "-z", a, b, "--")...)
	if err != nil {
		return nil, fmt.Errorf("vcs: diffstat: %w", err)
	}
	numOut, err := s.run(ctx, nil, append(append([]string{}, diffBaseArgs...), "--numstat", "-z", a, b, "--")...)
	if err != nil {
		return nil, fmt.Errorf("vcs: diffstat: %w", err)
	}
	return parseDiffStat(statusOut, numOut)
}

func parseDiffStat(statusOut, numOut []byte) ([]FileStat, error) {
	tok := splitNul(statusOut)
	if len(tok)%2 != 0 {
		return nil, fmt.Errorf("vcs: malformed name-status output")
	}
	var stats []FileStat
	index := map[string]int{}
	for i := 0; i < len(tok); i += 2 {
		st := tok[i]
		if st == "" {
			return nil, fmt.Errorf("vcs: malformed name-status output")
		}
		index[tok[i+1]] = len(stats)
		stats = append(stats, FileStat{Path: tok[i+1], Status: st[:1]})
	}
	for _, rec := range splitNul(numOut) {
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("vcs: malformed numstat record %q", rec)
		}
		i, ok := index[parts[2]]
		if !ok {
			continue
		}
		if parts[0] == "-" && parts[1] == "-" {
			stats[i].Binary = true
			continue
		}
		add, err1 := strconv.Atoi(parts[0])
		del, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("vcs: malformed numstat record %q", rec)
		}
		stats[i].Added, stats[i].Removed = add, del
	}
	return stats, nil
}
