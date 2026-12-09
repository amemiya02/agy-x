package gate

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

// awkward file names: spaces, $, quotes, globs, a leading dash, unicode.
var awkward = []string{"my file$HOME.go", "it's.go", `dq"x.go`, "back`tick`.go", "star*.go", "-rf.go", "äöü.go", "a=b.go", "~tilde.go", "semi;colon.go"}

func TestQuotePOSIXRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shells only")
	}
	shells := []string{"/bin/sh"}
	for _, s := range []string{"/bin/bash", "/bin/zsh", "/bin/dash"} {
		if _, err := os.Stat(s); err == nil {
			shells = append(shells, s)
		}
	}
	q, err := quoteList(shellPOSIX, awkward)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, len(awkward))
	for i, a := range awkward {
		want[i] = a
		if strings.HasPrefix(a, "-") {
			want[i] = "./" + a
		}
	}
	for _, sh := range shells {
		out, err := exec.Command(sh, "-c", "printf '%s\\n' "+q).Output()
		if err != nil {
			t.Fatalf("%s: %v", sh, err)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %q want %q (line %s)", sh, got, want, q)
		}
	}
}

func TestQuoteDialects(t *testing.T) {
	cases := []struct {
		dialect, in, want string
	}{
		{shellPOSIX, "pkg/a.go", "pkg/a.go"},
		{shellPOSIX, "./...", "./..."},
		{shellPOSIX, "my file.go", "'my file.go'"},
		{shellPOSIX, "it's", `'it'\''s'`},
		{shellPOSIX, "$x", "'$x'"},
		{shellPOSIX, "-x.go", "./-x.go"},
		{shellPOSIX, "a=b", "'a=b'"},
		{shellPowerShell, `C:\work\a.go`, `C:\work\a.go`},
		{shellPowerShell, "my file$x.go", "'my file$x.go'"},
		{shellPowerShell, "it's", "'it''s'"},
		{shellPowerShell, "a,b", "'a,b'"},
		{shellPowerShell, "@x", "'@x'"},
		{shellCmd, "my file.go", `"my file.go"`},
		{shellCmd, `C:\w\a.go`, `C:\w\a.go`},
	}
	for _, c := range cases {
		got, err := quoteArg(c.dialect, c.in)
		if err != nil || got != c.want {
			t.Errorf("%s %q: got %q, %v want %q", c.dialect, c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"50%.go", "bang!.go"} {
		if _, err := quoteArg(shellCmd, bad); err == nil {
			t.Errorf("cmd.exe cannot quote %q safely, want an error", bad)
		}
	}
	if windowsDialect("cmd.exe") != shellCmd || windowsDialect("pwsh") != shellPowerShell || windowsDialect("") != shellPowerShell {
		t.Fatal("windows dialect mapping")
	}
}

func TestExpandFilesDirsRoot(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "src/my file$x.py", "")
	writeFile(t, root, "src/b.py", "")
	writeFile(t, root, "top.py", "")
	writeFile(t, root, "{root}.py", "")
	// src/deleted.py and gone/old.py were deleted this turn.
	files := []string{"src/my file$x.py", "src/b.py", "src/deleted.py", "top.py", "gone/old.py", "{root}.py"}
	exp, err := expandCheck("lint {files} -- {dirs} @ {root}", root, shellPOSIX, files)
	if err != nil {
		t.Fatal(err)
	}
	if exp.skip != "" || len(exp.invocations) != 1 {
		t.Fatalf("%+v", exp)
	}
	// A Windows temp dir (backslashes) is quoted like any other argument.
	qroot, err := quoteArg(shellPOSIX, root)
	if err != nil {
		t.Fatal(err)
	}
	want := "lint 'src/my file$x.py' src/b.py top.py '{root}.py' -- . src @ " + qroot
	if got := exp.invocations[0].cmdline; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}

	// Everything deleted: nothing to check.
	exp, err = expandCheck("lint {files}", root, shellPOSIX, []string{"gone/old.py"})
	if err != nil || exp.skip == "" {
		t.Fatalf("%+v %v", exp, err)
	}
	// cmd.exe cannot carry a % file name: the expansion fails instead of
	// running a mangled command.
	writeFile(t, root, "50%.py", "")
	if _, err := expandCheck("lint {files}", root, shellCmd, []string{"50%.py"}); err == nil {
		t.Fatal("want quoting error")
	}
}

// goTree builds a root module with packages, a nested module, testdata and
// a build-constrained directory.
func goTree(t *testing.T) string {
	t.Helper()
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module example.com/root\n\ngo 1.21\n")
	writeFile(t, root, "main.go", "package main\n\nfunc main() {}\n")
	writeFile(t, root, "pkg/a/a.go", "package a\n")
	writeFile(t, root, "pkg/a/a_test.go", "package a\n")
	writeFile(t, root, "pkg/b/b.go", "package b\n")
	writeFile(t, root, "pkg/onlytest/x_test.go", "package onlytest\n")
	writeFile(t, root, "pkg/a/testdata/fixture.go", "package broken {{{\n")
	writeFile(t, root, "_scratch/s.go", "package s\n")
	other := "windows"
	if runtime.GOOS == "windows" {
		other = "linux"
	}
	writeFile(t, root, "pkg/plat/p.go", "//go:build "+other+"\n\npackage plat\n")
	writeFile(t, root, "tools/go.mod", "module example.com/tools\n\ngo 1.21\n")
	writeFile(t, root, "tools/gen/gen.go", "package gen\n")
	writeFile(t, root, "tools/gen/space dir/x.go", "package x\n")
	writeFile(t, root, "tools/gen/ok+dir/y.go", "package y\n")
	writeFile(t, root, "notmod/README.md", "")
	return root
}

