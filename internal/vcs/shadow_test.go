package vcs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenShadowLayout(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	repo := newUserRepo(t, g)
	s := openShadowT(t, g, repo)
	if s.Workspace() != repo {
		t.Fatalf("Workspace = %q", s.Workspace())
	}
	for _, p := range []string{".agy-x/shadow/git/HEAD", ".agy-x/shadow/git/info/attributes", ".agy-x/shadow/git/info/exclude", ".agy-x/shadow/captures"} {
		if !exists(repo, p) {
			t.Fatalf("missing %s", p)
		}
	}
	cfg := filepath.Join(s.gitDir, "config")
	for key, want := range map[string]string{
		"core.bare": "false", "core.autocrlf": "false", "gc.auto": "0", "core.quotepath": "false",
		"core.fsmonitor": "false", "commit.gpgsign": "false", "user.name": "agy-x",
	} {
		if got := gitT(t, g, repo, "config", "--file", cfg, "--get", key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if out, err := g.Run(ctx, repo, "config", "--file", cfg, "--get", "core.worktree"); err == nil {
		t.Fatalf("core.worktree is set: %q", out)
	}
	if got := gitT(t, g, repo, "--git-dir="+s.gitDir, "rev-parse", "--show-object-format"); got != "sha1" {
		t.Fatalf("object format %q", got)
	}
	excl := readFile(t, repo, ".git/info/exclude")
	if strings.Count(excl, ".agy-x/") != 1 {
		t.Fatalf("user exclude = %q", excl)
	}
	// Reopening is idempotent and does not duplicate the exclude line.
	openShadowT(t, g, repo)
	if strings.Count(readFile(t, repo, ".git/info/exclude"), ".agy-x/") != 1 {
		t.Fatal("exclude duplicated on reopen")
	}
	if out := gitT(t, g, repo, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Fatalf("user status not clean after OpenShadow: %q", out)
	}
}

func TestOpenShadowLinkedWorktreeExcludesInCommonDir(t *testing.T) {
	g := testGit(t)
	repo := newUserRepo(t, g)
	wt := filepath.Join(canonTempDir(t), "wt")
	if err := g.WorktreeAdd(testCtx(t), repo, wt, "side", ""); err != nil {
		t.Fatal(err)
	}
	openShadowT(t, g, wt)
	if !strings.Contains(readFile(t, repo, ".git/info/exclude"), ".agy-x/") {
		t.Fatal("exclude not written to the common git dir")
	}
	if out := gitT(t, g, wt, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Fatalf("worktree status not clean: %q", out)
	}
}

func TestOpenShadowRefusesSymlinkedState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics")
	}
	g := testGit(t)
	ws := canonTempDir(t)
	elsewhere := canonTempDir(t)
	symlinkT(t, elsewhere, ws, ".agy-x")
	if _, err := OpenShadow(testCtx(t), g, ws); !errors.Is(err, ErrUnsafeLayout) {
		t.Fatalf("err = %v, want ErrUnsafeLayout", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote through the symlink: %v", entries)
	}
}

func TestCheckpointListGetRoundTrip(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t) // not a git repository
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "a.txt", "one\n")
	writeFile(t, ws, "dir/b.txt", "two\n")
	c1 := checkpointT(t, s, CheckpointOpts{ConversationID: "conv-1", TurnIndex: 1, Kind: KindTurn, Label: "first\nline two"})
	if c1.Parent != "" || c1.FilesChanged != 2 || c1.Kind != KindTurn || c1.TurnIndex != 1 || c1.ConversationID != "conv-1" {
		t.Fatalf("c1 = %+v", c1)
	}
	writeFile(t, ws, "a.txt", "one changed\n")
	removeT(t, ws, "dir/b.txt")
	writeFile(t, ws, "c.txt", "three\n")
	c2 := checkpointT(t, s, CheckpointOpts{ConversationID: "conv-1", TurnIndex: 2, Kind: KindTool, Label: "edit"})
	if c2.Parent != c1.ID || c2.FilesChanged != 3 {
		t.Fatalf("c2 = %+v", c2)
	}
	other := checkpointT(t, s, CheckpointOpts{ConversationID: "other/conv: weird", Kind: KindManual})
	if other.Parent != c2.ID {
		t.Fatalf("new conversation should branch from refs/agy-x/all: parent %s", other.Parent)
	}

	got, err := s.Get(ctx, c2.ID[:10])
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != c2.ID || got.Tree != c2.Tree || got.Label != "edit" || got.FilesChanged != 3 || !got.CreatedAt.Equal(c2.CreatedAt) {
		t.Fatalf("Get = %+v, want %+v", got, c2)
	}
	if g1, _ := s.Get(ctx, c1.ID); g1.Label != "first\nline two" {
		t.Fatalf("label round trip = %q", g1.Label)
	}

	list, err := s.List(ctx, "conv-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != c2.ID || list[1].ID != c1.ID {
		t.Fatalf("List(conv-1) = %+v", ids(list))
	}
	if l, _ := s.List(ctx, "conv-1", 1); len(l) != 1 || l[0].ID != c2.ID {
		t.Fatalf("List limit 1 = %v", ids(l))
	}
	if l, _ := s.List(ctx, "other/conv: weird", 0); len(l) != 1 || l[0].ID != other.ID {
		t.Fatalf("List(other) = %v", ids(l))
	}
	all, err := s.List(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ID != other.ID || all[2].ID != c1.ID {
		t.Fatalf("List(all) = %v", ids(all))
	}
	if l, _ := s.List(ctx, "nope", 0); len(l) != 0 {
		t.Fatalf("unknown conversation listed %v", ids(l))
	}
	if _, err := s.Get(ctx, "deadbeef"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("Get unknown err = %v", err)
	}
	if _, err := s.Get(ctx, "HEAD~1"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("Get non-hex err = %v", err)
	}
	if _, err := s.Checkpoint(ctx, CheckpointOpts{Kind: "bogus"}); err == nil {
		t.Fatal("invalid kind accepted")
	}
}

