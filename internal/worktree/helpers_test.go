package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/vcs"
)

func TestMain(m *testing.M) {
	// The Linux Landlock backend re-executes the current binary as
	// `<bin> sbx ...`; gate checks in these tests go through it.
	if len(os.Args) > 1 && os.Args[1] == "sbx" {
		os.Exit(sandbox.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Keep agy-x state, agy-x configuration and git's global configuration
	// away from the developer's.
	dir, err := os.MkdirTemp("", "agyx-worktree-test-")
	if err != nil {
		panic(err)
	}
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	home := filepath.Join(dir, "home")
	for _, d := range []string{home, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			panic(err)
		}
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv(paths.EnvDataDir, filepath.Join(dir, "data"))
	os.Setenv(config.EnvConfig, filepath.Join(dir, "no-global.toml"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// tenv is one test environment: a repository, a store and a Manager.
type tenv struct {
	t    *testing.T
	g    *vcs.Git
	st   *store.Store
	m    *Manager
	cfg  *config.Config
	repo string // canonical main worktree
	home string // HOME (git global config) for this test
}

func testCtx(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func canonTemp(t testing.TB) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// testConfig is the built-in configuration with cheap, portable gate checks
// (exit 0 / exit 3 work in sh, PowerShell and cmd).
func testConfig() *config.Config {
	cfg := config.Defaults()
	cfg.Gate.Checks = []config.GateCheck{
		{Name: "ok", Match: []string{"**"}, Command: "exit 0"},
		{Name: "bad", Match: []string{"**"}, Command: "exit 3"},
	}
	cfg.Worktree.VerifyChecks = nil
	return cfg
}

func newEnv(t *testing.T) *tenv {
	t.Helper()
	g, err := vcs.FindGit()
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	home := canonTemp(t)
	g.Env = append(g.Env, "HOME="+home, "USERPROFILE="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	ctx := testCtx(t)
	st, err := store.Open(ctx, filepath.Join(canonTemp(t), "agy-x.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &tenv{t: t, g: g, st: st, cfg: testConfig(), home: home}
	e.m = New(st, g, nil)
	e.repo = canonTemp(t)
	e.git(e.repo, "init", "-q", "-b", "main")
	// Git for Windows enables core.autocrlf system-wide; the tests compare
	// checked-out bytes, so the repository keeps them as written.
	e.git(e.repo, "config", "core.autocrlf", "false")
	e.write(e.repo, "README.md", "hello\n")
	e.write(e.repo, "a.txt", "line1\nline2\nline3\n")
	e.write(e.repo, "other.txt", "other\n")
	e.git(e.repo, "add", "-A")
	e.git(e.repo, "commit", "-q", "-m", "init")
	return e
}

// git runs git with a test identity and fails the test on error.
func (e *tenv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := e.gitErr(dir, args...)
	if err != nil {
		e.t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return out
}

func (e *tenv) gitErr(dir string, args ...string) (string, error) {
	full := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
	out, err := e.g.Run(context.Background(), dir, full...)
	return strings.TrimSpace(string(out)), err
}

func (e *tenv) write(root, rel, content string) {
	e.t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) read(root, rel string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *tenv) create(name, task string) Worktree {
	e.t.Helper()
	w, err := e.m.Create(testCtx(e.t), e.cfg, e.repo, name, "", task, "conv-"+name)
	if err != nil {
		e.t.Fatalf("Create %s: %v", name, err)
	}
	return w
}

func (e *tenv) get(name string) Worktree {
	e.t.Helper()
	w, err := e.m.Get(testCtx(e.t), e.repo, name)
	if err != nil {
		e.t.Fatalf("Get %s: %v", name, err)
	}
	return w
}

func (e *tenv) spec(w Worktree) sandbox.Spec {
	e.t.Helper()
	spec, err := sandbox.SpecFor(e.cfg, "", e.repo, w.Path, "")
	if err != nil {
		e.t.Fatalf("SpecFor: %v", err)
	}
	return checkSpec(spec)
}

// checkSpec runs the checks of these tests, which are about merge
// semantics, without the sandbox where none is usable (Windows today):
// there gate refuses to run a sandboxed check at all.
func checkSpec(spec sandbox.Spec) sandbox.Spec {
	if !sandbox.Probe().Available {
		spec.Mode = config.SandboxFullAccess
	}
	return spec
}

// verify runs Verify with the given checks and requires a gate result.
func (e *tenv) verify(w Worktree, checks ...string) gate.Result {
	e.t.Helper()
	res, err := e.m.Verify(testCtx(e.t), e.cfg, e.repo, w.Name, checks, e.spec(w))
	if err != nil {
		e.t.Fatalf("Verify %s: %v", w.Name, err)
	}
	return res
}

func (e *tenv) head(dir string) string { return e.git(dir, "rev-parse", "HEAD") }

// repoState captures everything a merge or preflight could change in the
// main worktree.
type repoState struct {
	head, status, index string
	files               map[string]string
	gitFiles            []string
}

func (e *tenv) state() repoState {
	e.t.Helper()
	s := repoState{
		head:   e.head(e.repo),
		status: e.git(e.repo, "status", "--porcelain=v1", "--untracked-files=all"),
		index:  e.git(e.repo, "ls-files", "-s"),
		files:  map[string]string{},
	}
	err := filepath.WalkDir(e.repo, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.repo, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if rel == ".git" || rel == ".agy-x" {
			return filepath.SkipDir
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			s.files[rel] = "d"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		perm := info.Mode().Perm()
		if runtime.GOOS == "windows" {
			perm = 0
		}
		s.files[rel] = hex.EncodeToString(sum[:]) + ":" + perm.String()
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "AUTO_MERGE", "SQUASH_MSG", "index.lock"} {
		if _, err := os.Lstat(filepath.Join(e.repo, ".git", f)); err == nil {
			s.gitFiles = append(s.gitFiles, f)
		}
	}
	return s
}

func (e *tenv) assertState(want repoState) {
	e.t.Helper()
	got := e.state()
	if got.head != want.head {
		e.t.Errorf("HEAD = %s, want %s", got.head, want.head)
	}
	if got.status != want.status {
		e.t.Errorf("status:\n%s\nwant:\n%s", got.status, want.status)
	}
	if got.index != want.index {
		e.t.Errorf("index changed:\n%s\nwant:\n%s", got.index, want.index)
	}
	var diffs []string
	for k, v := range want.files {
		if w, ok := got.files[k]; !ok {
			diffs = append(diffs, "-"+k)
		} else if w != v {
			diffs = append(diffs, "~"+k)
		}
	}
	for k := range got.files {
		if _, ok := want.files[k]; !ok {
			diffs = append(diffs, "+"+k)
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		e.t.Errorf("files differ: %v", diffs)
	}
	if strings.Join(got.gitFiles, ",") != strings.Join(want.gitFiles, ",") {
		e.t.Errorf("git state files = %v, want %v", got.gitFiles, want.gitFiles)
	}
}

func wantErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want %v", err, target)
	}
}

func skipOnWindows(t *testing.T, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(why)
	}
}

// writeHook writes an executable POSIX shell hook that records its name.
func writeHook(t *testing.T, dir, name, marker string, exit int) {
	t.Helper()
	body := "#!/bin/sh\necho " + name + " >> '" + marker + "'\nexit " + string(rune('0'+exit)) + "\n"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
