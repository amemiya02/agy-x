package sandbox

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func specConfig(t *testing.T) *config.Config {
	t.Helper()
	isolateDataDir(t)
	cfg := testConfig(t)
	cfg.Sandbox.DenyWrite = []string{".git/hooks", ".git/config", ".agy-x/shadow", "agy-x.toml"}
	return cfg
}

func mkdirs(t *testing.T, ds ...string) {
	t.Helper()
	for _, d := range ds {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSpecForWorkspaceWrite(t *testing.T) {
	cfg := specConfig(t)
	base := tempDir(t)
	ws := filepath.Join(base, "ws")
	cache := filepath.Join(base, "cache")
	mkdirs(t, filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, "sub"), cache, filepath.Join(base, "shared"))
	secret := filepath.Join(base, "secret")
	mustWrite(t, filepath.Join(secret, "key"), "k")
	t.Setenv("AGYX_TEST_CACHE", cache)
	cfg.Sandbox.ExtraWritable = []string{"$AGYX_TEST_CACHE", "", "$AGYX_TEST_UNSET_VAR"}
	cfg.Sandbox.WritableRoots = []string{"../shared"}
	cfg.Sandbox.DenyRead = []string{secret, filepath.Join(base, "missing-secret"), "relative/ignored"}

	spec, err := SpecFor(cfg, config.ProfileDev, ws, "", "sub")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Mode != config.SandboxWorkspaceWrite || spec.Workspace != ws || spec.Cwd != filepath.Join(ws, "sub") {
		t.Fatalf("spec %+v", spec)
	}
	wantRoots := []string{ws, filepath.Join(base, "shared"), cache}
	if strings.Join(spec.WritableRoots, "|") != strings.Join(wantRoots, "|") {
		t.Fatalf("roots %q, want %q", spec.WritableRoots, wantRoots)
	}
	for _, p := range []string{
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, ".git", "config"), // missing, but .git exists
		filepath.Join(ws, ".agy-x"),         // mandatory even when missing
		filepath.Join(ws, "agy-x.toml"),     // mandatory even when missing
	} {
		if !contains(spec.ReadOnly, p) {
			t.Errorf("ReadOnly lacks %s: %q", p, spec.ReadOnly)
		}
	}
	// Relative deny_write entries apply to every root, but only where their
	// parent exists.
	if !contains(spec.ReadOnly, filepath.Join(cache, "agy-x.toml")) {
		t.Errorf("deny_write not resolved against the extra root: %q", spec.ReadOnly)
	}
	for _, p := range spec.ReadOnly {
		if strings.HasPrefix(p, filepath.Join(cache, ".git")) {
			t.Errorf("deny_write entry %s protected although its parent is missing", p)
		}
	}
	if strings.Join(spec.DenyRead, "|") != secret {
		t.Fatalf("DenyRead %q", spec.DenyRead)
	}
	if err := spec.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSpecForMissingParentSkipped(t *testing.T) {
	cfg := specConfig(t)
	ws := filepath.Join(tempDir(t), "ws")
	mkdirs(t, ws)
	spec, err := SpecFor(cfg, config.ProfileDev, ws, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range spec.ReadOnly {
		if strings.Contains(p, ".git") {
			t.Fatalf("protected %s before .git exists (breaks git init): %q", p, spec.ReadOnly)
		}
	}
	if !contains(spec.ReadOnly, filepath.Join(ws, ".agy-x")) || !contains(spec.ReadOnly, filepath.Join(ws, "agy-x.toml")) {
		t.Fatalf("mandatory entries missing: %q", spec.ReadOnly)
	}
}

func TestSpecForReadOnlyAndErrors(t *testing.T) {
	cfg := specConfig(t)
	ws := filepath.Join(tempDir(t), "ws")
	mkdirs(t, ws)
	spec, err := SpecFor(cfg, config.ProfileReadOnly, ws, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Mode != config.SandboxReadOnly || len(spec.WritableRoots) != 0 || len(spec.ReadOnly) != 0 {
		t.Fatalf("read-only spec %+v", spec)
	}
	if _, err := SpecFor(cfg, "no-such-profile", ws, "", ""); err == nil || !strings.Contains(err.Error(), `unknown profile "no-such-profile"`) {
		t.Fatalf("unknown profile: %v", err)
	}
	if _, err := SpecFor(cfg, "", filepath.Join(ws, "missing"), "", ""); err == nil {
		t.Fatal("missing workspace accepted")
	}
	if _, err := SpecFor(nil, "", ws, "", ""); err == nil {
		t.Fatal("nil config accepted")
	}
	if runtime.GOOS != "windows" {
		bad := specConfig(t)
		bad.Sandbox.ExtraWritable = []string{"/"}
		if _, err := SpecFor(bad, config.ProfileDev, ws, "", ""); err == nil {
			t.Fatal("filesystem root accepted as a writable root")
		}
	}
	cfg.Profiles["broken"] = config.Profile{Sandbox: "bogus"}
	if _, err := SpecFor(cfg, "broken", ws, "", ""); err == nil {
		t.Fatal("invalid sandbox mode accepted")
	}
}

func TestSpecForWorktree(t *testing.T) {
	cfg := specConfig(t)
	base := tempDir(t)
	ws := filepath.Join(base, "repo")
	common := filepath.Join(ws, ".git")
	gitdir := filepath.Join(common, "worktrees", "feature")
	wt := filepath.Join(ws, ".agy-x", "worktrees", "feature")
	mkdirs(t, filepath.Join(common, "objects"), filepath.Join(common, "refs"), filepath.Join(common, "logs"), filepath.Join(common, "hooks"), gitdir, wt)
	mustWrite(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
	mustWrite(t, filepath.Join(gitdir, "commondir"), "../..\n")
	mustWrite(t, filepath.Join(gitdir, "gitdir"), filepath.Join(wt, ".git")+"\n")
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+gitdir+"\n")

	spec, err := SpecFor(cfg, config.ProfileDev, ws, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Workspace != ws || spec.Cwd != wt || spec.WritableRoots[0] != wt {
		t.Fatalf("worktree spec %+v", spec)
	}
	for _, r := range []string{gitdir, filepath.Join(common, "objects"), filepath.Join(common, "refs"), filepath.Join(common, "logs")} {
		if !contains(spec.WritableRoots, r) {
			t.Errorf("WritableRoots lacks %s: %q", r, spec.WritableRoots)
		}
	}
	for _, r := range spec.WritableRoots {
		if r == common || r == ws || strings.HasPrefix(r, filepath.Join(common, "hooks")) {
			t.Errorf("worktree mode exposes %s", r)
		}
	}
	for _, p := range []string{
		filepath.Join(gitdir, "config.worktree"),
		filepath.Join(gitdir, "commondir"),
		filepath.Join(gitdir, "gitdir"),
		filepath.Join(wt, ".git"),
		filepath.Join(wt, "agy-x.toml"),
		filepath.Join(wt, ".agy-x"),
	} {
		if !contains(spec.ReadOnly, p) {
			t.Errorf("ReadOnly lacks %s: %q", p, spec.ReadOnly)
		}
	}
	for _, p := range spec.ReadOnly {
		if strings.HasSuffix(p, "config.worktree") && p != filepath.Join(gitdir, "config.worktree") {
			t.Errorf("config.worktree protected outside the private git dir: %s", p)
		}
		if !withinAny(spec.WritableRoots, p) {
			t.Errorf("ReadOnly entry %s is not inside a writable root", p)
		}
	}
	// The workspace itself (and its .agy-x state) is not writable at all.
	if withinAny(spec.WritableRoots, filepath.Join(ws, ".agy-x", "shadow")) || withinAny(spec.WritableRoots, filepath.Join(ws, "agy-x.toml")) {
		t.Error("workspace state writable in worktree mode")
	}
	// deny_write entries are not resolved inside git metadata roots.
	for _, p := range spec.ReadOnly {
		if strings.HasPrefix(p, filepath.Join(gitdir, ".git")) {
			t.Errorf("deny_write resolved inside the git dir: %s", p)
		}
	}
}

func TestPinTargetsAndStateDirs(t *testing.T) {
	ws := filepath.Join(tempDir(t), "ws")
	mkdirs(t, filepath.Join(ws, "a", "b"))
	spec := Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     ws,
		WritableRoots: []string{ws},
		ReadOnly:      []string{filepath.Join(ws, "a", "b", "c"), filepath.Join(ws, ".agy-x"), filepath.Join(ws, "x", ".agy-x")},
	}
	pins := pinTargets(spec)
	if strings.Join(pins, "|") != filepath.Join(ws, "a")+"|"+filepath.Join(ws, "a", "b") {
		t.Fatalf("pins %q", pins)
	}
	ensureWorkspaceStateDirs(spec)
	if fi, err := os.Stat(filepath.Join(ws, ".agy-x")); err != nil || !fi.IsDir() {
		t.Fatalf(".agy-x not created: %v", err)
	}
	if exists(filepath.Join(ws, "x")) {
		t.Fatal("state dir created below a non-root directory")
	}
	spec.Mode = config.SandboxReadOnly
	other := filepath.Join(tempDir(t), "ro")
	mkdirs(t, other)
	spec.WritableRoots = []string{other}
	spec.ReadOnly = []string{filepath.Join(other, ".agy-x")}
	ensureWorkspaceStateDirs(spec)
	if exists(filepath.Join(other, ".agy-x")) {
		t.Fatal("read-only mode must not create files")
	}
}

func TestSpecValidate(t *testing.T) {
	// A rooted path without a drive is not absolute on Windows.
	root := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		root = `C:\`
	}
	ok := Spec{Mode: config.SandboxWorkspaceWrite, WritableRoots: []string{filepath.Join(root, "ws")}}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []Spec{
		{Mode: "bogus"},
		{Mode: config.SandboxWorkspaceWrite, WritableRoots: []string{"relative"}},
		{Mode: config.SandboxWorkspaceWrite, ReadOnly: []string{root + "a\x00b"}},
		{Mode: config.SandboxWorkspaceWrite, WritableRoots: []string{root}},
	} {
		if err := s.validate(); err == nil {
			t.Errorf("validate(%+v) succeeded", s)
		}
	}
}

func TestShellArgv(t *testing.T) {
	if got := posixShellArgv("echo hi", ""); strings.Join(got, " ") != "/bin/sh -c echo hi" {
		t.Fatalf("default shell %q", got)
	}
	for _, bad := range []string{"fish", "/usr/bin/fish", "relative/bash", "/nonexistent/bash"} {
		if got := posixShellArgv("x", bad); got[0] != "/bin/sh" {
			t.Errorf("$SHELL=%s accepted: %q", bad, got)
		}
	}
	if runtime.GOOS != "windows" {
		if sh, err := filepath.EvalSymlinks("/bin/bash"); err == nil && filepath.Base(sh) == "bash" {
			if got := posixShellArgv("x", sh); got[0] != sh {
				t.Errorf("$SHELL=%s rejected: %q", sh, got)
			}
		}
	}
	cases := map[string][]string{
		"":               {"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "c"},
		"powershell":     {"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "c"},
		"PWSH.EXE":       {"pwsh.exe", "-NoProfile", "-NonInteractive", "-Command", "c"},
		"cmd":            {"cmd.exe", "/d", "/s", "/c", "c"},
		" Cmd.exe ":      {"cmd.exe", "/d", "/s", "/c", "c"},
		"something-else": {"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "c"},
	}
	for in, want := range cases {
		if got := windowsShellArgv("c", in); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("windowsShellArgv(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ShellArgv("x", "cmd"); runtime.GOOS != "windows" && got[1] != "-c" {
		t.Errorf("ShellArgv on POSIX %q", got)
	}
}

// A worktree's git dir is a writable root only when it is a real directory
// under a worktrees directory and its gitdir file points back at the
// worktree; the shared directories only under a real git dir at the git
// dir's grandparent, and when they are real directories. Links, a rewritten
// commondir and a forged gitdir file in the main .git gain nothing, and the
// worktree's .git and every git root's hooks and config stay read-only.
func TestWorktreeGitRootsSkipLinks(t *testing.T) {
	base := tempDir(t)
	repo := filepath.Join(base, "repo")
	common := filepath.Join(repo, ".git")
	gd := filepath.Join(common, "worktrees", "wt")
	wt := filepath.Join(base, "wt")
	elsewhere := filepath.Join(base, "home")
	mkdirs(t, gd, wt, filepath.Join(common, "objects"), filepath.Join(common, "logs"), filepath.Join(common, "hooks"), filepath.Join(elsewhere, "refs"), filepath.Join(elsewhere, "logs"))
	if err := os.Symlink(filepath.Join(elsewhere, "refs"), filepath.Join(common, "refs")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	mustWrite(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+gd+"\n")
	mustWrite(t, filepath.Join(gd, "gitdir"), filepath.Join(wt, ".git")+"\n")
	mustWrite(t, filepath.Join(gd, "commondir"), "../..\n")
	want := []string{gd, filepath.Join(common, "objects"), filepath.Join(common, "logs")}
	if got := worktreeGitRoots(wt); !reflect.DeepEqual(got, want) {
		t.Fatalf("worktreeGitRoots = %q, want %q", got, want)
	}
	// Relative pointers, as worktree.useRelativePaths writes them.
	mustWrite(t, filepath.Join(gd, "gitdir"), "../../../../wt/.git\n")
	if got := worktreeGitRoots(wt); !reflect.DeepEqual(got, want) {
		t.Fatalf("with relative pointers: %q, want %q", got, want)
	}
	// A commondir pointing elsewhere: only the git dir.
	mustWrite(t, filepath.Join(gd, "commondir"), elsewhere+"\n")
	if got := worktreeGitRoots(wt); !reflect.DeepEqual(got, []string{gd}) {
		t.Fatalf("with a rewritten commondir: %q", got)
	}
	mustWrite(t, filepath.Join(gd, "commondir"), "../..\n")
	if err := os.Rename(gd, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	noRoots := func(what string) {
		t.Helper()
		if got := worktreeGitRoots(wt); got != nil {
			t.Fatalf("%s gave roots %q", what, got)
		}
		spec, err := SpecFor(specConfig(t), config.ProfileDev, repo, wt, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(spec.WritableRoots) != 1 || spec.WritableRoots[0] != wt || !contains(spec.ReadOnly, filepath.Join(wt, ".git")) {
			t.Fatalf("%s: writable %q, read-only %q", what, spec.WritableRoots, spec.ReadOnly)
		}
	}
	// The git dir replaced by a link to a directory that does not point
	// back.
	if err := os.Symlink(elsewhere, gd); err != nil {
		t.Fatal(err)
	}
	noRoots("a link to a foreign directory")
	// ... or to the main .git, with a gitdir file forged there (the main
	// checkout can write its .git).
	if err := os.Remove(gd); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../..", gd); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(common, "gitdir"), filepath.Join(wt, ".git")+"\n")
	noRoots("a link to the main .git")
	// ... or the worktree's .git pointing at the main .git itself.
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+common+"\n")
	noRoots("a .git file naming the main .git")
	// A git root's hooks and config are read-only whatever it is.
	if err := os.Remove(gd); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(base, "moved"), gd); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+gd+"\n")
	spec, err := SpecFor(specConfig(t), config.ProfileDev, repo, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(gd, "hooks"), filepath.Join(gd, "config")} {
		if !contains(spec.ReadOnly, p) {
			t.Errorf("ReadOnly lacks %s: %q", p, spec.ReadOnly)
		}
	}
}
