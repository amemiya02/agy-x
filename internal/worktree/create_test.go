package worktree

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCreateGetList(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	base := e.head(e.repo)
	w := e.create("one", "add a feature")
	if w.Name != "one" || w.Branch != "agy-x/one" || w.BaseRef != "main" || w.BaseOID != base ||
		w.Status != StatusActive || w.Task != "add a feature" || w.Conversation != "conv-one" {
		t.Fatalf("Create = %+v", w)
	}
	if want := filepath.Join(e.repo, ".agy-x", "worktrees", "one"); w.Path != want {
		t.Fatalf("Path = %s, want %s", w.Path, want)
	}
	if w.Ahead != 0 || w.Behind != 0 || len(w.Dirty) != 0 || w.LastVerify != nil || w.CreatedAt.IsZero() {
		t.Fatalf("fresh worktree state = %+v", w)
	}
	if got := e.git(w.Path, "symbolic-ref", "--short", "HEAD"); got != "agy-x/one" {
		t.Fatalf("worktree HEAD = %s", got)
	}
	// The main worktree does not see the worktrees directory.
	if st := e.git(e.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Fatalf("main status = %q, want clean", st)
	}
	if got := e.read(e.repo, ".agy-x/worktrees/.gitignore"); !strings.Contains(got, "\n*\n") {
		t.Fatalf(".gitignore = %q", got)
	}

	// Dirty, Ahead and Behind.
	e.write(w.Path, "new.txt", "x\n")
	e.write(w.Path, "a.txt", "changed\n")
	if got := e.get("one").Dirty; !reflect.DeepEqual(got, []string{"a.txt", "new.txt"}) {
		t.Fatalf("Dirty = %v", got)
	}
	e.git(w.Path, "add", "-A")
	e.git(w.Path, "commit", "-q", "-m", "wt commit")
	e.write(e.repo, "main.txt", "m\n")
	e.git(e.repo, "add", "main.txt")
	e.git(e.repo, "commit", "-q", "-m", "main 1")
	e.write(e.repo, "main2.txt", "m\n")
	e.git(e.repo, "add", "main2.txt")
	e.git(e.repo, "commit", "-q", "-m", "main 2")
	got := e.get("one")
	if got.Ahead != 1 || got.Behind != 2 || len(got.Dirty) != 0 {
		t.Fatalf("Ahead/Behind/Dirty = %d/%d/%v", got.Ahead, got.Behind, got.Dirty)
	}

	e.create("two", "")
	list, err := e.m.List(ctx, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "one" || list[1].Name != "two" {
		t.Fatalf("List = %+v", list)
	}

	// A vanished directory is reported as missing, without failing.
	if err := os.RemoveAll(list[1].Path); err != nil {
		t.Fatal(err)
	}
	if got := e.get("two"); got.Status != StatusMissing {
		t.Fatalf("status of vanished worktree = %s", got.Status)
	}
	list, err = e.m.List(ctx, e.repo)
	if err != nil || len(list) != 2 || list[1].Status != StatusMissing || list[0].Status != StatusActive {
		t.Fatalf("List after vanish = %+v, %v", list, err)
	}

	// Removed records are not listed.
	if err := e.m.Cleanup(ctx, e.repo, "two", true); err != nil {
		t.Fatal(err)
	}
	list, err = e.m.List(ctx, e.repo)
	if err != nil || len(list) != 1 || list[0].Name != "one" {
		t.Fatalf("List after cleanup = %+v, %v", list, err)
	}
	_, err = e.m.Get(ctx, e.repo, "two")
	wantErr(t, err, ErrNotFound)
	_, err = e.m.Get(ctx, e.repo, "nope")
	wantErr(t, err, ErrNotFound)
}

func TestCreateBase(t *testing.T) {
	e := newEnv(t)
	first := e.head(e.repo)
	e.git(e.repo, "tag", "v1")
	e.write(e.repo, "b.txt", "b\n")
	e.git(e.repo, "add", "b.txt")
	e.git(e.repo, "commit", "-q", "-m", "second")

	w, err := e.m.Create(testCtx(t), e.cfg, e.repo, "from-tag", "v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if w.BaseRef != "v1" || w.BaseOID != first || e.head(w.Path) != first {
		t.Fatalf("tag base: %+v", w)
	}
	_, err = e.m.Create(testCtx(t), e.cfg, e.repo, "bad-base", "no-such-ref", "", "")
	wantErr(t, err, ErrNotFound)
	_, err = e.m.Create(testCtx(t), e.cfg, e.repo, "opt-base", "--orphan", "", "")
	wantErr(t, err, ErrInvalidName)

	// Detached target: the base is HEAD.
	e.git(e.repo, "checkout", "-q", "--detach", "HEAD~1")
	w = e.create("detached", "")
	if w.BaseRef != "HEAD" || w.BaseOID != first {
		t.Fatalf("detached base: %+v", w)
	}
}

func TestCreateMaxActiveAndDuplicates(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	e.cfg.Worktree.MaxActive = 2
	e.create("a1", "")
	e.create("a2", "")
	_, err := e.m.Create(ctx, e.cfg, e.repo, "a3", "", "", "")
	wantErr(t, err, ErrLimit)
	if _, err := os.Lstat(filepath.Join(e.repo, ".agy-x", "worktrees", "a3")); err == nil {
		t.Fatal("refused Create left a directory")
	}

	// Duplicate name.
	e.cfg.Worktree.MaxActive = 10
	_, err = e.m.Create(ctx, e.cfg, e.repo, "a1", "", "", "")
	wantErr(t, err, ErrExists)

	// Existing branch.
	e.git(e.repo, "branch", "agy-x/taken")
	_, err = e.m.Create(ctx, e.cfg, e.repo, "taken", "", "", "")
	wantErr(t, err, ErrExists)
	_, err = e.m.Get(ctx, e.repo, "taken")
	wantErr(t, err, ErrNotFound)

	// Existing directory.
	if err := os.MkdirAll(filepath.Join(e.repo, ".agy-x", "worktrees", "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = e.m.Create(ctx, e.cfg, e.repo, "occupied", "", "", "")
	wantErr(t, err, ErrExists)

	// Merged worktrees do not count; a removed record can be recreated.
	e.cfg.Worktree.MaxActive = 2
	if _, err := e.m.Merge(ctx, e.repo, "a1", MergeOpts{SkipVerify: true}); err != nil {
		t.Fatal(err) // nothing to merge: recorded as merged
	}
	if got := e.get("a1").Status; got != StatusMerged {
		t.Fatalf("status = %s", got)
	}
	e.create("a3", "")
	if err := e.m.Cleanup(ctx, e.repo, "a3", true); err != nil {
		t.Fatal(err)
	}
	w := e.create("a3", "second life")
	if w.Task != "second life" || w.Status != StatusActive {
		t.Fatalf("recreated = %+v", w)
	}
}

func TestCreateRollback(t *testing.T) {
	skipOnWindows(t, "uses a POSIX shell hook")
	e := newEnv(t)
	ctx := testCtx(t)
	e.create("old", "")
	if err := e.m.Cleanup(ctx, e.repo, "old", true); err != nil {
		t.Fatal(err)
	}
	hooks := canonTemp(t)
	marker := filepath.Join(canonTemp(t), "marker")
	writeHook(t, hooks, "post-checkout", marker, 1)
	e.git(e.repo, "config", "core.hooksPath", hooks)

	for _, name := range []string{"fresh", "old"} {
		_, err := e.m.Create(ctx, e.cfg, e.repo, name, "", "", "")
		if err == nil {
			t.Fatalf("Create %s succeeded despite a failing post-checkout hook", name)
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf("the failing hook did not run: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(e.repo, ".agy-x", "worktrees", name)); err == nil {
			t.Fatalf("stray directory for %s", name)
		}
		if out := e.git(e.repo, "branch", "--list", "agy-x/"+name); out != "" {
			t.Fatalf("stray branch %q", out)
		}
		if out := e.git(e.repo, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
			t.Fatalf("stray worktree entry:\n%s", out)
		}
		_, err = e.m.Get(ctx, e.repo, name)
		wantErr(t, err, ErrNotFound)
	}
	var n int
	if err := e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM worktrees WHERE name='fresh'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale record for fresh: %d %v", n, err)
	}
	var status string
	if err := e.st.DB().QueryRowContext(ctx, `SELECT status FROM worktrees WHERE name='old'`).Scan(&status); err != nil || status != StatusRemoved {
		t.Fatalf("replaced removed record not restored: %q %v", status, err)
	}
}

func TestCreateCancelled(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.m.Create(ctx, e.cfg, e.repo, "c", "", "", ""); err == nil {
		t.Fatal("Create with a cancelled context succeeded")
	}
	if _, err := e.m.Get(testCtx(t), e.repo, "c"); err == nil {
		t.Fatal("record left behind")
	}
}

func TestCreateExistingIgnoreFile(t *testing.T) {
	e := newEnv(t)
	// A user-tracked .gitignore in the worktree dir that does not ignore it.
	e.write(e.repo, "wts/.gitignore", "*.log\n")
	e.git(e.repo, "add", "wts/.gitignore")
	e.git(e.repo, "commit", "-q", "-m", "ignore logs")
	e.cfg.Worktree.Dir = "wts"
	e.create("x", "")
	if got := e.read(e.repo, "wts/.gitignore"); got != "*.log\n" {
		t.Fatalf("tracked .gitignore modified: %q", got)
	}
	if st := e.git(e.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Fatalf("main status = %q", st)
	}
	exclude := e.read(e.repo, ".git/info/exclude")
	if !strings.Contains(exclude, "/wts/") {
		t.Fatalf("info/exclude = %q", exclude)
	}
}

// TestUndoRecordOnlyTouchesItsOwnRow checks the guard that lets Create undo a
// record write whose outcome is unknown: only the row that write produced is
// deleted or restored.
func TestUndoRecordOnlyTouchesItsOwnRow(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	e.create("own", "")
	rc, err := e.m.repo(ctx, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.m.load(ctx, rc.ws, "own")
	if err != nil {
		t.Fatal(err)
	}
	other := r
	other.created++
	if err := e.m.undoRecord(ctx, &other, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Get(ctx, e.repo, "own"); err != nil {
		t.Fatalf("undoing another write removed the record: %v", err)
	}

	prev := r
	prev.status, prev.task, prev.created = StatusRemoved, "earlier", r.created-1
	if err := e.m.undoRecord(ctx, &r, &prev); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Get(ctx, e.repo, "own"); err == nil {
		t.Fatal("the record is still live after undo")
	}
	all, err := e.m.loadAll(ctx, rc.ws)
	if err != nil || len(all) != 1 || all[0].status != StatusRemoved || all[0].task != "earlier" {
		t.Fatalf("after restoring the predecessor: %+v, %v", all, err)
	}
	// The restored row is not the one r wrote, so undoing r again is a no-op.
	if err := e.m.undoRecord(ctx, &r, nil); err != nil {
		t.Fatal(err)
	}
	if all, _ := e.m.loadAll(ctx, rc.ws); len(all) != 1 {
		t.Fatalf("a second undo changed the store: %+v", all)
	}
	if err := e.m.undoRecord(ctx, &prev, nil); err != nil {
		t.Fatal(err)
	}
	if all, _ := e.m.loadAll(ctx, rc.ws); len(all) != 0 {
		t.Fatalf("the matching undo did not delete the row: %+v", all)
	}
}

// TestRollbackLeavesForeignDirectories checks which directories a failed
// Create may delete.
func TestRollbackLeavesForeignDirectories(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("real", "")
	rc, err := e.m.repo(ctx, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if why := e.m.notCreatedByGit(rc, w.Path); why != "" {
		t.Fatalf("a real worktree is not recognised: %s", why)
	}
	empty := filepath.Join(canonTemp(t), "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if why := e.m.notCreatedByGit(rc, empty); why != "" {
		t.Fatalf("an empty directory is not removable: %s", why)
	}
	foreign := canonTemp(t)
	e.write(foreign, "keep.txt", "keep\n")
	if e.m.notCreatedByGit(rc, foreign) == "" {
		t.Fatal("a directory without a worktree link would be deleted")
	}
	e.write(foreign, ".git", "gitdir: "+filepath.Join(canonTemp(t), ".git", "worktrees", "x")+"\n")
	if e.m.notCreatedByGit(rc, foreign) == "" {
		t.Fatal("a worktree of another repository would be deleted")
	}
}
