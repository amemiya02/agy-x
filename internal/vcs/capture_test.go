package vcs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCaptureFilesMatchesGit(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	large := strings.Repeat("0123456789abcdef", (smallBlobMax/16)+4096) // streaming path
	writeFile(t, ws, "plain.txt", "plain content\n")
	writeFile(t, ws, "empty.txt", "")
	writeFile(t, ws, "dir/ünïcode name.txt", "unicode\n")
	writeFile(t, ws, "large.bin", large)
	writeFileMode(t, ws, "run.sh", "#!/bin/sh\necho hi\n", 0o755)
	inputs := []string{"plain.txt", "empty.txt", filepath.Join(ws, "dir", "ünïcode name.txt"), "./large.bin", "run.sh", "missing.txt", "nodir/missing.txt"}
	if runtime.GOOS != "windows" {
		symlinkT(t, "plain.txt", ws, "link")
		inputs = append(inputs, "link")
	}
	blobs, err := s.CaptureFiles(inputs, ReasonPreWrite)
	if err != nil {
		t.Fatal(err)
	}
	wantN := 5
	if runtime.GOOS != "windows" {
		wantN = 6
	}
	if len(blobs) != wantN {
		t.Fatalf("captured %d blobs: %+v", len(blobs), blobs)
	}
	gitDir := "--git-dir=" + s.gitDir
	for _, b := range blobs {
		if b.Reason != ReasonPreWrite {
			t.Fatalf("reason %q", b.Reason)
		}
		content, err := g.Run(testCtx(t), ws, gitDir, "cat-file", "blob", b.OID)
		if err != nil {
			t.Fatalf("cat-file %s (%s): %v", b.OID, b.Path, err)
		}
		if typ := gitT(t, g, ws, gitDir, "cat-file", "-t", b.OID); typ != "blob" {
			t.Fatalf("%s type %q", b.Path, typ)
		}
		if int64(len(content)) != b.Size {
			t.Fatalf("%s size %d, recorded %d", b.Path, len(content), b.Size)
		}
		switch b.Path {
		case "link":
			if b.Mode != ModeSymlink || string(content) != "plain.txt" {
				t.Fatalf("symlink blob %+v content %q", b, content)
			}
		case "run.sh":
			if runtime.GOOS != "windows" && b.Mode != ModeExec {
				t.Fatalf("exec mode %q", b.Mode)
			}
		default:
			if b.Mode != ModeFile {
				t.Fatalf("%s mode %q", b.Path, b.Mode)
			}
			if want := readFile(t, ws, b.Path); string(content) != want {
				t.Fatalf("%s content mismatch", b.Path)
			}
			// git computes the same object id for the file.
			if oid := gitT(t, g, ws, gitDir, "hash-object", "--no-filters", "--", b.Path); oid != b.OID {
				t.Fatalf("%s oid %s, git says %s", b.Path, b.OID, oid)
			}
		}
	}
	if got := gitT(t, g, ws, gitDir, "fsck", "--no-dangling"); strings.Contains(got, "error") {
		t.Fatalf("fsck: %s", got)
	}
	// Capturing again reuses the objects.
	again, err := s.CaptureFiles([]string{"plain.txt"}, ReasonDelete)
	if err != nil || len(again) != 1 || again[0].OID != blobOfPathT(t, blobs, "plain.txt") {
		t.Fatalf("recapture = %+v, %v", again, err)
	}
}

func blobOfPathT(t *testing.T, blobs []PathBlob, p string) string {
	t.Helper()
	for _, b := range blobs {
		if b.Path == p {
			return b.OID
		}
	}
	t.Fatalf("no blob for %s", p)
	return ""
}

func TestCaptureFilesRejectsOutsideAndState(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	outside := canonTempDir(t)
	writeFile(t, outside, "secret.txt", "secret\n")
	for _, p := range []string{
		filepath.Join(outside, "secret.txt"),
		"../" + filepath.Base(outside) + "/secret.txt",
		"../../etc/passwd",
		".agy-x/shadow/index",
		".git/config",
		"sub/.git/config",
	} {
		if blobs, err := s.CaptureFiles([]string{"ok.txt", p}, ReasonDelete); err == nil {
			t.Fatalf("CaptureFiles(%q) accepted: %+v", p, blobs)
		}
	}
	if _, err := s.CaptureFiles([]string{filepath.Join(outside, "secret.txt")}, ReasonDelete); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("err = %v, want ErrOutsideWorkspace", err)
	}
	if _, err := s.CaptureFiles([]string{"x"}, "because"); err == nil {
		t.Fatal("invalid reason accepted")
	}
	if runtime.GOOS != "windows" {
		// A path that is lexically inside but escapes through a symlinked directory.
		symlinkT(t, outside, ws, "escape")
		if blobs, err := s.CaptureFiles([]string{"escape/secret.txt"}, ReasonDelete); !errors.Is(err, ErrOutsideWorkspace) {
			t.Fatalf("symlinked parent: blobs %+v err %v", blobs, err)
		}
		// The link itself is fine: it is captured as a link, not followed.
		blobs, err := s.CaptureFiles([]string{"escape"}, ReasonDelete)
		if err != nil || len(blobs) != 1 || blobs[0].Mode != ModeSymlink {
			t.Fatalf("capture of the link itself = %+v, %v", blobs, err)
		}
	}
}