func TestExpandPackages(t *testing.T) {
	root := goTree(t)
	// pkg/c/c.go was deleted and its directory removed; pkg/b/old.go was
	// deleted but pkg/b still has Go files.
	files := []string{
		"main.go", "pkg/a/a.go", "pkg/a/a_test.go", "pkg/b/old.go", "pkg/c/c.go", "pkg/onlytest/x_test.go",
		"pkg/a/testdata/fixture.go", "_scratch/s.go", "pkg/plat/p.go",
		"tools/gen/gen.go", "tools/gen/space dir/x.go", "tools/gen/ok+dir/y.go",
	}
	exp, err := expandCheck("go vet {packages}", root, shellPOSIX, files)
	if err != nil {
		t.Fatal(err)
	}
	if exp.skip != "" || len(exp.invocations) != 2 {
		t.Fatalf("%+v", exp)
	}
	main, nested := exp.invocations[0], exp.invocations[1]
	if main.dir != "." || main.cmdline != "go vet . ./pkg/a ./pkg/b ./pkg/onlytest" {
		t.Fatalf("root module: %+v", main)
	}
	if nested.dir != "tools" || nested.cmdline != "go vet ./gen ./gen/ok+dir" || nested.display != "cd tools && go vet ./gen ./gen/ok+dir" {
		t.Fatalf("nested module: %+v", nested)
	}
	notes := strings.Join(exp.notes, "\n")
	for _, w := range []string{"pkg/a/testdata/fixture.go: ignored", "_scratch/s.go: ignored", "pkg/c/c.go: directory no longer exists", "pkg/plat/p.go: no buildable Go files", "tools/gen/space dir/x.go: directory is not a valid Go import path"} {
		if !strings.Contains(notes, w) {
			t.Errorf("notes lack %q:\n%s", w, notes)
		}
	}

	// The go tool accepts every pattern, in the directory it runs in.
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	for _, inv := range exp.invocations {
		list := strings.Replace(inv.cmdline, "go vet", "go list", 1)
		cmd := exec.Command("/bin/sh", "-c", list)
		if runtime.GOOS == "windows" {
			t.Skip("sh not available")
		}
		cmd.Dir = filepath.Join(root, filepath.FromSlash(inv.dir))
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s in %s: %v\n%s", list, inv.dir, err, out)
		}
	}
}

func TestExpandPackagesModuleFiles(t *testing.T) {
	root := goTree(t)
	exp, err := expandCheck("go test {packages}", root, shellPOSIX, []string{"go.mod", "pkg/a/a.go", "tools/go.sum"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, inv := range exp.invocations {
		got = append(got, inv.display)
	}
	if want := []string{"go test ./...", "cd tools && go test ./..."}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
	exp, err = expandCheck("go test {packages}", root, shellPOSIX, []string{"notmod/README.md", "pkg/a/testdata/fixture.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exp.skip, "no Go packages to check: ") || !strings.Contains(exp.skip, "notmod/README.md: no buildable Go files") {
		t.Fatalf("skip %q", exp.skip)
	}
	// Without a go.mod under the root there is no module to run in.
	bare := tempRoot(t)
	writeFile(t, bare, "x/y.go", "package x\n")
	exp, err = expandCheck("go test {packages}", bare, shellPOSIX, []string{"x/y.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(exp.skip, "x/y.go: not inside a Go module under the root") || len(exp.invocations) != 0 {
		t.Fatalf("%+v", exp)
	}
}

// TestNestedModuleRunsInItsDir runs go vet over a root module and a nested
// module through Run; the nested module's anchor is rebased onto the root.
func TestNestedModuleRunsInItsDir(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module example.com/root\n\ngo 1.21\n")
	writeFile(t, root, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	writeFile(t, root, "tools/go.mod", "module example.com/tools\n\ngo 1.21\n")
	writeFile(t, root, "tools/x/x.go", "package x\n\nimport \"fmt\"\n\nfunc X() { fmt.Printf(\"%d\\n\", \"s\") }\n")
	cfg := goGateConfig(defaultConfig(t))
	cfg.Gate.Checks = cfg.Gate.Checks[:1] // go-vet
	spec := fullAccessSpec(root)
	if runtime.GOOS == "darwin" {
		seatbelt(t)
		spec = devSpec(t, cfg, root)
	} else if ok, _ := sandboxAvailable(); ok {
		spec = devSpec(t, cfg, root)
	}
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a/a.go", "tools/x/x.go"}, Spec: spec})
	c := findCheck(t, r, "go-vet")
	want := "go vet ./a\n" + displayInDir(shellDialect(cfg.Sandbox.WindowsShell), "tools", "go vet ./x")
	if c.Status != StatusFail || c.Command != want {
		t.Fatalf("got\n%s", dump(r))
	}
	if !strings.Contains(r.Report, filepath.FromSlash("tools/x/x.go")+":5") {
		t.Fatalf("nested anchor not rebased\n%s", r.Report)
	}
}

func TestShellDialectMatchesShellArgv(t *testing.T) {
	argv := sandbox.ShellArgv("x", config.Defaults().Sandbox.WindowsShell)
	d := shellDialect(config.Defaults().Sandbox.WindowsShell)
	switch filepath.Base(argv[0]) {
	case "powershell.exe", "pwsh.exe":
		if d != shellPowerShell {
			t.Fatalf("%v vs %s", argv, d)
		}
	case "cmd.exe":
		if d != shellCmd {
			t.Fatalf("%v vs %s", argv, d)
		}
	default:
		if d != shellPOSIX || argv[1] != "-c" {
			t.Fatalf("%v vs %s", argv, d)
		}
	}
}
