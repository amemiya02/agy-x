package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

func TestPreflightCleanAndConflictingWithoutMutation(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	base := e.head(e.repo)
	clean := e.create("clean", "")
	e.write(clean.Path, "a.txt", "line1\nclean change\nline3\n")
	conf := e.create("conf", "")
	e.write(conf.Path, "a.txt", "line1\nconflicting change\nline3\n")
	e.write(conf.Path, "conf-only.txt", "c\n")
	if _, err := e.m.Preflight(ctx, e.repo, "conf"); err != nil { // commits the worktree edits
		t.Fatal(err)
	}
	e.write(e.repo, "a.txt", "line1\nmain change\nline3\n")
	e.git(e.repo, "commit", "-q", "-am", "main edits line 2")
	// Unrelated local changes in the main worktree.
	e.write(e.repo, "README.md", "local edit\n")
	e.write(e.repo, "scratch.txt", "untracked\n")

	clean2 := e.create("clean2", "")
	e.write(clean2.Path, "other.txt", "other change\n")
	before := e.state()
	p, err := e.m.Preflight(ctx, e.repo, "clean2")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Clean || len(p.Conflicts) != 0 || p.Target != "main" || p.TargetOID != before.head || p.MergeBase != before.head || p.Commits != 1 {
		t.Fatalf("clean preflight = %+v", p)
	}
	e.assertState(before)

	p, err = e.m.Preflight(ctx, e.repo, "conf")
	if err != nil {
		t.Fatal(err)
	}
	if p.Clean || !reflect.DeepEqual(p.Conflicts, []string{"a.txt"}) || p.MergeBase != base || p.Commits != 1 {
		t.Fatalf("conflicting preflight = %+v", p)
	}
	e.assertState(before)
	if got := e.get("conf").Status; got != StatusActive {
		t.Fatalf("Preflight changed the status to %s", got)
	}
	// The clean worktree also conflicts now (main changed line 2).
	if p, err := e.m.Preflight(ctx, e.repo, "clean"); err != nil || p.Clean {
		t.Fatalf("preflight of clean = %+v, %v", p, err)
	}

	e.git(e.repo, "checkout", "-q", "--detach")
	_, err = e.m.Preflight(ctx, e.repo, "clean2")
	wantErr(t, err, ErrDetached)
}