func TestCaptureFilesDirectoryAndLimits(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "tree/a.txt", "a")
	writeFile(t, ws, "tree/sub/b.txt", "b")
	writeFile(t, ws, "tree/nested/.git/HEAD", "ref: refs/heads/main\n")
	writeFile(t, ws, "tree/nested/c.txt", "c")
	blobs, err := s.CaptureFiles([]string{"tree", "tree/a.txt"}, ReasonDelete)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range blobs {
		got = append(got, b.Path)
	}
	if strings.Join(got, ",") != "tree/a.txt,tree/nested/c.txt,tree/sub/b.txt" {
		t.Fatalf("captured %v", got)
	}
	s.maxCaptureFiles = 2
	blobs, err = s.CaptureFiles([]string{"tree"}, ReasonDelete)
	if !errors.Is(err, ErrCaptureLimit) || len(blobs) != 2 {
		t.Fatalf("limit: %d blobs, err %v", len(blobs), err)
	}
}

func TestCapturesSurvivePruneUntilAnchoredCheckpointsGo(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	s.pruneGrace = 0
	writeFile(t, ws, "tracked.txt", "t\n")
	cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindManual})
	writeFile(t, ws, "loose.env", "only captured, never committed\n")
	blobs, err := s.CaptureFiles([]string{"loose.env"}, ReasonPreWrite)
	if err != nil || len(blobs) != 1 {
		t.Fatalf("capture: %v %v", blobs, err)
	}
	if _, err := s.Prune(ctx, 10, 0); err != nil {
		t.Fatal(err)
	}
	gitDir := "--git-dir=" + s.gitDir
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", blobs[0].OID); err != nil {
		t.Fatalf("captured blob pruned while its checkpoint is kept: %v", err)
	}
	if entries, _ := os.ReadDir(s.captures); len(entries) != 0 {
		t.Fatalf("journal not cleared: %v", entries)
	}
	// ExtraBlobs restore works after gc.
	removeT(t, ws, "loose.env")
	res := rewindT(t, s, cp.ID, RewindOpts{ExtraBlobs: blobs})
	if !contains(res.Restored, "loose.env") || readFile(t, ws, "loose.env") != "only captured, never committed\n" {
		t.Fatalf("restore after gc: %+v", res)
	}
}

func TestCaptureFilesForCheckpointSkipsJournalForTreeBlobs(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	s.pruneGrace = 0
	writeFile(t, ws, "tracked.txt", "v1\n")
	cp1 := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})

	// Unmodified tracked file: blob is already in cp1's tree, so no journal
	// file is written and skippedJournal is true.
	blobs, skipped, err := s.CaptureFilesForCheckpoint([]string{"tracked.txt"}, ReasonPreWrite, cp1.ID)
	if err != nil || len(blobs) != 1 || !skipped {
		t.Fatalf("in-tree capture: blobs=%+v skipped=%v err=%v", blobs, skipped, err)
	}
	if entries, _ := os.ReadDir(s.captures); len(entries) != 0 {
		t.Fatalf("in-tree capture should not write journal: %v", entries)
	}
	v1OID := blobs[0].OID

	// Modified content is not in cp1's tree: must write and journal.
	writeFile(t, ws, "tracked.txt", "v2\n")
	blobs2, skipped2, err := s.CaptureFilesForCheckpoint([]string{"tracked.txt"}, ReasonPreWrite, cp1.ID)
	if err != nil || len(blobs2) != 1 || skipped2 {
		t.Fatalf("modified capture: blobs=%+v skipped=%v err=%v", blobs2, skipped2, err)
	}
	if entries, _ := os.ReadDir(s.captures); len(entries) == 0 {
		t.Fatal("modified capture must write a journal entry")
	}

	// New checkpoint cp2 snapshots v2, replacing the tree cache. Reverting
	// tracked.txt to v1 and capturing against cp2 must journal v1 because v1
	// is no longer in cp2's tree.
	cp2 := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	writeFile(t, ws, "tracked.txt", "v1\n")
	blobs3, skipped3, err := s.CaptureFilesForCheckpoint([]string{"tracked.txt"}, ReasonPreWrite, cp2.ID)
	if err != nil || len(blobs3) != 1 || skipped3 || blobs3[0].OID != v1OID {
		t.Fatalf("reverted capture against cp2: blobs=%+v skipped=%v err=%v", blobs3, skipped3, err)
	}
	if entries, _ := os.ReadDir(s.captures); len(entries) == 0 {
		t.Fatal("reverted capture against cp2 must write a journal entry")
	}
	// Pruning cp1 while keeping cp2 must still preserve v1 because it was
	// journaled after cp2.
	if _, err := s.Prune(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	gitDir := "--git-dir=" + s.gitDir
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", v1OID); err != nil {
		t.Fatalf("reverted blob pruned after cp1 deleted: %v", err)
	}
}

