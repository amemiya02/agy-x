package worktree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	valid := []string{"a", "0", "feat-1", "x.y_z", "fix.login-2", strings.Repeat("a", 49), "console", "nul1"}
	for _, n := range valid {
		if err := validateName(n); err != nil {
			t.Errorf("validateName(%q) = %v, want nil", n, err)
		}
	}
	invalid := []string{
		"", "A", "Feat", "-a", ".a", "_a", "a..b", "a.lock", "a.", "a/b", `a\b`, "a b", "a:b", "a~b", "a^b", "a@{b",
		strings.Repeat("a", 50), "con", "nul.txt", "com1", "lpt9.x", "aux",
	}
	for _, n := range invalid {
		err := validateName(n)
		if err == nil {
			t.Errorf("validateName(%q) = nil, want error", n)
			continue
		}
		wantErr(t, err, ErrInvalidName)
	}
}

func TestCleanRelPath(t *testing.T) {
	// Abs adds the current drive on Windows, where \repo is not absolute.
	root, err := filepath.Abs(filepath.FromSlash("/repo/wt"))
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := filepath.Abs(filepath.FromSlash("/elsewhere/x"))
	if err != nil {
		t.Fatal(err)
	}
	ok := map[string]string{
		"":                                  "",
		".":                                 "",
		"a.txt":                             "a.txt",
		"dir/b.txt":                         "dir/b.txt",
		"dir/../c.txt":                      "c.txt",
		"./dir//d.txt":                      "dir/d.txt",
		".gitignore":                        ".gitignore",
		".github/workflow":                  ".github/workflow",
		filepath.Join(root, "dir", "e.txt"): "dir/e.txt",
	}
	for in, want := range ok {
		got, err := cleanRelPath(root, in)
		if err != nil || got != want {
			t.Errorf("cleanRelPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"..", "../x", "dir/../../x", ".git", ".git/config", ".GIT/hooks/x", "a\x00b", "a\nb",
		"sub/.git/config", ".git./config", ".git /x", "GIT~1/config",
		elsewhere, filepath.Join(root, "..", "other")}
	for _, in := range bad {
		if got, err := cleanRelPath(root, in); err == nil {
			t.Errorf("cleanRelPath(%q) = %q, want error", in, got)
		}
	}
}

func TestLayoutRefusesEscapes(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	for _, dir := range []string{"..", "../outside", ".git/worktrees-x", "a/.git/b", ".git./x", "GIT~1", ".", filepath.Join(e.repo, ".git", "wts")} {
		cfg := testConfig()
		cfg.Worktree.Dir = dir
		_, err := e.m.Create(ctx, cfg, e.repo, "x", "", "", "")
		wantErr(t, err, ErrInvalidPath)
	}
	if _, err := os.Lstat(filepath.Join(e.repo, ".git", "wts")); err == nil {
		t.Fatal("a directory was created inside .git")
	}
	cfg := testConfig()
	cfg.Worktree.BranchPrefix = ""
	_, err := e.m.Create(ctx, cfg, e.repo, "x", "", "", "")
	wantErr(t, err, ErrInvalidName)
	cfg = testConfig()
	cfg.Worktree.BranchPrefix = "bad..prefix/"
	_, err = e.m.Create(ctx, cfg, e.repo, "x", "", "", "")
	wantErr(t, err, ErrInvalidName)
}

func TestLayoutSymlinkEscape(t *testing.T) {
	skipOnWindows(t, "symlink creation needs privileges on Windows")
	e := newEnv(t)
	ctx := testCtx(t)
	outside := canonTemp(t)
	// .agy-x is a symlink pointing outside the repository.
	if err := os.Symlink(outside, filepath.Join(e.repo, ".agy-x")); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.Create(ctx, e.cfg, e.repo, "esc", "", "", "")
	wantErr(t, err, ErrInvalidPath)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("Create wrote outside the repository: %v", entries)
	}
	if _, err := e.m.Get(ctx, e.repo, "esc"); err == nil {
		t.Fatal("a record was left behind")
	}

	// A symlinked component that stays inside the repository is fine.
	if err := os.Remove(filepath.Join(e.repo, ".agy-x")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.repo, "real-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.repo, "real-dir"), filepath.Join(e.repo, "linked")); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Worktree.Dir = "linked/wts"
	w, err := e.m.Create(ctx, cfg, e.repo, "inside", "", "", "")
	if err != nil {
		t.Fatalf("Create through an inside symlink: %v", err)
	}
	if want := filepath.Join(e.repo, "real-dir", "wts", "inside"); w.Path != want {
		t.Fatalf("Path = %s, want %s", w.Path, want)
	}

	// A pre-existing symlink at the worktree path itself is refused.
	if err := os.Symlink(outside, filepath.Join(e.repo, "real-dir", "wts", "trap")); err != nil {
		t.Fatal(err)
	}
	_, err = e.m.Create(ctx, cfg, e.repo, "trap", "", "", "")
	wantErr(t, err, ErrExists)
}

func TestLayoutAbsoluteDir(t *testing.T) {
	e := newEnv(t)
	cfg := testConfig()
	cfg.Worktree.Dir = filepath.Join(canonTemp(t), "wts")
	w, err := e.m.Create(testCtx(t), cfg, e.repo, "abs", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if w.Path != filepath.Join(cfg.Worktree.Dir, "abs") {
		t.Fatalf("Path = %s", w.Path)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Worktree.Dir, ".gitignore")); err == nil {
		t.Fatal("a .gitignore was written outside the repository")
	}
	if st := e.git(e.repo, "status", "--porcelain"); st != "" {
		t.Fatalf("main status not clean: %q", st)
	}
}