func TestMergeRequiresVerify(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("v", "verified work")
	e.write(w.Path, "feature.txt", "feature\n")
	before := e.state()

	_, err := e.m.Merge(ctx, e.repo, "v", MergeOpts{})
	wantErr(t, err, ErrNotVerified)
	e.assertState(before)

	// A failing verification does not satisfy the requirement.
	if res := e.verify(w, "bad"); res.Status != gate.StatusFail {
		t.Fatalf("bad check = %+v", res)
	}
	if got := e.get("v"); got.Status != StatusActive || got.LastVerify == nil || got.LastVerify.Status != gate.StatusFail {
		t.Fatalf("after failing verify: %+v", got)
	}
	_, err = e.m.Merge(ctx, e.repo, "v", MergeOpts{})
	wantErr(t, err, ErrNotVerified)

	res := e.verify(w, "ok")
	if res.Status != gate.StatusPass || len(res.Checks) != 1 || res.Checks[0].Name != "ok" {
		t.Fatalf("ok check = %+v", res)
	}
	got := e.get("v")
	if got.Status != StatusVerified || got.LastVerify == nil || got.LastVerify.Status != gate.StatusPass {
		t.Fatalf("after passing verify: %+v", got)
	}
	if !reflect.DeepEqual(res.Files, []string{"feature.txt"}) {
		t.Fatalf("verify scope = %v", res.Files)
	}

	// New work after the verification invalidates it.
	e.write(w.Path, "more.txt", "more\n")
	_, err = e.m.Merge(ctx, e.repo, "v", MergeOpts{})
	wantErr(t, err, ErrNotVerified)
	if got := e.get("v").Status; got != StatusActive {
		t.Fatalf("status after new commit = %s", got)
	}
	e.assertState(before)

	e.verify(w, "ok")
	tip := e.head(w.Path)
	mres, err := e.m.Merge(ctx, e.repo, "v", MergeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !mres.Merged || mres.Commit != e.head(e.repo) || len(mres.Conflicts) != 0 || !strings.Contains(mres.Summary, "merged 2 commit(s)") {
		t.Fatalf("Merge = %+v", mres)
	}
	if got := e.git(e.repo, "log", "-1", "--format=%P|%s"); got != before.head+" "+tip+"|agy-x: merge worktree v (agy-x/v)" {
		t.Fatalf("merge commit = %q", got)
	}
	if e.read(e.repo, "feature.txt") != "feature\n" || e.read(e.repo, "more.txt") != "more\n" {
		t.Fatal("merged files missing")
	}
	if got := e.get("v").Status; got != StatusMerged {
		t.Fatalf("status = %s", got)
	}
	if st := e.git(e.repo, "status", "--porcelain"); st != "" {
		t.Fatalf("main not clean after merge: %q", st)
	}
}

func TestVerifyDefaultsToConfiguredChecks(t *testing.T) {
	e := newEnv(t)
	w := e.create("cfgchecks", "")
	e.write(w.Path, "x.txt", "x\n")
	e.cfg.Worktree.VerifyChecks = []string{"ok"}
	if res := e.verify(w); res.Status != gate.StatusPass || len(res.Checks) != 1 {
		t.Fatalf("verify with verify_checks = %+v", res)
	}
	// No checks named anywhere: every applicable check runs (ok and bad).
	e.cfg.Worktree.VerifyChecks = nil
	res := e.verify(w)
	if res.Status != gate.StatusFail || len(res.Checks) != 2 {
		t.Fatalf("verify of all checks = %+v", res)
	}
	_, err := e.m.Verify(testCtx(t), e.cfg, e.repo, "cfgchecks", []string{"no-such-check"}, e.spec(w))
	if err == nil {
		t.Fatal("unknown check accepted")
	}
}

func TestMergeSquashSkipVerify(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("sq", "squash me")
	e.write(w.Path, "s1.txt", "1\n")
	if _, err := e.m.Preflight(ctx, e.repo, "sq"); err != nil {
		t.Fatal(err)
	}
	e.write(w.Path, "s2.txt", "2\n")
	before := e.head(e.repo)
	res, err := e.m.Merge(ctx, e.repo, "sq", MergeOpts{Strategy: StrategySquash, SkipVerify: true, Message: "custom squash message"})
	if err != nil || !res.Merged {
		t.Fatalf("squash = %+v, %v", res, err)
	}
	if got := e.git(e.repo, "log", "-1", "--format=%P|%s|%an"); got != before+"|custom squash message|agy-x" {
		t.Fatalf("squash commit = %q", got)
	}
	if got := e.git(e.repo, "show", "--name-only", "--format=", "HEAD"); got != "s1.txt\ns2.txt" {
		t.Fatalf("squash content = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(e.repo, ".git", "SQUASH_MSG")); err == nil {
		t.Fatal("SQUASH_MSG left behind")
	}
	if got := e.get("sq").Status; got != StatusMerged {
		t.Fatalf("status = %s", got)
	}
	_, err = e.m.Merge(ctx, e.repo, "sq", MergeOpts{Strategy: "rebase"})
	if err == nil {
		t.Fatal("unknown strategy accepted")
	}
}

func TestMergeDryRunChangesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("dry", "")
	e.write(w.Path, "dry.txt", "d\n")
	e.verify(w, "ok")
	before := e.state()
	called := 0
	res, err := e.m.Merge(ctx, e.repo, "dry", MergeOpts{DryRun: true, Checkpoint: func(context.Context) (string, error) { called++; return "cp", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if res.Merged || res.Commit != "" || res.CheckpointID != "" || !strings.HasPrefix(res.Summary, "dry run: would merge 1 commit(s)") {
		t.Fatalf("dry run = %+v", res)
	}
	if called != 0 {
		t.Fatal("dry run called Checkpoint")
	}
	e.assertState(before)
	if got := e.get("dry").Status; got != StatusVerified {
		t.Fatalf("status = %s", got)
	}
	// Dry runs report refusals like a real merge, without recording them.
	e.write(e.repo, "dry.txt", "untracked in main\n")
	_, err = e.m.Merge(ctx, e.repo, "dry", MergeOpts{DryRun: true})
	wantErr(t, err, ErrTargetDirty)
}

func TestMergeTargetDirtiness(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("dirty", "")
	e.write(w.Path, "a.txt", "line1\nbranch\nline3\n")
	e.write(w.Path, "added/new.txt", "new\n")

	// A local change in a touched path is refused.
	e.write(e.repo, "a.txt", "local\n")
	before := e.state()
	called := false
	cp := func(context.Context) (string, error) { called = true; return "cp", nil }
	_, err := e.m.Merge(ctx, e.repo, "dirty", MergeOpts{SkipVerify: true, Checkpoint: cp})
	wantErr(t, err, ErrTargetDirty)
	if !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("error does not name the path: %v", err)
	}
	e.assertState(before)
	e.git(e.repo, "checkout", "--", "a.txt")

	// So is an untracked or ignored file where the merge adds one.
	e.write(e.repo, ".gitignore", "*.ign\nadded/\n")
	e.git(e.repo, "add", ".gitignore")
	e.git(e.repo, "commit", "-q", "-m", "ignore")
	e.write(e.repo, "added/new.txt", "ignored local file\n")
	_, err = e.m.Merge(ctx, e.repo, "dirty", MergeOpts{SkipVerify: true, Checkpoint: cp})
	wantErr(t, err, ErrTargetDirty)
	if err := os.RemoveAll(filepath.Join(e.repo, "added")); err != nil {
		t.Fatal(err)
	}

	// Staged changes anywhere are refused (git merge would refuse them too).
	e.write(e.repo, "README.md", "staged\n")
	e.git(e.repo, "add", "README.md")
	_, err = e.m.Merge(ctx, e.repo, "dirty", MergeOpts{SkipVerify: true, Checkpoint: cp})
	wantErr(t, err, ErrTargetDirty)
	if called {
		t.Fatal("Checkpoint called for a refused merge")
	}
	e.git(e.repo, "reset", "-q", "--", "README.md")

	// Unrelated local changes survive a merge untouched.
	e.write(e.repo, "README.md", "unrelated local edit\n")
	e.write(e.repo, "notes.txt", "untracked notes\n")
	e.write(e.repo, "build.ign", "ignored artifact\n")
	res, err := e.m.Merge(ctx, e.repo, "dirty", MergeOpts{SkipVerify: true, Checkpoint: cp})
	if err != nil || !res.Merged || res.CheckpointID != "cp" {
		t.Fatalf("Merge = %+v, %v", res, err)
	}
	if e.read(e.repo, "README.md") != "unrelated local edit\n" || e.read(e.repo, "notes.txt") != "untracked notes\n" || e.read(e.repo, "build.ign") != "ignored artifact\n" {
		t.Fatal("unrelated local changes did not survive")
	}
	if e.read(e.repo, "a.txt") != "line1\nbranch\nline3\n" || e.read(e.repo, "added/new.txt") != "new\n" {
		t.Fatal("merged content missing")
	}
	if got := e.git(e.repo, "status", "--porcelain"); got != "M README.md\n?? notes.txt" && got != " M README.md\n?? notes.txt" {
		t.Fatalf("status after merge = %q", got)
	}
}

func TestMergeCheckpointOrdering(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("cp", "")
	e.write(w.Path, "cp.txt", "cp\n")

	// Refusals never reach the checkpoint.
	calls := 0
	_, err := e.m.Merge(ctx, e.repo, "cp", MergeOpts{Checkpoint: func(context.Context) (string, error) { calls++; return "", nil }})
	wantErr(t, err, ErrNotVerified)
	if calls != 0 {
		t.Fatal("Checkpoint called before the verification check")
	}

	// A failing checkpoint aborts the merge before anything changes.
	before := e.state()
	_, err = e.m.Merge(ctx, e.repo, "cp", MergeOpts{SkipVerify: true, Checkpoint: func(context.Context) (string, error) {
		return "", errors.New("shadow unavailable")
	}})
	if err == nil || !strings.Contains(err.Error(), "shadow unavailable") {
		t.Fatalf("Merge with a failing checkpoint = %v", err)
	}
	e.assertState(before)
	if got := e.get("cp").Status; got != StatusActive {
		t.Fatalf("status = %s", got)
	}

	// The checkpoint sees the pre-merge target, exactly once.
	var seen repoState
	res, err := e.m.Merge(ctx, e.repo, "cp", MergeOpts{SkipVerify: true, Checkpoint: func(context.Context) (string, error) {
		calls++
		seen = e.state()
		return "ckpt-1", nil
	}})
	if err != nil || !res.Merged || res.CheckpointID != "ckpt-1" || !strings.Contains(res.Summary, "ckpt-1") {
		t.Fatalf("Merge = %+v, %v", res, err)
	}
	if calls != 1 {
		t.Fatalf("Checkpoint called %d times", calls)
	}
	if seen.head != before.head || !reflect.DeepEqual(seen.files, before.files) || seen.status != before.status {
		t.Fatal("Checkpoint ran after the target had changed")
	}
	if e.head(e.repo) == before.head {
		t.Fatal("merge did not happen")
	}
}

func TestMergeConflictSetsStatus(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("cf", "")
	e.write(w.Path, "a.txt", "line1\nbranch\nline3\n")
	e.verify(w, "ok")
	e.write(e.repo, "a.txt", "line1\nmain\nline3\n")
	e.git(e.repo, "commit", "-q", "-am", "main")
	before := e.state()
	res, err := e.m.Merge(ctx, e.repo, "cf", MergeOpts{Checkpoint: func(context.Context) (string, error) {
		t.Fatal("Checkpoint called for a conflicting merge")
		return "", nil
	}})
	wantErr(t, err, ErrConflicts)
	if res.Merged || !reflect.DeepEqual(res.Conflicts, []string{"a.txt"}) {
		t.Fatalf("Merge = %+v", res)
	}
	e.assertState(before)
	if got := e.get("cf").Status; got != StatusConflict {
		t.Fatalf("status = %s", got)
	}
	// Resolving the conflict in the worktree makes it mergeable again.
	e.git(w.Path, "merge", "-q", "--no-edit", "-X", "theirs", "main")
	if got := e.get("cf").Status; got != StatusConflict {
		t.Fatalf("status = %s", got)
	}
	res, err = e.m.Merge(ctx, e.repo, "cf", MergeOpts{SkipVerify: true})
	if err != nil || !res.Merged {
		t.Fatalf("Merge after resolution = %+v, %v", res, err)
	}
}

func TestMergeNothingToMerge(t *testing.T) {
	e := newEnv(t)
	e.create("empty", "")
	before := e.state()
	res, err := e.m.Merge(testCtx(t), e.repo, "empty", MergeOpts{})
	if err != nil || res.Merged || res.Commit != before.head || !strings.Contains(res.Summary, "nothing to merge") {
		t.Fatalf("Merge = %+v, %v", res, err)
	}
	e.assertState(before)
	if got := e.get("empty").Status; got != StatusMerged {
		t.Fatalf("status = %s", got)
	}
}

// TestMergeFailureRestoresTarget makes git fail halfway through the merge (a
// directory it must write into is read-only) and checks that the main
// worktree, its index and its HEAD are exactly as before.
func TestMergeFailureRestoresTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on POSIX directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, strategy := range []string{StrategyMerge, StrategySquash} {
		t.Run(strategy, func(t *testing.T) {
			e := newEnv(t)
			ctx := testCtx(t)
			e.write(e.repo, "locked/b.txt", "b\n")
			e.git(e.repo, "add", "-A")
			e.git(e.repo, "commit", "-q", "-m", "locked dir")
			w := e.create("fail", "")
			e.write(w.Path, "a.txt", "branch a\n")
			e.write(w.Path, "aa-new.txt", "new\n")
			e.write(w.Path, "fresh/dir/x.txt", "x\n")
			e.write(w.Path, "locked/b.txt", "branch b\n")
			e.verify(w, "ok")

			e.write(e.repo, "README.md", "unrelated local edit\n")
			e.write(e.repo, "notes.txt", "untracked\n")
			locked := filepath.Join(e.repo, "locked")
			if err := os.Chmod(locked, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o755) })
			before := e.state()
			checkpointed := false
			res, err := e.m.Merge(ctx, e.repo, "fail", MergeOpts{Strategy: strategy, Checkpoint: func(context.Context) (string, error) {
				checkpointed = true
				return "cp", nil
			}})
			if err == nil || res.Merged {
				t.Fatalf("Merge into a read-only directory succeeded: %+v", res)
			}
			if !checkpointed || res.CheckpointID != "cp" {
				t.Fatal("the checkpoint was not taken before the merge")
			}
			if strings.Contains(err.Error(), "restoring") {
				t.Fatalf("restore failed: %v", err)
			}
			e.assertState(before)
			if got := e.get("fail").Status; got != StatusVerified {
				t.Fatalf("status after failed merge = %s", got)
			}

			// Once the directory is writable again the merge succeeds.
			if err := os.Chmod(locked, 0o755); err != nil {
				t.Fatal(err)
			}
			res, err = e.m.Merge(ctx, e.repo, "fail", MergeOpts{Strategy: strategy})
			if err != nil || !res.Merged {
				t.Fatalf("retry = %+v, %v", res, err)
			}
			if e.read(e.repo, "locked/b.txt") != "branch b\n" || e.read(e.repo, "fresh/dir/x.txt") != "x\n" || e.read(e.repo, "README.md") != "unrelated local edit\n" {
				t.Fatal("retry produced the wrong content")
			}
		})
	}
}

