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
