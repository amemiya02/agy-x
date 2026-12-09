package vcs

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWorktreeAddListRemovePrune(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	repo := newUserRepo(t, g)
	head, err := g.HeadOID(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	base := canonTempDir(t)
	wtNew := filepath.Join(base, "feature wt")
	wtDetached := filepath.Join(base, "detached")
	wtExisting := filepath.Join(base, "existing")

	if err := g.WorktreeAdd(ctx, repo, wtNew, "agy/feature", ""); err != nil {
		t.Fatalf("add new branch: %v", err)
	}
	if err := g.WorktreeAdd(ctx, repo, wtDetached, "", head); err != nil {
		t.Fatalf("add detached: %v", err)
	}
	gitT(t, g, repo, "branch", "agy/existing")
	if err := g.WorktreeAdd(ctx, repo, wtExisting, "agy/existing", head); err != nil {
		t.Fatalf("add existing branch: %v", err)
	}
	if err := g.WorktreeAdd(ctx, repo, filepath.Join(base, "dup"), "agy/feature", ""); err == nil {
		t.Fatal("adding a second worktree for a checked-out branch succeeded")
	}
	if err := g.WorktreeAdd(ctx, repo, filepath.Join(base, "bad"), "-x", ""); err == nil {
		t.Fatal("option-like branch accepted")
	}

	list, err := g.WorktreeList(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 4 {
		t.Fatalf("WorktreeList = %+v", list)
	}
	byPath := map[string]WorktreeInfo{}
	for _, w := range list {
		byPath[w.Path] = w
	}
	if w := byPath[repo]; w.Branch != "main" || w.HEAD != head || w.Detached {
		t.Fatalf("main worktree = %+v", w)
	}
	if w := byPath[wtNew]; w.Branch != "agy/feature" || w.HEAD != head {
		t.Fatalf("feature worktree = %+v", w)
	}
	if w := byPath[wtDetached]; !w.Detached || w.Branch != "" || w.HEAD != head {
		t.Fatalf("detached worktree = %+v", w)
	}
	if w := byPath[wtExisting]; w.Branch != "agy/existing" {
		t.Fatalf("existing-branch worktree = %+v", w)
	}

	writeFile(t, wtNew, "dirty.txt", "x\n")
	if err := g.WorktreeRemove(ctx, repo, wtNew, false); err == nil {
		t.Fatal("removing a dirty worktree without force succeeded")
	}
	if err := g.WorktreeRemove(ctx, repo, wtNew, true); err != nil {
		t.Fatalf("force remove: %v", err)
	}
	removeT(t, base, "detached")
	if err := g.WorktreePrune(ctx, repo); err != nil {
		t.Fatal(err)
	}
	list, err = g.WorktreeList(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, w := range list {
		paths = append(paths, w.Path)
	}
	if !reflect.DeepEqual(paths, []string{repo, wtExisting}) {
		t.Fatalf("after remove+prune: %v", paths)
	}
}

func TestParseWorktreeListNewline(t *testing.T) {
	out := "worktree /r\nHEAD abc\nbranch refs/heads/main\n\nworktree /w\nHEAD def\ndetached\nlocked reason here\nprunable gitdir file points to non-existent location\n\n"
	got := parseWorktreeList(out, "\n")
	want := []WorktreeInfo{
		{Path: filepath.Clean("/r"), Branch: "main", HEAD: "abc"},
		{Path: filepath.Clean("/w"), HEAD: "def", Detached: true, Locked: true, Prunable: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestMergeBaseAndMergeTree(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	if err := g.requireVersion(ctx, 2, 38, "test"); err != nil {
		t.Skip(err)
	}
	repo := newUserRepo(t, g)
	writeFile(t, repo, "f.txt", "a\nb\nc\nd\ne\n")
	writeFile(t, repo, "g.txt", "g\n")
	gitT(t, g, repo, "add", ".")
	gitT(t, g, repo, "commit", "-q", "-m", "base")
	base := gitT(t, g, repo, "rev-parse", "HEAD")
	gitT(t, g, repo, "branch", "theirs")
	gitT(t, g, repo, "branch", "conflict")

	writeFile(t, repo, "f.txt", "A\nb\nc\nd\ne\n")
	gitT(t, g, repo, "commit", "-q", "-am", "ours")
	gitT(t, g, repo, "checkout", "-q", "theirs")
	writeFile(t, repo, "f.txt", "a\nb\nc\nd\nE\n")
	gitT(t, g, repo, "commit", "-q", "-am", "theirs")
	gitT(t, g, repo, "checkout", "-q", "conflict")
	writeFile(t, repo, "g.txt", "conflict\n")
	writeFile(t, repo, "f.txt", "X\nb\nc\nd\ne\n")
	gitT(t, g, repo, "commit", "-q", "-am", "conflicting")
	gitT(t, g, repo, "checkout", "-q", "main")
	statusBefore := gitT(t, g, repo, "status", "--porcelain=v2", "--branch")

	mb, err := g.MergeBase(ctx, repo, "main", "theirs")
	if err != nil || mb != base {
		t.Fatalf("MergeBase = %q, %v; want %s", mb, err, base)
	}

	tree, conflicts, err := g.MergeTree(ctx, repo, "", "main", "theirs")
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 0 || !isHexOID(tree) {
		t.Fatalf("clean merge: tree %q conflicts %v", tree, conflicts)
	}
	if got := gitT(t, g, repo, "cat-file", "-p", tree+":f.txt"); got != "A\nb\nc\nd\nE" {
		t.Fatalf("merged f.txt = %q", got)
	}

	tree, conflicts, err = g.MergeTree(ctx, repo, "", "main", "conflict")
	if err != nil {
		t.Fatal(err)
	}
	if !isHexOID(tree) || !reflect.DeepEqual(conflicts, []string{"f.txt"}) {
		t.Fatalf("conflict merge: tree %q conflicts %v", tree, conflicts)
	}

	if err := g.requireVersion(ctx, 2, 40, "test"); err == nil {
		tree, conflicts, err = g.MergeTree(ctx, repo, base, "main", "theirs")
		if err != nil || len(conflicts) != 0 || !isHexOID(tree) {
			t.Fatalf("explicit base merge: %q %v %v", tree, conflicts, err)
		}
	}
	if after := gitT(t, g, repo, "status", "--porcelain=v2", "--branch"); after != statusBefore {
		t.Fatalf("merge-tree touched the worktree:\n%s\n---\n%s", statusBefore, after)
	}

	orphanRepo := newUserRepo(t, g)
	gitT(t, g, orphanRepo, "checkout", "-q", "--orphan", "lonely")
	gitT(t, g, orphanRepo, "commit", "-q", "-m", "orphan")
	if _, err := g.MergeBase(ctx, orphanRepo, "main", "lonely"); !errors.Is(err, ErrNoMergeBase) {
		t.Fatalf("MergeBase unrelated err = %v", err)
	}
	if _, _, err := g.MergeTree(ctx, repo, "", "--output=/tmp/x", "main"); err == nil {
		t.Fatal("option-like revision accepted")
	}
}