// TestVerifyRunsInSandbox checks that gate commands run under the worktree's
// sandbox spec: writing into the parent workspace is denied.
func TestVerifyRunsInSandbox(t *testing.T) {
	skipOnWindows(t, "uses a POSIX shell redirect")
	if caps := sandbox.Probe(); !caps.Available {
		t.Skipf("OS sandbox unavailable: %s", caps.Detail)
	}
	e := newEnv(t)
	// The test repository lives under the temp directory, which the default
	// extra_writable list makes writable; drop it so only the worktree is.
	e.cfg.Sandbox.ExtraWritable = nil
	w := e.create("sbx", "")
	e.write(w.Path, "x.txt", "x\n")
	escaped := filepath.Join(e.repo, "escaped.txt")
	e.cfg.Gate.Checks = append(e.cfg.Gate.Checks, config.GateCheck{Name: "escape", Match: []string{"**"}, Command: "echo pwned > '" + escaped + "'"})
	res := e.verify(w, "escape")
	if res.Status == gate.StatusPass {
		t.Fatalf("a write into the parent workspace passed: %+v", res)
	}
	if _, err := os.Lstat(escaped); err == nil {
		t.Fatal("the sandboxed check wrote into the parent workspace")
	}
	if got := e.get("sbx").Status; got != StatusActive {
		t.Fatalf("status = %s", got)
	}
}

