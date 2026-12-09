package vcs

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestRewindRestoresModifiedDeletedAndRemovesAdded(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "keep.txt", "keep\n")
	writeFile(t, ws, "mod.txt", "original\n")
	writeFile(t, ws, "del/me.txt", "deleted later\n")
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	want := treeState(t, ws)

	writeFile(t, ws, "mod.txt", "modified\n")
	removeT(t, ws, "del")
	writeFile(t, ws, "added.txt", "new\n")
	writeFile(t, ws, "newdir/deep/added.txt", "new\n")

	res := rewindT(t, s, cp.ID, RewindOpts{ConversationID: "c"})
	assertSameState(t, want, treeState(t, ws))
	if !reflect.DeepEqual(res.Restored, []string{"del/me.txt", "mod.txt"}) {
		t.Fatalf("Restored = %v", res.Restored)
	}
	if !reflect.DeepEqual(res.Removed, []string{"added.txt", "newdir/deep/added.txt"}) {
		t.Fatalf("Removed = %v", res.Removed)
	}
	if res.Unchanged != 1 || res.Target != cp.ID || res.SafetyID == "" || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if exists(ws, "newdir") {
		t.Fatal("emptied directory left behind")
	}
	safety, err := s.Get(testCtx(t), res.SafetyID)
	if err != nil || safety.Kind != KindRewindSafety || safety.ConversationID != "c" {
		t.Fatalf("safety = %+v, %v", safety, err)
	}
}

func TestRewindLeavesIgnoredFilesAlone(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.log\nbuild/\n")
	writeFile(t, ws, "src.txt", "v1\n")
	cp := checkpointT(t, s, CheckpointOpts{Kind: KindTurn})
	writeFile(t, ws, "src.txt", "v2\n")
	writeFile(t, ws, "run.log", "log created after the checkpoint\n")
	writeFile(t, ws, "build/out.bin", "artifact\n")
	res := rewindT(t, s, cp.ID, RewindOpts{})
	if readFile(t, ws, "src.txt") != "v1\n" {
		t.Fatal("tracked file not restored")
	}
	if readFile(t, ws, "run.log") != "log created after the checkpoint\n" || readFile(t, ws, "build/out.bin") != "artifact\n" {
		t.Fatal("ignored files touched")
	}
	if len(res.Removed) != 0 {
		t.Fatalf("Removed = %v", res.Removed)
	}
}

func TestRewindRestoresCapturedIgnoredDeletedFile(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", ".env\n")
	secret := "API_KEY=s3cr3t\r\nBINARY=\x00\x01\xff\n"
	writeFile(t, ws, ".env", secret)
	writeFile(t, ws, "app.txt", "app\n")
	// PreToolUse: the agent is about to delete .env.
	blobs, err := s.CaptureFiles([]string{".env"}, ReasonDelete)
	if err != nil || len(blobs) != 1 {
		t.Fatalf("capture %v %v", blobs, err)
	}
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTool, Blobs: blobs})
	removeT(t, ws, ".env")
	writeFile(t, ws, "app.txt", "app changed\n")

	res := rewindT(t, s, cp.ID, RewindOpts{})
	if got := readFile(t, ws, ".env"); got != secret {
		t.Fatalf(".env = %q", got)
	}
	if !contains(res.Restored, ".env") || !contains(res.Restored, "app.txt") {
		t.Fatalf("Restored = %v", res.Restored)
	}
	// Rewinding again is a no-op for the blob path.
	res = rewindT(t, s, cp.ID, RewindOpts{})
	if len(res.Restored) != 0 || res.Unchanged != 3 {
		t.Fatalf("second rewind = %+v", res)
	}
}