func TestTreeCacheInvalidatedAcrossHandlesOnPrune(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s1 := openShadowT(t, g, ws)
	s2 := openShadowT(t, g, ws)
	s1.pruneGrace, s2.pruneGrace = 0, 0

	// Handle 1 creates cp0 -> cp1, warming its treeCache on cp1 (Parent: cp0).
	writeFile(t, ws, "tracked.txt", "v0\n")
	cp0 := checkpointT(t, s1, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	writeFile(t, ws, "tracked.txt", "v1\n")
	cp1 := checkpointT(t, s1, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	if cp1.Parent != cp0.ID {
		t.Fatalf("cp1.Parent = %q, want %q", cp1.Parent, cp0.ID)
	}
	b1, skipped, err := s1.CaptureFilesForCheckpoint([]string{"tracked.txt"}, ReasonPreWrite, cp1.ID)
	if err != nil || len(b1) != 1 || !skipped {
		t.Fatalf("warm cache hit failed: blobs=%+v skipped=%v err=%v", b1, skipped, err)
	}
	v1OID := b1[0].OID

	// Handle 2 (simulating another process) prunes cp0 while keeping cp1
	// (rewriting $GIT_DIR/shallow so cp1 has Parent == "").
	if _, err := s2.Prune(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	// Handle 1 taking an identical-tree checkpoint must NOT return stale Parent.
	sameCP := checkpointT(t, s1, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	if sameCP.ID != cp1.ID || sameCP.Parent != "" {
		t.Fatalf("stale cached checkpoint after cross-handle prune: id=%q parent=%q", sameCP.ID, sameCP.Parent)
	}

	// Now Handle 2 creates cp2 (without v1) and prunes cp1 + GCs v1.
	writeFile(t, ws, "tracked.txt", "v2\n")
	_ = checkpointT(t, s2, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	if _, err := s2.Prune(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	gitDir := "--git-dir=" + s1.gitDir
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", v1OID); err == nil {
		t.Fatal("expected v1OID to be pruned before recapture test")
	}

	// Handle 1 still holds cp1 in its memory cache, but PruneGen changed:
	// capturing v1 against cp1.ID must rewrite the loose object and journal it.
	writeFile(t, ws, "tracked.txt", "v1\n")
	b2, skipped2, err := s1.CaptureFilesForCheckpoint([]string{"tracked.txt"}, ReasonPreWrite, cp1.ID)
	if err != nil || len(b2) != 1 || skipped2 {
		t.Fatalf("cross-handle post-prune capture: blobs=%+v skipped=%v err=%v", b2, skipped2, err)
	}
	if _, err := g.Run(ctx, ws, gitDir, "cat-file", "-e", v1OID); err != nil {
		t.Fatalf("loose blob was not rewritten after cross-handle prune: %v", err)
	}
}

func BenchmarkCaptureFiles(b *testing.B) {
	g := testGit(b)
	ws := canonTempDir(b)
	s := openShadowT(b, g, ws)
	var paths []string
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("src/file%02d.go", i)
		writeFile(b, ws, p, strings.Repeat(fmt.Sprintf("line %d of a small source file\n", i), 40))
		paths = append(paths, p)
	}
	b.Run("existing", func(b *testing.B) {
		if _, err := s.CaptureFiles(paths, ReasonPreWrite); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := s.CaptureFiles(paths, ReasonPreWrite); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("new", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			for j, p := range paths {
				writeFile(b, ws, p, fmt.Sprintf("iteration %d file %d\n%s", i, j, strings.Repeat("x", 1200)))
			}
			b.StartTimer()
			if _, err := s.CaptureFiles(paths, ReasonPreWrite); err != nil {
				b.Fatal(err)
			}
		}
	})
}