// TestMergeFileToDirectory merges a branch that replaces a tracked file with
// a directory. A first attempt fails when git cannot write the merge commit,
// after it has already updated the work tree and index, and must put the file
// back.
func TestMergeFileToDirectory(t *testing.T) {
	for _, strategy := range []string{StrategyMerge, StrategySquash} {
		t.Run(strategy, func(t *testing.T) {
			e := newEnv(t)
			ctx := testCtx(t)
			e.write(e.repo, "node", "a file\n")
			e.git(e.repo, "add", "-A")
			e.git(e.repo, "commit", "-q", "-m", "node is a file")
			w := e.create("f2d", "")
			if err := os.Remove(filepath.Join(w.Path, "node")); err != nil {
				t.Fatal(err)
			}
			e.write(w.Path, "node/child/x.txt", "x\n")
			e.write(w.Path, "a.txt", "branch a\n")
			e.write(w.Path, "new.txt", "new\n")

			if runtime.GOOS != "windows" && os.Geteuid() != 0 {
				// Preflight writes every object the merge needs except the
				// commit; a read-only object store then fails the commit.
				if p, err := e.m.Preflight(ctx, e.repo, "f2d"); err != nil || !p.Clean {
					t.Fatalf("Preflight = %+v, %v", p, err)
				}
				objects := filepath.Join(e.repo, ".git", "objects")
				setObjectDirs(t, objects, 0o555)
				t.Cleanup(func() { setObjectDirs(t, objects, 0o755) })
				before := e.state()
				res, err := e.m.Merge(ctx, e.repo, "f2d", MergeOpts{Strategy: strategy, SkipVerify: true})
				if err == nil || res.Merged {
					t.Fatalf("Merge with a read-only object store succeeded: %+v", res)
				}
				if strings.Contains(err.Error(), "restoring") {
					t.Fatalf("restore failed: %v", err)
				}
				e.assertState(before)
				setObjectDirs(t, objects, 0o755)
			}

			res, err := e.m.Merge(ctx, e.repo, "f2d", MergeOpts{Strategy: strategy, SkipVerify: true})
			if err != nil || !res.Merged {
				t.Fatalf("Merge = %+v, %v", res, err)
			}
			if got := e.read(e.repo, "node/child/x.txt"); got != "x\n" {
				t.Fatalf("node/child/x.txt = %q", got)
			}
			if st := e.git(e.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
				t.Fatalf("main status = %q", st)
			}
		})
	}
}