func TestRewindExtraBlobs(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.secret\nlocal/\n")
	writeFile(t, ws, "tracked.txt", "tracked v1\n")
	original := "token=abc\x00\xfe\n"
	writeFile(t, ws, "db.secret", original)
	writeFile(t, ws, "local/cache.secret", "cache v1\n")
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})

	// After the checkpoint the daemon captures pre-write state of ignored
	// files before the agent touches them.
	extra, err := s.CaptureFiles([]string{"db.secret", "local/cache.secret"}, ReasonPreWrite)
	if err != nil || len(extra) != 2 {
		t.Fatalf("capture %v %v", extra, err)
	}
	writeFile(t, ws, "db.secret", "token=overwritten\n")
	removeT(t, ws, "local")
	writeFile(t, ws, "tracked.txt", "tracked v2\n")
	// A captured blob for a path the target tree has: the tree must win.
	trackedBlob, err := s.CaptureFiles([]string{"tracked.txt"}, ReasonPreWrite)
	if err != nil || len(trackedBlob) != 1 {
		t.Fatalf("capture tracked %v %v", trackedBlob, err)
	}
	writeFile(t, ws, "tracked.txt", "tracked v3\n")
	// A later capture of the same path must not override the earlier one.
	later, err := s.CaptureFiles([]string{"db.secret"}, ReasonPreWrite)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "db.secret", "token=third\n")
	extra = append(append(extra, trackedBlob...), later...)

	res := rewindT(t, s, cp.ID, RewindOpts{ExtraBlobs: extra})
	if got := readFile(t, ws, "db.secret"); got != original {
		t.Fatalf("db.secret = %q, want %q", got, original)
	}
	if got := readFile(t, ws, "local/cache.secret"); got != "cache v1\n" {
		t.Fatalf("cache.secret = %q", got)
	}
	if got := readFile(t, ws, "tracked.txt"); got != "tracked v1\n" {
		t.Fatalf("tracked.txt = %q (tree must win)", got)
	}
	for _, p := range []string{"db.secret", "local/cache.secret", "tracked.txt"} {
		if !contains(res.Restored, p) {
			t.Fatalf("Restored = %v lacks %s", res.Restored, p)
		}
	}
	// The overwritten ignored content was captured into the safety
	// checkpoint, so rewinding to it brings "token=third" back.
	res2 := rewindT(t, s, res.SafetyID, RewindOpts{})
	if got := readFile(t, ws, "db.secret"); got != "token=third\n" {
		t.Fatalf("after undo db.secret = %q (%+v)", got, res2)
	}
	if got := readFile(t, ws, "tracked.txt"); got != "tracked v3\n" {
		t.Fatalf("after undo tracked.txt = %q", got)
	}
	if _, err := s.Rewind(testCtx(t), cp.ID, RewindOpts{ExtraBlobs: []PathBlob{{Path: "../x", OID: extra[0].OID, Mode: ModeFile}}}); err == nil {
		t.Fatal("ExtraBlobs with an escaping path accepted")
	}
}

func TestRewindIsReversible(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.tmp\n")
	writeFile(t, ws, "a.txt", "a1\n")
	writeFile(t, ws, "b/c.txt", "c1\n")
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})
	writeFile(t, ws, "a.txt", "a2\n")
	removeT(t, ws, "b")
	writeFile(t, ws, "b", "b is a file now\n")
	writeFile(t, ws, "d/e.txt", "e\n")
	writeFile(t, ws, "scratch.tmp", "ignored stays\n")
	post := treeState(t, ws)

	res := rewindT(t, s, cp.ID, RewindOpts{ConversationID: "c"})
	if readFile(t, ws, "b/c.txt") != "c1\n" || exists(ws, "d") {
		t.Fatalf("rewind incomplete: %+v", res)
	}
	undo := rewindT(t, s, res.SafetyID, RewindOpts{ConversationID: "c"})
	assertSameState(t, post, treeState(t, ws))
	if undo.SafetyID == "" || undo.SafetyID == res.SafetyID {
		t.Fatalf("undo safety = %q", undo.SafetyID)
	}
}

