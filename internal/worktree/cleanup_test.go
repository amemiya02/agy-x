package worktree

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCleanupRefusesUnmergedWithoutForce(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("un", "")
	e.write(w.Path, "work.txt", "uncommitted\n")
	err := e.m.Cleanup(ctx, e.repo, "un", false)
	wantErr(t, err, ErrUnmerged)
	if !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("error = %v", err)
	}
	e.git(w.Path, "add", "-A")
	e.git(w.Path, "commit", "-q", "-m", "committed but unmerged")
	err = e.m.Cleanup(ctx, e.repo, "un", false)
	wantErr(t, err, ErrUnmerged)
	if _, err := os.Lstat(w.Path); err != nil {
		t.Fatal("refused cleanup removed the directory")
	}

	if err := e.m.Cleanup(ctx, e.repo, "un", true); err != nil {
		t.Fatalf("forced cleanup: %v", err)
	}
	if _, err := os.Lstat(w.Path); err == nil {
		t.Fatal("directory still exists")
	}
	if out := e.git(e.repo, "branch", "--list", "agy-x/un"); out != "" {
		t.Fatalf("branch still exists: %q", out)
	}
	if out := e.git(e.repo, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Fatalf("worktree entry left:\n%s", out)
	}
	_, err = e.m.Get(ctx, e.repo, "un")
	wantErr(t, err, ErrNotFound)
	err = e.m.Cleanup(ctx, e.repo, "un", true)
	wantErr(t, err, ErrNotFound)
	if st := e.git(e.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Fatalf("main status = %q", st)
	}
}

func TestCleanupMergedAndMissing(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	// Merged with a merge commit: the branch is an ancestor of main.
	m1 := e.create("m1", "")
	e.write(m1.Path, "m1.txt", "1\n")
	if _, err := e.m.Merge(ctx, e.repo, "m1", MergeOpts{SkipVerify: true}); err != nil {
		t.Fatal(err)
	}
	// Squash-merged: not an ancestor, recognised through the record.
	m2 := e.create("m2", "")
	e.write(m2.Path, "m2.txt", "2\n")
	if _, err := e.m.Merge(ctx, e.repo, "m2", MergeOpts{SkipVerify: true, Strategy: StrategySquash}); err != nil {
		t.Fatal(err)
	}
	// Squash-merged, then more work committed directly (bypassing agy-x).
	m3 := e.create("m3", "")
	e.write(m3.Path, "m3.txt", "3\n")
	if _, err := e.m.Merge(ctx, e.repo, "m3", MergeOpts{SkipVerify: true, Strategy: StrategySquash}); err != nil {
		t.Fatal(err)
	}
	e.write(m3.Path, "m3-more.txt", "more\n")
	e.git(m3.Path, "add", "-A")
	e.git(m3.Path, "commit", "-q", "-m", "after the merge")
	// Active, never merged.
	act := e.create("act", "")
	e.write(act.Path, "act.txt", "a\n")

	removed, err := e.m.CleanupMerged(ctx, e.repo)
	wantErr(t, err, ErrUnmerged) // m3 is kept and reported
	if !reflect.DeepEqual(removed, []string{"m1", "m2"}) {
		t.Fatalf("CleanupMerged removed %v", removed)
	}
	list, lerr := e.m.List(ctx, e.repo)
	if lerr != nil {
		t.Fatal(lerr)
	}
	var names []string
	for _, w := range list {
		names = append(names, w.Name)
	}
	if !reflect.DeepEqual(names, []string{"m3", "act"}) {
		t.Fatalf("left = %v", names)
	}
	for _, p := range []string{m1.Path, m2.Path} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s still exists", p)
		}
	}
	if out := e.git(e.repo, "for-each-ref", "--format=%(refname:short)", "refs/heads/agy-x/"); out != "agy-x/act\nagy-x/m3" {
		t.Fatalf("branches = %q", out)
	}

	// A worktree whose directory vanished can still be cleaned up; its branch
	// has no commits of its own, so nothing is lost and force is not needed.
	if err := os.RemoveAll(act.Path); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Cleanup(ctx, e.repo, "act", false); err != nil {
		t.Fatalf("cleanup of a vanished worktree: %v", err)
	}
	if out := e.git(e.repo, "worktree", "list", "--porcelain"); strings.Contains(out, "act") {
		t.Fatalf("stale worktree entry left:\n%s", out)
	}
}

func TestOrphans(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	live := e.create("live", "")
	// An empty directory with no record.
	stray := filepath.Join(e.repo, ".agy-x", "worktrees", "stray")
	if err := os.MkdirAll(stray, 0o755); err != nil {
		t.Fatal(err)
	}
	// A branch with the prefix and no record.
	e.git(e.repo, "branch", "agy-x/ghost")
	// A git worktree whose directory was deleted (prunable), created behind
	// agy-x's back inside the worktree directory.
	gone := filepath.Join(e.repo, ".agy-x", "worktrees", "gone")
	e.git(e.repo, "worktree", "add", "-q", "-b", "agy-x/gone", gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	// A removed record whose branch reappeared.
	e.create("old", "")
	if err := e.m.Cleanup(ctx, e.repo, "old", true); err != nil {
		t.Fatal(err)
	}
	e.git(e.repo, "branch", "agy-x/old")
	// Unrelated branches are not reported.
	e.git(e.repo, "branch", "feature/x")

	listBefore := e.git(e.repo, "worktree", "list", "--porcelain")
	got, err := e.m.Orphans(ctx, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"branch without a live worktree record: agy-x/ghost",
		"branch without a live worktree record: agy-x/gone",
		"branch without a live worktree record: agy-x/old",
		"directory without a live worktree record: " + stray,
		"prunable git worktree entry (directory gone): " + gone,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Orphans =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range got {
		if strings.Contains(s, live.Path) || strings.Contains(s, "agy-x/live") {
			t.Fatalf("live worktree reported: %s", s)
		}
	}
	if e.git(e.repo, "worktree", "list", "--porcelain") != listBefore {
		t.Fatal("Orphans changed the worktree list")
	}
	if _, err := os.Lstat(stray); err != nil {
		t.Fatal("Orphans removed a directory")
	}
}

// CleanupForcedAt removes nothing once the branch has moved past the tip
// the caller saved.
func TestCleanupForcedAtRefusesMovedTip(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("mv", "")
	saved := e.git(e.repo, "rev-parse", "refs/heads/"+w.Branch)
	e.write(w.Path, "late.txt", "committed after the save\n")
	e.git(w.Path, "add", "-A")
	e.git(w.Path, "commit", "-q", "-m", "late commit")
	err := e.m.CleanupForcedAt(ctx, e.repo, "mv", saved)
	wantErr(t, err, ErrTipMoved)
	if _, err := os.Lstat(filepath.Join(w.Path, "late.txt")); err != nil {
		t.Fatalf("refused cleanup touched the worktree: %v", err)
	}
	if got := e.get("mv").Branch; got != w.Branch {
		t.Fatalf("record changed: %q", got)
	}
	wantErr(t, e.m.CleanupForcedAt(ctx, e.repo, "mv", ""), ErrTipMoved)
	now := e.git(e.repo, "rev-parse", "refs/heads/"+w.Branch)
	if err := e.m.CleanupForcedAt(ctx, e.repo, "mv", now); err != nil {
		t.Fatalf("cleanup at the current tip: %v", err)
	}
	if _, err := os.Lstat(w.Path); err == nil {
		t.Fatal("directory still exists")
	}
}