// setObjectDirs sets the mode of every directory under root.
func setObjectDirs(t *testing.T, root string, mode os.FileMode) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, mode)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestLandedRecognisesOnlyThePlannedCommit checks the test recoverMerge uses
// to decide that a merge git reported as failed did in fact land.
func TestLandedRecognisesOnlyThePlannedCommit(t *testing.T) {
	for _, strategy := range []string{StrategyMerge, StrategySquash} {
		t.Run(strategy, func(t *testing.T) {
			e := newEnv(t)
			ctx := testCtx(t)
			w := e.create("land", "")
			e.write(w.Path, "a.txt", "branch a\n")
			if _, err := e.m.Preflight(ctx, e.repo, "land"); err != nil {
				t.Fatal(err)
			}
			rc, err := e.m.repo(ctx, e.repo)
			if err != nil {
				t.Fatal(err)
			}
			p, err := e.m.preflight(ctx, rc, e.head(w.Path))
			if err != nil {
				t.Fatal(err)
			}
			res, err := e.m.Merge(ctx, e.repo, "land", MergeOpts{Strategy: strategy, SkipVerify: true})
			if err != nil || !res.Merged {
				t.Fatalf("Merge = %+v, %v", res, err)
			}
			other := StrategySquash
			if strategy == StrategySquash {
				other = StrategyMerge
			}
			if !e.m.landed(ctx, rc, p, strategy, res.Commit) {
				t.Fatal("the merge commit is not recognised")
			}
			if e.m.landed(ctx, rc, p, other, res.Commit) {
				t.Fatalf("a %s commit is accepted as a %s", strategy, other)
			}
			if e.m.landed(ctx, rc, p, strategy, p.TargetOID) {
				t.Fatal("the old target commit is accepted as the merge")
			}
		})
	}
}
