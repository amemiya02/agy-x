package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func requireUnixLinks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink escape tests use unix symlinks")
	}
}

// outsideDir returns a directory outside the workspace whose content must
// never change; the returned func asserts that.
func outsideDir(t *testing.T) (string, func()) {
	t.Helper()
	dir := canonTempDir(t)
	writeFile(t, dir, "passwd", "root:x:0:0\n")
	before := treeState(t, dir)
	return dir, func() {
		t.Helper()
		assertSameState(t, before, treeState(t, dir))
	}
}

func TestRewindSkipsSymlinkEscapingWorkspace(t *testing.T) {
	requireUnixLinks(t)
	g := testGit(t)
	ws := canonTempDir(t)
	out, unchanged := outsideDir(t)
	s := openShadowT(t, g, ws)
	symlinkT(t, out, ws, "evil")                 // absolute escape
	symlinkT(t, "../../../../../etc", ws, "rel") // relative escape
	symlinkT(t, "docs/readme.md", ws, "inside")  // fine
	writeFile(t, ws, "docs/readme.md", "docs\n")
	cp := checkpointT(t, s, CheckpointOpts{})
	tree := lsTreeT(t, s, cp.Tree)
	if !strings.HasPrefix(tree["evil"], ModeSymlink) {
		t.Fatalf("symlink not snapshotted as a link: %v", tree)
	}
	for _, p := range []string{"evil", "rel", "inside"} {
		removeT(t, ws, p)
	}
	res := rewindT(t, s, cp.ID, RewindOpts{})
	if exists(ws, "evil") || exists(ws, "rel") {
		t.Fatal("escaping symlink created")
	}
	if !strings.Contains(skippedReason(res, "evil"), "escapes the workspace") || !strings.Contains(skippedReason(res, "rel"), "escapes the workspace") {
		t.Fatalf("Skipped = %+v", res.Skipped)
	}
	if target, err := os.Readlink(filepath.Join(ws, "inside")); err != nil || target != "docs/readme.md" {
		t.Fatalf("inside link = %q, %v", target, err)
	}
	unchanged()
}

func TestRewindPathThroughSymlinkedDirectoryWritesInside(t *testing.T) {
	requireUnixLinks(t)
	for _, ignored := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignored=%v", ignored), func(t *testing.T) {
			g := testGit(t)
			ws := canonTempDir(t)
			out, unchanged := outsideDir(t)
			s := openShadowT(t, g, ws)
			if ignored {
				writeFile(t, ws, ".gitignore", "/evil\n!/evil/\n")
			}
			writeFile(t, ws, "evil/passwd", "workspace copy\n")
			cp := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})
			if _, ok := lsTreeT(t, s, cp.Tree)["evil/passwd"]; !ok {
				t.Fatal("evil/passwd not in checkpoint")
			}
			// The directory is swapped for a symlink to a sensitive location.
			removeT(t, ws, "evil")
			symlinkT(t, out, ws, "evil")

			res := rewindT(t, s, cp.ID, RewindOpts{ConversationID: "c"})
			unchanged()
			fi, err := os.Lstat(filepath.Join(ws, "evil"))
			if err != nil || !fi.IsDir() {
				t.Fatalf("evil is not a real directory after rewind: %v %v", fi, err)
			}
			if got := readFile(t, ws, "evil/passwd"); got != "workspace copy\n" {
				t.Fatalf("evil/passwd = %q (%+v)", got, res)
			}
			// Undoing would bring back the escaping link; it must be refused
			// and reported, and nothing outside may change.
			undo := rewindT(t, s, res.SafetyID, RewindOpts{ConversationID: "c"})
			unchanged()
			if target, err := os.Readlink(filepath.Join(ws, "evil")); err == nil {
				t.Fatalf("undo recreated the escaping link -> %s", target)
			}
			if !strings.Contains(skippedReason(undo, "evil"), "escapes the workspace") {
				t.Fatalf("undo Skipped = %+v", undo.Skipped)
			}
		})
	}
}