func ids(list []Checkpoint) []string {
	var out []string
	for _, c := range list {
		out = append(out, c.ID[:8]+"/"+c.ConversationID)
	}
	return out
}

func TestCheckpointDedupe(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "a.txt", "a\n")
	c1 := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	same := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTool})
	if same.ID != c1.ID || same.FilesChanged != 0 {
		t.Fatalf("identical tree created %s (FilesChanged %d)", same.ID, same.FilesChanged)
	}
	manual := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindManual, Label: "pin"})
	if manual.ID == c1.ID || manual.Parent != c1.ID || manual.FilesChanged != 0 {
		t.Fatalf("manual = %+v", manual)
	}
	writeFile(t, ws, "ignored.env", "secret\n")
	writeFile(t, ws, ".gitignore", "*.env\n")
	c2 := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTurn})
	blobs, err := s.CaptureFiles([]string{"ignored.env"}, ReasonIgnored)
	if err != nil || len(blobs) != 1 {
		t.Fatalf("CaptureFiles = %v, %v", blobs, err)
	}
	withBlobs := checkpointT(t, s, CheckpointOpts{ConversationID: "c", Kind: KindTool, Blobs: blobs})
	if withBlobs.ID == c2.ID || len(withBlobs.Blobs) != 1 || withBlobs.Blobs[0].Path != "ignored.env" {
		t.Fatalf("checkpoint with blobs was deduplicated: %+v", withBlobs)
	}
	got, err := s.Get(testCtx(t), withBlobs.ID)
	if err != nil || len(got.Blobs) != 1 || got.Blobs[0] != blobs[0] {
		t.Fatalf("Get blobs = %+v, %v", got, err)
	}
	if tree := gitT(t, g, ws, "--git-dir="+s.gitDir, "rev-parse", refBlobsPrefix+withBlobs.ID); tree == "" {
		t.Fatal("blob anchor ref missing")
	}
	// A new conversation never dedupes against another conversation.
	fresh := checkpointT(t, s, CheckpointOpts{ConversationID: "d", Kind: KindTurn})
	if fresh.ID == withBlobs.ID || fresh.FilesChanged != 0 || fresh.ConversationID != "d" {
		t.Fatalf("first checkpoint of a conversation = %+v", fresh)
	}
}