func TestRewindDryRunWritesNothing(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.env\n")
	writeFile(t, ws, "a.txt", "a1\n")
	writeFile(t, ws, "x.env", "secret\n")
	blobs, _ := s.CaptureFiles([]string{"x.env"}, ReasonIgnored)
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Blobs: blobs})
	writeFile(t, ws, "a.txt", "a2\n")
	writeFile(t, ws, "new.txt", "n\n")
	writeFile(t, ws, "x.env", "rotated\n")
	before := treeState(t, ws)
	listBefore, _ := s.List(ctx, "", 0)

	res := rewindT(t, s, cp.ID, RewindOpts{DryRun: true})
	assertSameState(t, before, treeState(t, ws))
	if res.SafetyID != "" {
		t.Fatalf("dry run created safety checkpoint %s", res.SafetyID)
	}
	if listAfter, _ := s.List(ctx, "", 0); len(listAfter) != len(listBefore) {
		t.Fatal("dry run created a checkpoint")
	}
	if !reflect.DeepEqual(res.Restored, []string{"a.txt", "x.env"}) || !reflect.DeepEqual(res.Removed, []string{"new.txt"}) {
		t.Fatalf("dry run lists: %+v", res)
	}
	real := rewindT(t, s, cp.ID, RewindOpts{})
	if !reflect.DeepEqual(real.Restored, res.Restored) || !reflect.DeepEqual(real.Removed, res.Removed) || real.Unchanged != res.Unchanged {
		t.Fatalf("dry run %+v differs from real %+v", res, real)
	}
}

func TestRewindPathsSubset(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "a/one.txt", "1\n")
	writeFile(t, ws, "a/two.txt", "2\n")
	writeFile(t, ws, "b/three.txt", "3\n")
	writeFile(t, ws, "ab.txt", "ab\n")
	cp := checkpointT(t, s, CheckpointOpts{})
	writeFile(t, ws, "a/one.txt", "1!\n")
	writeFile(t, ws, "a/new.txt", "new\n")
	writeFile(t, ws, "b/three.txt", "3!\n")
	writeFile(t, ws, "ab.txt", "ab!\n")
	writeFile(t, ws, "c.txt", "c\n")

	res := rewindT(t, s, cp.ID, RewindOpts{Paths: []string{"a", filepath.Join(ws, "missing.txt")}})
	if readFile(t, ws, "a/one.txt") != "1\n" || exists(ws, "a/new.txt") {
		t.Fatal("subset not rewound")
	}
	if readFile(t, ws, "b/three.txt") != "3!\n" || readFile(t, ws, "ab.txt") != "ab!\n" || !exists(ws, "c.txt") {
		t.Fatal("paths outside the subset were touched")
	}
	if !reflect.DeepEqual(res.Restored, []string{"a/one.txt"}) || !reflect.DeepEqual(res.Removed, []string{"a/new.txt"}) || res.Unchanged != 1 {
		t.Fatalf("result %+v", res)
	}
	if _, err := s.Rewind(testCtx(t), cp.ID, RewindOpts{Paths: []string{"../escape"}}); err == nil {
		t.Fatal("escaping path filter accepted")
	}
}

func TestRewindUnicodeSpacesExecAndLargeFile(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	large := make([]byte, 5<<20)
	for i := range large {
		large[i] = byte(i*7 + i/1024)
	}
	names := []string{"spa ce/fi le.txt", "ünïcødé/日本語.txt", "emoji 🎉.md", "-dash.txt", "quote\"d'.txt", "tab\tname.txt", "new\nline.txt"}
	if runtime.GOOS == "windows" {
		names = names[:4]
	}
	for _, n := range names {
		writeFile(t, ws, n, "content of "+n)
	}
	if err := os.WriteFile(filepath.Join(ws, "large.bin"), large, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, ws, "tool.sh", "#!/bin/sh\n", 0o755)
	cp := checkpointT(t, s, CheckpointOpts{})
	want := treeState(t, ws)

	for _, n := range names {
		writeFile(t, ws, n, "clobbered")
	}
	if err := os.WriteFile(filepath.Join(ws, "large.bin"), []byte("small now"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ws, "tool.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	rewindT(t, s, cp.ID, RewindOpts{})
	assertSameState(t, want, treeState(t, ws))
	got, err := os.ReadFile(filepath.Join(ws, "large.bin"))
	if err != nil || sha256.Sum256(got) != sha256.Sum256(large) {
		t.Fatalf("large file mismatch (%v)", err)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(filepath.Join(ws, "tool.sh"))
		if fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("exec bit not restored: %v", fi.Mode())
		}
	}
}

func TestRewindKeepsRestrictivePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFileMode(t, ws, "private.txt", "v1\n", 0o600)
	cp := checkpointT(t, s, CheckpointOpts{})
	writeFileMode(t, ws, "private.txt", "v2\n", 0o600)
	rewindT(t, s, cp.ID, RewindOpts{})
	fi, err := os.Stat(filepath.Join(ws, "private.txt"))
	if err != nil || fi.Mode().Perm() != 0o600 || readFile(t, ws, "private.txt") != "v1\n" {
		t.Fatalf("perm %v err %v", fi.Mode(), err)
	}
}