func TestRewindReplacesDestinationSymlink(t *testing.T) {
	requireUnixLinks(t)
	g := testGit(t)
	ws := canonTempDir(t)
	out, unchanged := outsideDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "config.txt", "checkpointed\n")
	writeFile(t, ws, "gone.txt", "will be deleted\n")
	cp := checkpointT(t, s, CheckpointOpts{})
	// Tracked file replaced by a link to an outside file; a deleted file's
	// path re-created as a link (untracked if ignored, tracked here).
	removeT(t, ws, "config.txt")
	symlinkT(t, filepath.Join(out, "passwd"), ws, "config.txt")
	removeT(t, ws, "gone.txt")
	symlinkT(t, filepath.Join(out, "passwd"), ws, "gone.txt")

	res := rewindT(t, s, cp.ID, RewindOpts{})
	unchanged()
	for _, p := range []string{"config.txt", "gone.txt"} {
		fi, err := os.Lstat(filepath.Join(ws, p))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%s is not a regular file: %v %v (%+v)", p, fi, err, res)
		}
	}
	if readFile(t, ws, "config.txt") != "checkpointed\n" || readFile(t, ws, "gone.txt") != "will be deleted\n" {
		t.Fatal("content not restored")
	}
}

func TestRewindIgnoredDestinationSymlinkIsCapturedAndReplaced(t *testing.T) {
	requireUnixLinks(t)
	g := testGit(t)
	ws := canonTempDir(t)
	out, unchanged := outsideDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, ".gitignore", "*.env\n")
	writeFile(t, ws, "app.env", "A=1\n")
	blobs, err := s.CaptureFiles([]string{"app.env"}, ReasonDelete)
	if err != nil {
		t.Fatal(err)
	}
	cp := checkpointT(t, s, CheckpointOpts{Blobs: blobs})
	removeT(t, ws, "app.env")
	symlinkT(t, filepath.Join(out, "passwd"), ws, "app.env")
	res := rewindT(t, s, cp.ID, RewindOpts{})
	unchanged()
	if fi, err := os.Lstat(filepath.Join(ws, "app.env")); err != nil || !fi.Mode().IsRegular() || readFile(t, ws, "app.env") != "A=1\n" {
		t.Fatalf("app.env not restored as a file: %+v", res)
	}
	safety, err := s.Get(testCtx(t), res.SafetyID)
	if err != nil || len(safety.Blobs) != 1 || safety.Blobs[0].Mode != ModeSymlink {
		t.Fatalf("replaced ignored link not captured: %+v %v", safety, err)
	}
}