func TestCheckpointNeverSnapshotsStateDir(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "!.agy-x/\n!/.agy-x\n")
	writeFile(t, ws, "x.txt", "x\n")
	cp := checkpointT(t, s, CheckpointOpts{Kind: KindManual})
	for p := range lsTreeT(t, s, cp.Tree) {
		if strings.HasPrefix(strings.ToLower(p), ".agy-x") {
			t.Fatalf("state dir snapshotted: %s", p)
		}
	}
}

func TestCheckpointStoresRawBytes(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	// A global clean/smudge filter and eol attributes must not alter snapshots.
	home := ""
	for _, kv := range g.Env {
		if strings.HasPrefix(kv, "HOME=") {
			home = strings.TrimPrefix(kv, "HOME=")
		}
	}
	writeFile(t, home, ".gitconfig", "[filter \"rot\"]\n\tclean = tr a-z n-za-m\n\tsmudge = tr a-z n-za-m\n\trequired = true\n[core]\n\tautocrlf = true\n")
	writeFile(t, ws, ".gitattributes", "*.txt filter=rot text eol=crlf\n*.dat working-tree-encoding=UTF-16\n")
	s := openShadowT(t, g, ws)
	raw := "hello\r\nworld\nmixed\r\n"
	writeFile(t, ws, "a.txt", raw)
	writeFile(t, ws, "b.dat", "plain utf8\n")
	cp := checkpointT(t, s, CheckpointOpts{Kind: KindManual})
	stored, err := g.Run(testCtx(t), ws, "--git-dir="+s.gitDir, "cat-file", "blob", cp.Tree+":a.txt")
	if err != nil || string(stored) != raw {
		t.Fatalf("stored %q (%v), want %q", stored, err, raw)
	}
	writeFile(t, ws, "a.txt", "changed\n")
	removeT(t, ws, "b.dat")
	rewindT(t, s, cp.ID, RewindOpts{})
	if got := readFile(t, ws, "a.txt"); got != raw {
		t.Fatalf("restored %q, want %q", got, raw)
	}
	if got := readFile(t, ws, "b.dat"); got != "plain utf8\n" {
		t.Fatalf("restored b.dat %q", got)
	}
}

