package worktree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hostileGlobal installs a global git configuration (via HOME) that runs a
// recording hook for every commit and merge, forbids identity guessing and
// demands signing with a missing gpg.
func hostileGlobal(t *testing.T, e *tenv) string {
	t.Helper()
	hooks := canonTemp(t)
	marker := filepath.Join(canonTemp(t), "hooks-ran")
	for _, h := range []string{"pre-commit", "prepare-commit-msg", "commit-msg", "post-commit", "pre-merge-commit", "post-merge", "post-rewrite"} {
		writeHook(t, hooks, h, marker, 1)
	}
	cfg := "[core]\n\thooksPath = " + filepath.ToSlash(hooks) + "\n" +
		"[user]\n\tuseConfigOnly = true\n" +
		"[commit]\n\tgpgSign = true\n" +
		"[gpg]\n\tprogram = " + filepath.ToSlash(filepath.Join(hooks, "no-such-gpg")) + "\n"
	if err := os.WriteFile(filepath.Join(e.home, ".gitconfig"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestAutoCommitHostileHooksAndIdentity(t *testing.T) {
	skipOnWindows(t, "uses POSIX shell hooks")
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("hooks", "implement the thing")
	marker := hostileGlobal(t, e)

	// Sanity: the hostile configuration is in effect for ordinary commits.
	scratch := canonTemp(t)
	e.git(scratch, "init", "-q")
	if _, err := e.g.Run(ctx, scratch, "-c", "user.name=x", "-c", "user.email=y@z", "commit", "--allow-empty", "-m", "x"); err == nil {
		t.Fatal("ordinary commit succeeded under the hostile configuration")
	}
	if _, err := os.Lstat(marker); err != nil {
		t.Fatalf("hostile pre-commit hook did not run for an ordinary commit: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	before := e.head(w.Path)
	e.write(w.Path, "a.txt", "modified\n")
	if err := os.Remove(filepath.Join(w.Path, "other.txt")); err != nil {
		t.Fatal(err)
	}
	e.write(w.Path, "deep/new dir/file.txt", "untracked\n")
	if got := e.get("hooks").Dirty; strings.Join(got, ",") != "a.txt,deep/new dir/file.txt,other.txt" {
		t.Fatalf("Dirty = %v", got)
	}
	if _, err := e.m.Diff(ctx, e.repo, "hooks", true, ""); err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Fatalf("a hook ran during the automatic commit: %s", e.read(filepath.Dir(marker), "hooks-ran"))
	}
	after := e.head(w.Path)
	if after == before {
		t.Fatal("nothing was committed")
	}
	if got := e.git(w.Path, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%s|%G?"); got != "agy-x <agy-x@localhost>|agy-x <agy-x@localhost>|agy-x: implement the thing|N" {
		t.Fatalf("commit = %q", got)
	}
	if got := e.git(w.Path, "show", "--name-status", "--format=", "HEAD"); got != "M\ta.txt\nA\tdeep/new dir/file.txt\nD\tother.txt" {
		t.Fatalf("committed changes = %q", got)
	}
	if got := e.get("hooks"); len(got.Dirty) != 0 || got.Ahead != 1 {
		t.Fatalf("after auto-commit: %+v", got)
	}
	if got := e.git(w.Path, "symbolic-ref", "--short", "HEAD"); got != "agy-x/hooks" {
		t.Fatalf("commit landed on %s", got)
	}

	// The merge into the main worktree runs no hooks and needs no identity.
	res, err := e.m.Merge(ctx, e.repo, "hooks", MergeOpts{SkipVerify: true})
	if err != nil || !res.Merged {
		t.Fatalf("Merge: %+v %v", res, err)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Fatalf("a hook ran during the merge: %s", e.read(filepath.Dir(marker), "hooks-ran"))
	}
	if got := e.git(e.repo, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%G?|%P"); got != "agy-x <agy-x@localhost>|agy-x <agy-x@localhost>|N|"+before+" "+after {
		t.Fatalf("merge commit = %q", got)
	}
}

func TestAutoCommitMessageAndStateDir(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("plain", "")
	e.write(w.Path, "x.txt", "x\n")
	e.write(w.Path, ".agy-x/state.json", "{}\n")
	if _, err := e.m.Preflight(ctx, e.repo, "plain"); err != nil {
		t.Fatal(err)
	}
	if got := e.git(w.Path, "log", "-1", "--format=%s"); got != "agy-x: plain" {
		t.Fatalf("subject = %q", got)
	}
	if got := e.git(w.Path, "show", "--name-only", "--format=", "HEAD"); got != "x.txt" {
		t.Fatalf("committed = %q (the .agy-x state directory must not be committed)", got)
	}
	// Nothing to commit: no new commit.
	head := e.head(w.Path)
	if _, err := e.m.Preflight(ctx, e.repo, "plain"); err != nil {
		t.Fatal(err)
	}
	if e.head(w.Path) != head {
		t.Fatal("an empty automatic commit was created")
	}
}

func TestAutoCommitRefusesWrongBranch(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("wb", "")
	e.git(w.Path, "checkout", "-q", "-b", "elsewhere")
	e.write(w.Path, "x.txt", "x\n")
	_, err := e.m.Diff(ctx, e.repo, "wb", false, "")
	wantErr(t, err, ErrWrongBranch)
	e.git(w.Path, "checkout", "-q", "--detach")
	_, err = e.m.Preflight(ctx, e.repo, "wb")
	wantErr(t, err, ErrWrongBranch)
	if out := e.git(e.repo, "log", "-1", "--format=%s", "agy-x/wb"); out != "init" {
		t.Fatalf("branch moved: %s", out)
	}
}

func TestTamperedGitLinkRefused(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("tamper", "")
	other := e.create("other", "")
	// Point the worktree at a fake git directory whose config would run a
	// command for every status call.
	fake := canonTemp(t)
	e.git(fake, "init", "-q", "--bare")
	e.write(fake, "config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tfsmonitor = touch "+filepath.ToSlash(filepath.Join(fake, "pwned"))+"\n")
	gitFile := filepath.Join(w.Path, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: "+fake+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.Diff(ctx, e.repo, "tamper", false, "")
	wantErr(t, err, ErrUnsafe)
	if got := e.get("tamper").Status; got != StatusMissing {
		t.Fatalf("status = %s", got)
	}
	// Pointing at another worktree's administrative directory is refused too.
	otherLink, err := os.ReadFile(filepath.Join(other.Path, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitFile, otherLink, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = e.m.Verify(ctx, e.cfg, e.repo, "tamper", []string{"ok"}, e.spec(other))
	wantErr(t, err, ErrUnsafe)
	// A rewritten commondir in the worktree's own administrative directory
	// (git's ref store follows it even when GIT_COMMON_DIR is set) is refused.
	gd := strings.TrimSpace(strings.TrimPrefix(string(otherLink), "gitdir:"))
	commondir := filepath.Join(gd, "commondir")
	orig, err := os.ReadFile(commondir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(commondir, []byte(fake+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.write(other.Path, "y.txt", "y\n")
	_, err = e.m.Diff(ctx, e.repo, "other", false, "")
	wantErr(t, err, ErrUnsafe)
	if _, err := os.Lstat(filepath.Join(fake, "pwned")); err == nil {
		t.Fatal("the fake configuration's fsmonitor command ran")
	}
	if err := os.WriteFile(commondir, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Diff(ctx, e.repo, "other", false, ""); err != nil {
		t.Fatalf("Diff after restoring commondir: %v", err)
	}
	if got := e.git(e.repo, "log", "-1", "--format=%s", "agy-x/other"); got != "agy-x: other" {
		t.Fatalf("commit not recorded in the real repository: %q", got)
	}
}