// TestRewindCraftedTreeCannotEscape feeds Rewind a checkpoint whose tree was
// built by hand: paths with "..", ".git", ".agy-x", a symlink and a file
// under the same name, and links pointing at .git.
func TestRewindCraftedTreeCannotEscape(t *testing.T) {
	requireUnixLinks(t)
	g := testGit(t)
	ctx := testCtx(t)
	ws := canonTempDir(t)
	out, unchanged := outsideDir(t)
	s := openShadowT(t, g, ws)
	writeFile(t, ws, "seed.txt", "seed\n")
	base := checkpointT(t, s, CheckpointOpts{ConversationID: "c"})

	blob := func(content string) string {
		oid, err := s.writeBlobBytes([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return oid
	}
	mktree := func(entries string) string {
		o, err := s.run(ctx, strings.NewReader(entries), "mktree", "--missing", "-z")
		if err != nil {
			t.Fatalf("mktree: %v", err)
		}
		return strings.TrimSpace(string(o))
	}
	payload := blob("pwned\n")
	// git mktree refuses "..", "." and ".git" names, so build nested trees
	// whose names git accepts but Rewind must still refuse or contain.
	gitDirTree := mktree(fmt.Sprintf("100644 blob %s\tconfig\x00", payload))
	stateTree := mktree(fmt.Sprintf("100644 blob %s\tindex\x00", payload))
	evilDir := mktree(fmt.Sprintf("100644 blob %s\tpasswd\x00", payload))
	root := mktree(strings.Join([]string{
		fmt.Sprintf("040000 tree %s\t.GIT", gitDirTree),
		fmt.Sprintf("040000 tree %s\t.Agy-X", stateTree),
		fmt.Sprintf("120000 blob %s\tevil", blob(out)),
		fmt.Sprintf("040000 tree %s\tevil", evilDir),
		fmt.Sprintf("120000 blob %s\tgitlink", blob(".git")),
		fmt.Sprintf("120000 blob %s\tstate", blob(".agy-x/shadow")),
		fmt.Sprintf("100644 blob %s\tseed.txt", blob("seed\n")),
	}, "\x00") + "\x00")
	meta := &checkpointMeta{V: 1, Kind: KindManual, Conversation: "c", CreatedAt: s.now().UTC()}
	msg, _ := buildMessage(meta)
	o, err := s.run(ctx, strings.NewReader(msg), "commit-tree", root, "-p", base.ID, "-F", "-")
	if err != nil {
		t.Fatal(err)
	}
	crafted := strings.TrimSpace(string(o))
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := s.Rewind(ctx, crafted, RewindOpts{})
	if err != nil {
		t.Fatal(err)
	}
	unchanged()
	if exists(ws, ".git/config") || exists(ws, ".GIT/config") {
		t.Fatal("wrote into .git")
	}
	if b, err := os.ReadFile(filepath.Join(ws, ".agy-x", "shadow", "index")); err == nil && string(b) == "pwned\n" {
		t.Fatal("wrote into .agy-x")
	}
	for _, p := range []string{".GIT/config", ".Agy-X/index", "gitlink", "state"} {
		if skippedReason(res, p) == "" {
			t.Errorf("%s not reported as skipped: %+v", p, res.Skipped)
		}
	}
	if fi, err := os.Lstat(filepath.Join(ws, "evil")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("escaping evil link created")
	}
	// The shadow repository still works after the crafted rewind.
	if _, err := s.Checkpoint(ctx, CheckpointOpts{Kind: KindManual}); err != nil {
		t.Fatal(err)
	}
}

func TestLinkTargetUnsafe(t *testing.T) {
	requireUnixLinks(t)
	g := testGit(t)
	ws := canonTempDir(t)
	out := canonTempDir(t)
	s := openShadowT(t, g, ws)
	symlinkT(t, out, ws, "existing-escape")
	cases := map[string]bool{ // target (link at sub/link) -> safe
		"../a.txt":               true,
		"x/y":                    true,
		"..":                     true,
		"../..":                  false,
		out:                      false,
		ws + "/a":                true,
		"../existing-escape/x":   false,
		"../.git/config":         false,
		"../.agy-x/shadow/index": false,
		"../.GIT":                false,
		"":                       false,
		"../" + strings.Repeat("../", 20) + "etc": false,
	}
	for target, safe := range cases {
		reason := s.linkTargetUnsafe("sub/link", target)
		if (reason == "") != safe {
			t.Errorf("linkTargetUnsafe(%q) = %q, want safe=%v", target, reason, safe)
		}
	}
}

func TestValidatePath(t *testing.T) {
	good := []string{"a", "a/b.txt", "dir/.gitignore", ".github/workflows/ci.yml", "x/.agy-x", "con.txt.bak/x", "日本語/ファイル"}
	bad := []string{"", "/abs", "a/", "a//b", "./a", "a/./b", "../a", "a/../b", ".git", "a/.git/config", ".GIT/x", ".g‌it/x", ".agy-x/shadow", ".AGY-X", "a\x00b"}
	for _, p := range good {
		if err := validatePath(p, false); err != nil {
			t.Errorf("validatePath(%q) = %v", p, err)
		}
	}
	for _, p := range bad {
		if err := validatePath(p, false); err == nil {
			t.Errorf("validatePath(%q) accepted", p)
		}
	}
	winBad := []string{"con", "aux.txt", "a/NUL", "COM1.log", "a:b", "x\\y", "trail.", "trail ", ".git.", "git~1/config", "a/.git /b"}
	for _, p := range winBad {
		if err := validatePath(p, true); err == nil {
			t.Errorf("validatePath(%q, windows) accepted", p)
		}
	}
	if err := validatePath("contact/aux_file.txt", true); err != nil {
		t.Errorf("windows false positive: %v", err)
	}
}
