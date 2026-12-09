package vcs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// archivedDir builds a worktree-like directory under the workspace's agy-x
// state: a .git pointer, ignored and untracked files, an executable, a
// symlink and nested directories.
func archivedDir(t *testing.T, ws string) string {
	t.Helper()
	dir := filepath.Join(ws, ".agy-x", "worktrees", "feat")
	writeFile(t, dir, ".git", "gitdir: "+filepath.Join(ws, ".git", "worktrees", "feat")+"\n")
	writeFile(t, dir, ".gitignore", "*.log\nbuild/\n")
	writeFile(t, dir, "a.txt", "alpha\n")
	writeFile(t, dir, "debug.log", "ignored but precious\n")
	writeFile(t, dir, "build/out.bin", "\x00\x01\x02binary\xff")
	writeFile(t, dir, "deep/nested/dir/file.go", "package dir\n")
	writeFileMode(t, dir, "run.sh", "#!/bin/sh\necho hi\n", 0o755)
	if runtime.GOOS != "windows" {
		symlinkT(t, "a.txt", dir, "link")
	}
	return dir
}

func TestArchiveDirRoundTrip(t *testing.T) {
	g := testGit(t)
	ws := newUserRepo(t, g)
	s := openShadowT(t, g, ws)
	ctx := testCtx(t)
	dir := archivedDir(t, ws)
	want := treeState(t, dir)

	a, err := s.ArchiveDir(ctx, dir, ArchiveOpts{Label: "feat before removal", ConversationID: "c1", Meta: map[string]string{"branch": "agy-x/feat"}})
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := 7
	if runtime.GOOS == "windows" {
		wantFiles = 6
	}
	if a.Files != wantFiles || a.Source != dir || a.Meta["branch"] != "agy-x/feat" || a.ConversationID != "c1" {
		t.Fatalf("archive: %+v", a)
	}
	// Archives are not checkpoints and never appear in the checkpoint list.
	if cps, err := s.List(ctx, "", 0); err != nil || len(cps) != 0 {
		t.Fatalf("checkpoints after archive: %v %v", cps, err)
	}
	got, err := s.GetArchive(ctx, a.ID[:10])
	if err != nil || got.ID != a.ID || got.Tree != a.Tree || !got.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("GetArchive: %+v %v", got, err)
	}
	list, err := s.ListArchives(ctx)
	if err != nil || len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("ListArchives: %+v %v", list, err)
	}

	// Delete the directory, as a forced worktree removal does, and restore
	// it into a fresh location.
	removeT(t, ws, ".agy-x/worktrees/feat")
	dest := filepath.Join(canonTempDir(t), "restored")
	n, err := s.RestoreArchive(ctx, a.ID, dest, false)
	if err != nil || n != wantFiles {
		t.Fatalf("restore: %d %v", n, err)
	}
	delete(want, ".git")
	assertSameState(t, want, treeState(t, dest))

	// A non-empty destination is refused unless exact.
	if _, err := s.RestoreArchive(ctx, a.ID, dest, false); err == nil {
		t.Fatal("restore into a non-empty directory without exact")
	}
	// exact replaces the contents of a linked worktree only: extra files
	// go, changed files are reset, the destination's own .git pointer stays.
	writeFile(t, dest, "extra/new.txt", "not in the archive\n")
	writeFile(t, dest, "a.txt", "changed\n")
	if _, err := s.RestoreArchive(ctx, a.ID, dest, true); err == nil {
		t.Fatal("exact restore into a directory that is no linked worktree")
	}
	if readFile(t, dest, "extra/new.txt") != "not in the archive\n" {
		t.Fatal("refused exact restore deleted files")
	}
	if err := os.Mkdir(filepath.Join(dest, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreArchive(ctx, a.ID, dest, true); err == nil {
		t.Fatal("exact restore into a main checkout (.git directory)")
	}
	removeT(t, dest, ".git")
	writeFile(t, dest, ".git", "gitdir: elsewhere\n")
	if _, err := s.RestoreArchive(ctx, a.ID, dest, true); err != nil {
		t.Fatal(err)
	}
	gotState := treeState(t, dest)
	assertSameState(t, want, gotState)
	if readFile(t, dest, ".git") != "gitdir: elsewhere\n" {
		t.Fatal("exact restore touched the destination's .git")
	}
	if exists(dest, "extra") {
		t.Fatal("exact restore left an emptied directory behind")
	}
	if _, err := s.GetArchive(ctx, "0000000"); !errors.Is(err, ErrNotArchive) {
		t.Fatalf("unknown archive: %v", err)
	}
	// Archiving the same content again (same second or not) succeeds.
	removeT(t, dest, ".git")
	for range 2 {
		if _, err := s.ArchiveDir(ctx, dest, ArchiveOpts{Label: "again"}); err != nil {
			t.Fatalf("repeat archive: %v", err)
		}
	}
}

func TestArchiveDirRefusals(t *testing.T) {
	g := testGit(t)
	ws := newUserRepo(t, g)
	s := openShadowT(t, g, ws)
	ctx := testCtx(t)

	if _, err := s.ArchiveDir(ctx, ws, ArchiveOpts{}); err == nil {
		t.Fatal("archived the workspace root")
	}
	if _, err := s.ArchiveDir(ctx, filepath.Dir(ws), ArchiveOpts{}); err == nil {
		t.Fatal("archived a directory containing the workspace")
	}
	if _, err := s.ArchiveDir(ctx, filepath.Join(ws, ".agy-x", "shadow"), ArchiveOpts{}); err == nil {
		t.Fatal("archived the shadow itself")
	}

	nested := filepath.Join(canonTempDir(t), "nested")
	writeFile(t, nested, "top.txt", "x")
	gitT(t, g, filepath.Join(nested), "init", "-q", "inner")
	writeFile(t, nested, "inner/file.txt", "inner work")
	if _, err := s.ArchiveDir(ctx, nested, ArchiveOpts{}); !errors.Is(err, ErrUnarchivable) {
		t.Fatalf("nested repository: %v", err)
	}

	big := filepath.Join(canonTempDir(t), "big")
	for _, n := range []string{"1", "2", "3"} {
		writeFile(t, big, n+".txt", n)
	}
	s.maxCaptureFiles = 2
	if _, err := s.ArchiveDir(ctx, big, ArchiveOpts{}); !errors.Is(err, ErrCaptureLimit) {
		t.Fatalf("over the capture limit: %v", err)
	}
	if list, _ := s.ListArchives(ctx); len(list) != 0 {
		t.Fatalf("a refused archive was stored: %+v", list)
	}
}

func TestPruneExpiresArchives(t *testing.T) {
	g := testGit(t)
	ws := newUserRepo(t, g)
	s := openShadowT(t, g, ws)
	s.pruneGrace = 0
	ctx := testCtx(t)
	real := time.Now()

	old := filepath.Join(canonTempDir(t), "old")
	writeFile(t, old, "old.txt", "old")
	s.now = func() time.Time { return real.Add(-ArchiveRetention - 24*time.Hour) }
	oldA, err := s.ArchiveDir(ctx, old, ArchiveOpts{Label: "old"})
	if err != nil {
		t.Fatal(err)
	}
	recent := filepath.Join(canonTempDir(t), "recent")
	writeFile(t, recent, "recent.txt", "recent")
	s.now = func() time.Time { return real.Add(-20 * 24 * time.Hour) }
	newA, err := s.ArchiveDir(ctx, recent, ArchiveOpts{Label: "recent"})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return real }
	// The prune age is shorter than ArchiveRetention: the 20-day-old archive
	// is kept, the 31-day-old one goes.
	if _, err := s.Prune(ctx, 200, 14*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListArchives(ctx)
	if err != nil || len(list) != 1 || list[0].ID != newA.ID {
		t.Fatalf("after prune: %+v %v", list, err)
	}
	if _, err := s.GetArchive(ctx, oldA.ID); !errors.Is(err, ErrNotArchive) {
		t.Fatalf("expired archive still readable: %v", err)
	}
	if out, err := s.run(ctx, nil, "cat-file", "-e", oldA.Tree); err == nil {
		t.Fatalf("expired archive tree not collected: %s", out)
	}
	if _, err := s.RestoreArchive(ctx, newA.ID, filepath.Join(canonTempDir(t), "r"), false); err != nil {
		t.Fatalf("kept archive no longer restorable: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal(err)
	}
}
