package vcs

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFindGitAndVersion(t *testing.T) {
	g := testGit(t)
	if !filepath.IsAbs(g.Bin) {
		t.Fatalf("Bin not absolute: %q", g.Bin)
	}
	v, err := g.Version(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	pv, err := parseVersion(v)
	if err != nil {
		t.Fatalf("parseVersion(%q): %v", v, err)
	}
	if !pv.atLeast(2, 0) {
		t.Fatalf("implausible version %v", pv)
	}
}

func TestParseVersion(t *testing.T) {
	cases := map[string]gitVersion{
		"2.54.0":           {2, 54, 0},
		"2.45.1.windows.1": {2, 45, 1},
		"2.39.3":           {2, 39, 3},
		"2.40.0.rc1":       {2, 40, 0},
		"2.38":             {2, 38, 0},
	}
	for in, want := range cases {
		got, err := parseVersion(in)
		if err != nil || got != want {
			t.Errorf("parseVersion(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := parseVersion("garbage"); err == nil {
		t.Error("expected error for garbage")
	}
	if !(gitVersion{2, 38, 0}).atLeast(2, 38) || (gitVersion{2, 37, 9}).atLeast(2, 38) || !(gitVersion{3, 0, 0}).atLeast(2, 38) {
		t.Error("atLeast comparison wrong")
	}
}

func TestSanitizeEnv(t *testing.T) {
	in := []string{
		"PATH=/bin", "GIT_DIR=/evil", "GIT_WORK_TREE=/evil", "GIT_INDEX_FILE=/evil/index",
		"GIT_OBJECT_DIRECTORY=/x", "GIT_ALTERNATE_OBJECT_DIRECTORIES=/y", "GIT_CONFIG_PARAMETERS='a.b=c'",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/evil",
		"GIT_NAMESPACE=ns", "GIT_PREFIX=sub/", "GIT_CEILING_DIRECTORIES=/home", "HOME=/home/u", "malformed",
	}
	got := SanitizeEnv(in)
	want := []string{"PATH=/bin", "GIT_CEILING_DIRECTORIES=/home", "HOME=/home/u"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SanitizeEnv = %v, want %v", got, want)
	}
}

func TestRunIgnoresInheritedGitDir(t *testing.T) {
	g := testGit(t)
	repo := newUserRepo(t, g)
	bogus := t.TempDir()
	g.Env = append(g.Env, "GIT_DIR="+bogus, "GIT_WORK_TREE="+bogus, "GIT_INDEX_FILE="+filepath.Join(bogus, "idx"))
	top, err := g.Toplevel(testCtx(t), repo)
	if err != nil {
		t.Fatal(err)
	}
	if top != repo {
		t.Fatalf("Toplevel = %q, want %q", top, repo)
	}
}

func TestRunErrorIsGitError(t *testing.T) {
	g := testGit(t)
	_, err := g.Run(testCtx(t), t.TempDir(), "rev-parse", "--verify", "definitely-not-a-ref")
	var ge *GitError
	if !errors.As(err, &ge) {
		t.Fatalf("want *GitError, got %T %v", err, err)
	}
	if ge.ExitCode == 0 || ge.Stderr == "" || len(ge.Args) == 0 {
		t.Fatalf("incomplete GitError: %+v", ge)
	}
}

func TestRepoHelpers(t *testing.T) {
	g := testGit(t)
	ctx := testCtx(t)
	repo := newUserRepo(t, g)
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	top, err := g.Toplevel(ctx, sub)
	if err != nil || top != repo {
		t.Fatalf("Toplevel = %q, %v", top, err)
	}
	head, err := g.HeadOID(ctx, repo)
	if err != nil || !isHexOID(head) {
		t.Fatalf("HeadOID = %q, %v", head, err)
	}
	br, err := g.CurrentBranch(ctx, repo)
	if err != nil || br != "main" {
		t.Fatalf("CurrentBranch = %q, %v", br, err)
	}
	gitT(t, g, repo, "checkout", "-q", "--detach")
	if br, err := g.CurrentBranch(ctx, repo); err != nil || br != "" {
		t.Fatalf("detached CurrentBranch = %q, %v", br, err)
	}
	empty := canonTempDir(t)
	gitT(t, g, empty, "init", "-q")
	if _, err := g.HeadOID(ctx, empty); !errors.Is(err, ErrNoCommits) {
		t.Fatalf("unborn HeadOID err = %v", err)
	}
	if br, err := g.CurrentBranch(ctx, empty); err != nil || br != "main" {
		t.Fatalf("unborn CurrentBranch = %q, %v", br, err)
	}
	notRepo := canonTempDir(t)
	if _, err := g.Toplevel(ctx, notRepo); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Toplevel outside repo err = %v", err)
	}
	if d, err := g.CommonGitDir(ctx, notRepo); err != nil || d != "" {
		t.Fatalf("CommonGitDir outside repo = %q, %v", d, err)
	}
}

func TestChangedFiles(t *testing.T) {
	g := testGit(t)
	repo := newUserRepo(t, g)
	writeFile(t, repo, ".gitignore", "*.log\n")
	writeFile(t, repo, "keep.txt", "k\n")
	writeFile(t, repo, "old name.txt", "o\n")
	writeFile(t, repo, "gone.txt", "g\n")
	gitT(t, g, repo, "add", ".")
	gitT(t, g, repo, "commit", "-q", "-m", "files")

	writeFile(t, repo, "README.md", "changed\n")           // unstaged modification
	writeFile(t, repo, "staged.txt", "s\n")                // staged addition
	gitT(t, g, repo, "add", "staged.txt")                  //
	gitT(t, g, repo, "mv", "old name.txt", "new näme.txt") // staged rename
	removeT(t, repo, "gone.txt")                           // unstaged deletion
	writeFile(t, repo, "dir/untracked file.txt", "u\n")    // untracked in a new dir
	writeFile(t, repo, "debug.log", "ignored\n")           // ignored

	got, err := g.ChangedFiles(testCtx(t), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"README.md", "dir/untracked file.txt", "gone.txt", "new näme.txt", "old name.txt", "staged.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ChangedFiles = %q\nwant %q", got, want)
	}
}

func TestParseStatusZ(t *testing.T) {
	out := []byte("R  new\x00old\x00 M a\x00?? b c\x00C  copy\x00src\x00")
	got, err := parseStatusZ(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b c", "copy", "new", "old"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
	if _, err := parseStatusZ([]byte("R  new\x00")); err == nil {
		t.Fatal("expected error on truncated rename")
	}
}

func TestEnsureExcluded(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(gitDir, "info", "exclude")
	if err := os.WriteFile(p, []byte("# comment\n*.tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := EnsureExcluded(gitDir, ".agy-x/"); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	if string(b) != "# comment\n*.tmp\n.agy-x/\n" {
		t.Fatalf("exclude = %q", b)
	}
	fresh := t.TempDir()
	if err := EnsureExcluded(fresh, "x/"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh, "info", "exclude")); string(b) != "x/\n" {
		t.Fatalf("fresh exclude = %q", b)
	}
	if err := EnsureExcluded(fresh, "a\nb"); err == nil {
		t.Fatal("multi-line pattern accepted")
	}
}

func TestGitErrorMessageSkipsConfigArgs(t *testing.T) {
	e := &GitError{Args: []string{"-c", "a=b", "-c", "c=d", "add", "-A"}, Stderr: "fatal: boom\n", ExitCode: 128}
	if msg := e.Error(); !strings.Contains(msg, "git add -A") || !strings.Contains(msg, "fatal: boom") || strings.Contains(msg, "a=b") {
		t.Fatalf("message %q", msg)
	}
}
