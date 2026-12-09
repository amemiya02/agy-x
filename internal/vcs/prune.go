package vcs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Prune deletes checkpoints that are both beyond the newest
// keepPerConversation of their conversation and older than olderThan, and
// returns how many were deleted. Kept checkpoints keep their IDs: history is
// cut by recording the oldest kept commits in $GIT_DIR/shallow instead of
// rewriting commits. Blob anchors of deleted checkpoints and capture anchors
// older than every kept checkpoint go too; then reflogs are expired and
// `git gc` drops unreachable objects older than the grace period that
// protects captures not yet anchored.
func (s *Shadow) Prune(ctx context.Context, keepPerConversation int, olderThan time.Duration) (int, error) {
	if keepPerConversation < 0 || olderThan < 0 {
		return 0, fmt.Errorf("vcs: prune: negative retention (keep %d, olderThan %s)", keepPerConversation, olderThan)
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	// Invalidate local and cross-process tree caches before draining the
	// capture journal so concurrent pre-write captures cannot rely on a
	// checkpoint that this Prune is about to delete.
	s.clearTreeCache()
	if err := s.bumpPruneGen(); err != nil {
		return 0, err
	}
	if err := s.anchorCaptures(ctx); err != nil {
		return 0, err
	}
	all, err := s.listAll(ctx)
	if err != nil {
		return 0, err
	}
	now := s.now()
	cutoff := now.Add(-olderThan)
	byConv := map[string][]Checkpoint{}
	for _, cp := range all {
		byConv[cp.ConversationID] = append(byConv[cp.ConversationID], cp)
	}
	deleted := map[string]bool{}
	for _, list := range byConv {
		// list is newest first (listAll sorts by CreatedAt).
		for i, cp := range list {
			if i >= keepPerConversation && cp.CreatedAt.Before(cutoff) {
				deleted[cp.ID] = true
			}
		}
	}
	var kept []Checkpoint
	known := map[string]bool{}
	for _, cp := range all {
		known[cp.ID] = true
		if !deleted[cp.ID] {
			kept = append(kept, cp)
		}
	}

	refs, err := s.listRefs(ctx)
	if err != nil {
		return 0, err
	}
	var ups []refUpdate
	for ref, oid := range refs {
		switch {
		case strings.HasPrefix(ref, refCheckpoints):
			if deleted[oid] {
				ups = append(ups, refUpdate{ref: ref, oldOID: oid})
			}
		case ref == refAll:
			if deleted[oid] {
				if len(kept) > 0 {
					ups = append(ups, refUpdate{ref: ref, newOID: kept[0].ID, oldOID: oid})
				} else {
					ups = append(ups, refUpdate{ref: ref, oldOID: oid})
				}
			}
		case strings.HasPrefix(ref, refBlobsPrefix):
			id := strings.TrimPrefix(ref, refBlobsPrefix)
			if deleted[id] || !known[id] {
				ups = append(ups, refUpdate{ref: ref, oldOID: oid})
			}
		case strings.HasPrefix(ref, refCapturesPrefix):
			if s.captureExpired(strings.TrimPrefix(ref, refCapturesPrefix), kept, now) {
				ups = append(ups, refUpdate{ref: ref, oldOID: oid})
			}
		case strings.HasPrefix(ref, refArchivesPrefix):
			if archiveExpired(strings.TrimPrefix(ref, refArchivesPrefix), now, olderThan) {
				ups = append(ups, refUpdate{ref: ref, oldOID: oid})
			}
		}
	}
	if len(deleted) == 0 && len(ups) == 0 {
		return 0, nil
	}
	if err := s.writeShallow(kept, deleted); err != nil {
		return 0, err
	}
	sort.Slice(ups, func(i, j int) bool { return ups[i].ref < ups[j].ref })
	if err := s.updateRefs(ctx, ups); err != nil {
		return 0, err
	}
	if _, err := s.run(ctx, nil, "reflog", "expire", "--expire=now", "--all"); err != nil {
		return 0, fmt.Errorf("vcs: prune: %w", err)
	}
	expiry := "now"
	if s.pruneGrace > 0 {
		expiry = strconv.FormatInt(int64(s.pruneGrace/time.Second), 10) + ".seconds.ago"
	}
	if _, err := s.run(ctx, nil, "gc", "--quiet", "--prune="+expiry); err != nil {
		return 0, fmt.Errorf("vcs: prune: %w", err)
	}
	return len(deleted), nil
}

// captureExpired reports whether a capture anchor named "<unixnano>-<rand>"
// can go: it is past the grace period and older than every kept checkpoint
// (captures only matter for rewinding to a checkpoint taken before them).
func (s *Shadow) captureExpired(name string, kept []Checkpoint, now time.Time) bool {
	ts, _, _ := strings.Cut(name, "-")
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	at := time.Unix(0, n)
	if !at.Before(now.Add(-s.pruneGrace)) {
		return false
	}
	for _, cp := range kept {
		if !at.Before(cp.CreatedAt) {
			return false
		}
	}
	return true
}

func (s *Shadow) listRefs(ctx context.Context) (map[string]string, error) {
	out, err := s.run(ctx, nil, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/agy-x")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		ref, oid, ok := strings.Cut(line, "\x00")
		if ok {
			refs[ref] = oid
		}
	}
	return refs, nil
}

// writeShallow records kept commits whose parent is being deleted (plus the
// existing boundary commits that survive) as shallow, so the deleted
// history becomes unreachable without changing any kept commit ID.
func (s *Shadow) writeShallow(kept []Checkpoint, deleted map[string]bool) error {
	p := filepath.Join(s.gitDir, "shallow")
	set := map[string]bool{}
	data, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("vcs: prune: %w", err)
	}
	keptSet := map[string]bool{}
	for _, cp := range kept {
		keptSet[cp.ID] = true
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); isHexOID(line) && keptSet[line] {
			set[line] = true
		}
	}
	for _, cp := range kept {
		if cp.Parent != "" && deleted[cp.Parent] {
			set[cp.ID] = true
		}
	}
	if len(set) == 0 {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("vcs: prune: %w", err)
		}
		return nil
	}
	list := make([]string, 0, len(set))
	for id := range set {
		list = append(list, id)
	}
	sort.Strings(list)
	return writeSmallFileAtomic(p, []byte(strings.Join(list, "\n")+"\n"), 0o644)
}
