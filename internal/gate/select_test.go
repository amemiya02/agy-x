package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestMatchFilesGlobs(t *testing.T) {
	files := []string{"main.go", "a/b/c.go", "a/b/c_test.go", "web/x.ts", "web/y.tsx", "README.md", "docs/a.md"}
	cases := []struct {
		patterns []string
		want     []string
	}{
		{[]string{"**/*.go"}, []string{"main.go", "a/b/c.go", "a/b/c_test.go"}},
		{[]string{"*.go"}, []string{"main.go"}},
		{[]string{"./**/*.ts", "**/*.tsx"}, []string{"web/x.ts", "web/y.tsx"}},
		{[]string{"docs/**"}, []string{"docs/a.md"}},
		{[]string{"**/*_test.go"}, []string{"a/b/c_test.go"}},
		{[]string{"**/*.rs"}, nil},
	}
	for _, c := range cases {
		got, err := matchFiles(c.patterns, files)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: got %v want %v", c.patterns, got, c.want)
		}
	}
	if _, err := matchFiles([]string{"a/[b"}, files); err == nil {
		t.Fatal("invalid pattern accepted")
	}
}

func TestSelectChecks(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module m\n")
	checks := []config.GateCheck{
		{Name: "go", Match: []string{"**/*.go"}, RequireFile: "go.mod", Command: "go vet {packages}"},
		{Name: "ts", Match: []string{"**/*.ts"}, RequireFile: "tsconfig.json", Command: "tsc"},
		{Name: "off", Match: []string{"**/*.go"}, Disabled: true, Command: "x"},
		{Name: "strict-only", Match: []string{"**/*.go"}, Profiles: []string{"strict"}, Command: "x"},
		{Name: "py", Match: []string{"**/*.py"}, Command: "ruff check {files}"},
		{Name: "bad", Match: []string{"[oops"}, Command: "x"},
	}
	names := func(ps []plannedCheck) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.check.Name)
		}
		return out
	}

	// Diff-scoped: only matching, enabled, profile-allowed checks.
	ps, err := selectChecks(checks, "dev", root, []string{"pkg/a.go", "web/b.ts"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(ps); !reflect.DeepEqual(got, []string{"go", "ts", "bad"}) {
		t.Fatalf("selected %v", got)
	}
	if ps[0].skip != "" || !reflect.DeepEqual(ps[0].files, []string{"pkg/a.go"}) {
		t.Fatalf("go: %+v", ps[0])
	}
	if !strings.Contains(ps[1].skip, "require_file tsconfig.json not found") {
		t.Fatalf("ts: %+v", ps[1])
	}
	if !strings.Contains(ps[2].invalid, "invalid match pattern") {
		t.Fatalf("bad: %+v", ps[2])
	}

	// The profile filter admits strict-only under strict; an invalid
	// pattern is always reported.
	ps, _ = selectChecks(checks, "strict", root, []string{"a.go"}, nil)
	if got := names(ps); !reflect.DeepEqual(got, []string{"go", "strict-only", "bad"}) {
		t.Fatalf("strict: %v", got)
	}

	// Only restricts, and reports named checks that cannot run.
	ps, err = selectChecks(checks, "dev", root, []string{"a.go"}, []string{"go", "off", "strict-only", "py"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(ps); !reflect.DeepEqual(got, []string{"go", "off", "strict-only", "py"}) {
		t.Fatalf("only: %v", got)
	}
	for _, p := range ps[1:] {
		if p.skip == "" {
			t.Fatalf("%s should be skipped with a reason", p.check.Name)
		}
	}
	if !strings.Contains(ps[1].skip, "disabled") || !strings.Contains(ps[2].skip, "profile") || !strings.Contains(ps[3].skip, "no files in scope match") {
		t.Fatalf("reasons: %q %q %q", ps[1].skip, ps[2].skip, ps[3].skip)
	}
	if _, err := selectChecks(checks, "dev", root, nil, []string{"go", "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("unknown name: %v", err)
	}
}

func TestResolveScopeNormalizesChanged(t *testing.T) {
	root := tempRoot(t)
	in := Input{Changed: []string{
		"b.go", "./a.go", "a.go", filepath.Join(root, "sub", "c.go"), "../outside.go", "/elsewhere/x.go",
		".git/config", ".agy-x/shadow/x", "sub/../d.go", "", "  ",
	}}
	got, err := resolveScope(context.Background(), root, in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.go", "b.go", "d.go", "sub/c.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestResolveScopeFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := tempRoot(t)
	git(t, repo, "init", "-q")
	writeFile(t, repo, "top.go", "package top\n")
	writeFile(t, repo, "ws/kept.go", "package ws\n")
	writeFile(t, repo, "ws/edited.go", "package ws\n")
	writeFile(t, repo, "ws/gone.go", "package ws\n")
	writeFile(t, repo, ".gitignore", "*.log\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")

	writeFile(t, repo, "top.go", "package top // edited\n")
	writeFile(t, repo, "ws/edited.go", "package ws // edited\n")
	writeFile(t, repo, "ws/new dir/new file.go", "package nd\n")
	writeFile(t, repo, "ws/debug.log", "ignored\n")
	if err := os.Remove(filepath.Join(repo, "ws", "gone.go")); err != nil {
		t.Fatal(err)
	}

	// The gate root is a subdirectory of the repository: paths are relative
	// to it, and changes outside it are dropped.
	got, err := resolveScope(context.Background(), filepath.Join(repo, "ws"), Input{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"edited.go", "gone.go", "new dir/new file.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}

	// All lists every existing, non-ignored project file under the root.
	got, err = resolveScope(context.Background(), filepath.Join(repo, "ws"), Input{All: true})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"edited.go", "kept.go", "new dir/new file.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("all: got %v want %v", got, want)
	}
}

func TestResolveScopeOutsideGit(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "a.go", "package a\n")
	writeFile(t, root, "node_modules/x/y.js", "")
	writeFile(t, root, "sub/b.py", "")
	got, err := resolveScope(context.Background(), root, Input{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.go", "sub/b.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if _, err := resolveScope(context.Background(), root, Input{}); err == nil {
		t.Fatal("nil Changed outside a git repository must be an error")
	}
}

func TestRunAllIgnoresDiffScope(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module m\n")
	writeFile(t, root, "a/x.txt", "")
	writeFile(t, root, "b/y.txt", "")
	writeFile(t, root, "c.md", "")
	out := filepath.Join(root, "out")
	cmd := "printf '%s\\n' {files} > " + out
	cfg := withChecks(defaultConfig(t),
		config.GateCheck{Name: "txt", Match: []string{"**/*.txt"}, Command: cmd},
		config.GateCheck{Name: "needs-cargo", Match: []string{"**/*.md"}, RequireFile: "Cargo.toml", Command: "false"},
	)
	if isWindows() {
		t.Skip("uses POSIX shell syntax")
	}
	// Diff scope with one file: only that file.
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a/x.txt"}, Spec: fullAccessSpec(root)})
	if r.Status != StatusPass || len(r.Checks) != 1 {
		t.Fatalf("diff run\n%s", dump(r))
	}
	if b, _ := os.ReadFile(out); string(b) != "a/x.txt\n" {
		t.Fatalf("diff files %q", b)
	}
	// All: every matching file; require_file still gates needs-cargo.
	r = mustRun(t, Input{Root: root, Config: cfg, All: true, Spec: fullAccessSpec(root)})
	if b, _ := os.ReadFile(out); string(b) != "a/x.txt\nb/y.txt\n" {
		t.Fatalf("all files %q", b)
	}
	if c := findCheck(t, r, "needs-cargo"); c.Status != StatusSkipped || !strings.Contains(c.Reason, "Cargo.toml") {
		t.Fatalf("needs-cargo\n%s", dump(r))
	}
	if r.Status != StatusPass || !reflect.DeepEqual(r.Files, []string{"a/x.txt", "b/y.txt", "c.md"}) {
		t.Fatalf("all run\n%s", dump(r))
	}
}

func TestRunOnlyAndProfiles(t *testing.T) {
	if isWindows() {
		t.Skip("uses POSIX shell syntax")
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "")
	cfg := withChecks(defaultConfig(t),
		config.GateCheck{Name: "one", Match: []string{"*.txt"}, Command: "true"},
		config.GateCheck{Name: "two", Match: []string{"*.txt"}, Command: "false"},
		config.GateCheck{Name: "ci", Match: []string{"*.txt"}, Profiles: []string{"ci"}, Command: "false"},
	)
	r := mustRun(t, Input{Root: root, Config: cfg, Profile: "dev", Changed: []string{"a.txt"}, Only: []string{"one"}, Spec: fullAccessSpec(root)})
	if r.Status != StatusPass || len(r.Checks) != 1 || r.Checks[0].Name != "one" {
		t.Fatalf("only\n%s", dump(r))
	}
	r = mustRun(t, Input{Root: root, Config: cfg, Profile: "dev", Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if r.Status != StatusFail || len(r.Checks) != 2 {
		t.Fatalf("dev\n%s", dump(r))
	}
	r = mustRun(t, Input{Root: root, Config: cfg, Profile: "ci", Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if len(r.Checks) != 3 {
		t.Fatalf("ci\n%s", dump(r))
	}
}