func TestDiffAndDiffStat(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "a.txt", "1\n2\n3\n")
	writeFile(t, ws, "keep.txt", "k\n")
	writeFile(t, ws, "bin.dat", "\x00\x01\x02")
	c1 := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})
	writeFile(t, ws, "a.txt", "1\nTWO\n3\n4\n")
	writeFile(t, ws, "new file.txt", "n\n")
	removeT(t, ws, "keep.txt")
	writeFile(t, ws, "bin.dat", "\x00\x03")
	c2 := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})

	d, err := s.Diff(ctx, c1.ID, c2.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"diff --git a/a.txt b/a.txt", "-2", "+TWO", "+4", "new file.txt", "keep.txt", "Binary files"} {
		if !strings.Contains(d, want) {
			t.Fatalf("diff lacks %q:\n%s", want, d)
		}
	}
	d, err = s.Diff(ctx, c1.ID, c2.ID, []string{"a.txt"})
	if err != nil || strings.Contains(d, "keep.txt") || !strings.Contains(d, "+TWO") {
		t.Fatalf("path-limited diff (%v):\n%s", err, d)
	}

	stats, err := s.DiffStat(ctx, c1.ID, c2.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]FileStat{
		"a.txt":        {Path: "a.txt", Added: 2, Removed: 1, Status: "M"},
		"bin.dat":      {Path: "bin.dat", Status: "M", Binary: true},
		"keep.txt":     {Path: "keep.txt", Removed: 1, Status: "D"},
		"new file.txt": {Path: "new file.txt", Added: 1, Status: "A"},
	}
	if len(stats) != len(want) {
		t.Fatalf("DiffStat = %+v", stats)
	}
	for _, st := range stats {
		if want[st.Path] != st {
			t.Fatalf("stat %+v, want %+v", st, want[st.Path])
		}
	}

	// to "" compares against the live work tree, including untracked files.
	writeFile(t, ws, "live.txt", "live\n")
	d, err = s.Diff(ctx, c2.ID, "", nil)
	if err != nil || !strings.Contains(d, "+live") {
		t.Fatalf("worktree diff (%v):\n%s", err, d)
	}
	stats, err = s.DiffStat(ctx, c2.ID, "")
	if err != nil || len(stats) != 1 || stats[0].Path != "live.txt" || stats[0].Status != "A" {
		t.Fatalf("worktree DiffStat = %+v, %v", stats, err)
	}
	if l, _ := s.List(ctx, "", 0); len(l) != 2 {
		t.Fatalf("Diff against worktree created a checkpoint: %v", ids(l))
	}
	if _, err := s.Diff(ctx, "zzzz", "", nil); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("bad id err = %v", err)
	}
	if _, err := s.Diff(ctx, c1.ID, c2.ID, []string{"../outside"}); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("outside path err = %v", err)
	}
}

func TestConcurrentCheckpointsLinearChain(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s1 := openShadowT(t, g, ws)
	s2 := openShadowT(t, g, ws) // second handle: exercises the file lock too
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := s1
			if i%2 == 1 {
				s = s2
			}
			p := filepath.Join(ws, fmt.Sprintf("f%02d.txt", i))
			if err := os.WriteFile(p, []byte(fmt.Sprint(i)), 0o644); err != nil {
				errs <- err
				return
			}
			_, err := s.Checkpoint(testCtx(t), CheckpointOpts{ConversationID: "race", TurnIndex: i, Kind: KindManual})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	list, err := s1.List(testCtx(t), "race", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != n {
		t.Fatalf("got %d checkpoints, want %d", len(list), n)
	}
	for i := 0; i < len(list)-1; i++ {
		if list[i].Parent != list[i+1].ID {
			t.Fatalf("chain broken at %d: parent %s, next %s", i, list[i].Parent, list[i+1].ID)
		}
	}
	if list[n-1].Parent != "" {
		t.Fatalf("root has parent %s", list[n-1].Parent)
	}
	// The newest snapshot contains every file.
	if entries := lsTreeT(t, s1, list[0].Tree); len(entries) != n {
		t.Fatalf("newest tree has %d entries", len(entries))
	}
}

func TestShadowSize(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	before, err := s.Size()
	if err != nil || before <= 0 {
		t.Fatalf("Size = %d, %v", before, err)
	}
	writeFile(t, ws, "big.bin", strings.Repeat("abcdefghij", 50000))
	checkpointT(t, s, CheckpointOpts{Kind: KindManual})
	after, err := s.Size()
	if err != nil || after <= before {
		t.Fatalf("Size after = %d (before %d), %v", after, before, err)
	}
}

func TestLockHonoursContext(t *testing.T) {
	g := testGit(t)
	ws := canonTempDir(t)
	s := openShadowT(t, g, ws)
	unlock, err := s.lock(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	// A handle with its own semaphore only shares the file lock, like a
	// second process would.
	other := *s
	other.sem = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := other.Checkpoint(ctx, CheckpointOpts{Kind: KindManual}); err == nil {
		t.Fatal("Checkpoint ran while the lock was held")
	}
}