func TestRewindDirectoryFileConflictsCaptureIgnoredContent(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.cache\n")
	writeFile(t, ws, "node", "node was a file\n")
	writeFile(t, ws, "pkg/index.js", "js\n")
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})

	// "node" became a directory holding only ignored content; "pkg" became a
	// file; an ignored file sits where the checkpoint needs a directory.
	removeT(t, ws, "node")
	writeFile(t, ws, "node/x.cache", "ignored payload\n")
	removeT(t, ws, "pkg")
	writeFile(t, ws, "pkg", "pkg is a file\n")
	post := treeState(t, ws)

	res := rewindT(t, s, cp.ID, RewindOpts{ConversationID: "c"})
	if readFile(t, ws, "node") != "node was a file\n" || readFile(t, ws, "pkg/index.js") != "js\n" {
		t.Fatalf("conflicts not resolved: %+v", res)
	}
	if !contains(res.Removed, "node/x.cache") || !contains(res.Removed, "pkg") {
		t.Fatalf("Removed = %v", res.Removed)
	}
	safety, err := s.Get(testCtx(t), res.SafetyID)
	if err != nil || len(safety.Blobs) != 1 || safety.Blobs[0].Path != "node/x.cache" {
		t.Fatalf("displaced ignored file not captured: %+v %v", safety, err)
	}
	rewindT(t, s, res.SafetyID, RewindOpts{})
	assertSameState(t, post, treeState(t, ws))
}

func TestRewindNeverTouchesUserGit(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	repo := newUserRepo(t, g)
	writeFile(t, repo, ".gitignore", "*.log\n")
	writeFile(t, repo, "src/main.go", "package main\n")
	gitT(t, g, repo, "add", ".")
	gitT(t, g, repo, "commit", "-q", "-m", "second")
	writeFile(t, repo, "staged.txt", "staged\n")
	gitT(t, g, repo, "add", "staged.txt")
	writeFile(t, repo, "wip.txt", "untracked\n")
	s := openShadowT(t, g, repo) // adds .agy-x/ to .git/info/exclude (allowed)

	userState := func() string {
		status := gitT(t, g, repo, "status", "--porcelain=v2", "--branch", "--untracked-files=all")
		var b strings.Builder
		b.WriteString(status)
		for _, f := range []string{"index", "HEAD", "config", "info/exclude"} {
			data, err := os.ReadFile(filepath.Join(repo, ".git", f))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			fi, _ := os.Stat(filepath.Join(repo, ".git", f))
			b.WriteString("\n" + f + ":" + string(sum[:8]) + ":" + fi.ModTime().String())
		}
		refs := gitT(t, g, repo, "for-each-ref")
		b.WriteString("\n" + refs)
		return b.String()
	}
	before := userState()
	beforeTree := treeState(t, repo)

	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})
	writeFile(t, repo, "src/main.go", "package main // edited\n")
	writeFile(t, repo, "agent.txt", "added by agent\n")
	removeT(t, repo, "wip.txt")
	checkpointT(t, s, CheckpointOpts{ConversationID: "c"})
	if _, err := s.Diff(ctx, cp.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	rewindT(t, s, cp.ID, RewindOpts{ConversationID: "c"})
	if _, err := s.Prune(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}

	assertSameState(t, beforeTree, treeState(t, repo))
	if after := userState(); after != before {
		t.Fatalf("user repository changed:\n--- before\n%s\n--- after\n%s", before, after)
	}
}

func TestRewindUnknownCheckpoint(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "a", "a")
	if _, err := s.Rewind(testCtx(t), strings.Repeat("ab", 20), RewindOpts{}); err == nil {
		t.Fatal("rewind to unknown id succeeded")
	}
	if !bytes.Equal([]byte(readFile(t, ws, "a")), []byte("a")) {
		t.Fatal("workspace changed")
	}
}
