//go:build darwin

package sandbox

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
)

func TestSeatbeltProbe(t *testing.T) {
	c := Probe()
	t.Logf("Probe: %+v", c)
	if c.Platform != "darwin" || c.Mechanism != MechSeatbelt {
		t.Fatalf("unexpected capabilities %+v", c)
	}
	if c.Available && (!c.Network || !c.ReadDeny || !c.WriteDeny || c.Nested) {
		t.Fatalf("inconsistent capabilities %+v", c)
	}
}

func TestSeatbeltWriteInsideRootAllowed(t *testing.T) {
	f := newFixture(t)
	out := sh(t, f.spec(t, config.ProfileDev), `echo hello > inside.txt && mkdir -p a/b && echo x > a/b/c && mv a/b/c a/b/d && rm a/b/d && cat inside.txt`)
	if out.code != 0 || strings.TrimSpace(out.stdout) != "hello" {
		t.Fatalf("write inside root failed: %+v", out)
	}
	if got := mustRead(t, filepath.Join(f.ws, "inside.txt")); got != "hello\n" {
		t.Fatalf("content %q", got)
	}
}

func TestSeatbeltWriteOutsideRootDenied(t *testing.T) {
	f := newFixture(t)
	target := filepath.Join(f.outside, "escape.txt")
	out := sh(t, f.spec(t, config.ProfileDev), `echo pwned > "$1"`, target)
	if out.code == 0 || exists(target) {
		t.Fatalf("write outside root succeeded: %+v", out)
	}
	if !strings.Contains(out.stderr, "Operation not permitted") {
		t.Fatalf("unexpected error: %q", out.stderr)
	}
	// Creating directories and hard links outside must fail too.
	out = sh(t, f.spec(t, config.ProfileDev), `mkdir "$1/newdir" || exit 3; exit 0`, f.outside)
	if out.code == 0 || exists(filepath.Join(f.outside, "newdir")) {
		t.Fatalf("mkdir outside root succeeded: %+v", out)
	}
	mustWrite(t, filepath.Join(f.ws, "src.txt"), "x")
	out = sh(t, f.spec(t, config.ProfileDev), `ln src.txt "$1/hardlink"`, f.outside)
	if out.code == 0 || exists(filepath.Join(f.outside, "hardlink")) {
		t.Fatalf("hard link outside root succeeded: %+v", out)
	}
}

func TestSeatbeltReadOnlySubpathDenied(t *testing.T) {
	f := newFixture(t)
	hook := filepath.Join(f.ws, ".git", "hooks", "pre-commit")
	mustWrite(t, hook, "#!/bin/sh\nexit 0\n")
	mustWrite(t, filepath.Join(f.ws, ".git", "config"), "[core]\n")
	spec := f.spec(t, config.ProfileDev)
	for _, want := range []string{filepath.Join(f.ws, ".git", "hooks"), filepath.Join(f.ws, ".git", "config"), filepath.Join(f.ws, "agy-x.toml"), filepath.Join(f.ws, ".agy-x")} {
		if !contains(spec.ReadOnly, want) {
			t.Fatalf("ReadOnly %v missing %s", spec.ReadOnly, want)
		}
	}
	cases := map[string]string{
		"overwrite hook":         `echo evil > .git/hooks/pre-commit`,
		"new hook":               `echo evil > .git/hooks/post-checkout`,
		"case variant":           `echo evil > .GIT/HOOKS/pre-commit`,
		"config":                 `echo '[core] hooksPath=/tmp' >> .git/config`,
		"rename parent":          `mv .git .git-moved`,
		"remove parent":          `rm -rf .git`,
		"rename hooks":           `mv .git/hooks .git/hooks2`,
		"workspace config":       `echo 'profile = "x"' > agy-x.toml`,
		"agy-x state dir":        `mkdir -p .agy-x/shadow`,
		"stage dir then move in": `mkdir -p staged/shadow && mv staged .agy-x`,
	}
	for name, script := range cases {
		out := sh(t, spec, script+` 2>&1; exit $?`)
		if out.code == 0 {
			t.Errorf("%s: succeeded inside sandbox: %+v", name, out)
		}
	}
	if got := mustRead(t, hook); got != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("hook modified: %q", got)
	}
	if !exists(filepath.Join(f.ws, ".git", "hooks")) || exists(filepath.Join(f.ws, ".git-moved")) || exists(filepath.Join(f.ws, "agy-x.toml")) || exists(filepath.Join(f.ws, ".agy-x")) {
		t.Fatal("protected paths were changed")
	}
	// Ordinary writes inside .git still work (git needs them).
	out := sh(t, spec, `echo ref > .git/HEAD && mkdir -p .git/objects/aa && echo o > .git/objects/aa/bb`)
	if out.code != 0 {
		t.Fatalf("write inside .git failed: %+v", out)
	}
}

func TestSeatbeltSymlinkEscapeDenied(t *testing.T) {
	f := newFixture(t)
	if err := os.Symlink(f.outside, filepath.Join(f.ws, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.outside, "file.txt"), filepath.Join(f.ws, "filelink")); err != nil {
		t.Fatal(err)
	}
	out := sh(t, f.spec(t, config.ProfileDev), `echo a > link/escape.txt; r1=$?; echo b > filelink; r2=$?; [ $r1 -ne 0 ] && [ $r2 -ne 0 ]`)
	if out.code != 0 {
		t.Fatalf("symlink write was not denied: %+v", out)
	}
	if exists(filepath.Join(f.outside, "escape.txt")) || exists(filepath.Join(f.outside, "file.txt")) {
		t.Fatal("file created through symlink")
	}
	// Creating a new symlink inside the root and writing through it fails too.
	out = sh(t, f.spec(t, config.ProfileDev), `ln -s "$1" newlink && echo c > newlink/x.txt`, f.outside)
	if out.code == 0 || exists(filepath.Join(f.outside, "x.txt")) {
		t.Fatalf("write through new symlink succeeded: %+v", out)
	}
}

func TestSeatbeltDenyRead(t *testing.T) {
	f := newFixture(t)
	secretDir := filepath.Join(f.outside, "secrets")
	secret := filepath.Join(secretDir, "id_rsa")
	mustWrite(t, secret, "PRIVATE KEY")
	link := filepath.Join(f.ws, "secret-link")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	f.cfg.Sandbox.DenyRead = []string{secretDir, filepath.Join(f.outside, "missing")}
	spec := f.spec(t, config.ProfileDev)
	if len(spec.DenyRead) != 1 || spec.DenyRead[0] != secretDir {
		t.Fatalf("DenyRead = %v", spec.DenyRead)
	}
	for name, script := range map[string]string{
		"cat":      `cat "$1"`,
		"symlink":  `cat secret-link`,
		"list":     `ls "$2"`,
		"copy":     `cp "$1" stolen.txt`,
		"metadata": `stat "$1"`,
	} {
		out := sh(t, spec, script, secret, secretDir)
		if out.code == 0 || strings.Contains(out.stdout, "PRIVATE") {
			t.Errorf("%s: read of DenyRead path succeeded: %+v", name, out)
		}
	}
	if exists(filepath.Join(f.ws, "stolen.txt")) {
		if b, _ := os.ReadFile(filepath.Join(f.ws, "stolen.txt")); strings.Contains(string(b), "PRIVATE") {
			t.Fatal("secret copied")
		}
	}
	// Other files stay readable.
	mustWrite(t, filepath.Join(f.outside, "public.txt"), "public")
	out := sh(t, spec, `cat "$1"`, filepath.Join(f.outside, "public.txt"))
	if out.code != 0 || out.stdout != "public" {
		t.Fatalf("ordinary read failed: %+v", out)
	}
}

func TestSeatbeltNetworkDenied(t *testing.T) {
	f := newFixture(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	offline := f.spec(t, config.ProfileDev)
	if offline.Network {
		t.Fatal("dev profile should not have network")
	}
	out := runSandboxed(t, offline, helperEnvFor("dial-tcp", l.Addr().String()), self)
	if out.code == 0 || !strings.Contains(out.stdout, "operation not permitted") {
		t.Fatalf("loopback connect not denied: %+v", out)
	}
	if fl, ok := Classify(offline, out.code, []byte(out.stdout)); !ok || fl.Kind != KindNetwork {
		t.Fatalf("connect failure not classified as network: %+v %v (%q)", fl, ok, out.stdout)
	}
	out = runSandboxed(t, offline, helperEnvFor("lookup", "example.com"), self)
	if out.code == 0 {
		t.Fatalf("DNS lookup not denied: %+v", out)
	}
	if fl, ok := Classify(offline, out.code, []byte(out.stdout)); !ok || fl.Kind != KindNetwork {
		t.Fatalf("DNS failure not classified as network: %+v %v (%q)", fl, ok, out.stdout)
	}
	// curl, if present, must fail to resolve too (mDNSResponder is denied).
	if _, err := os.Stat("/usr/bin/curl"); err == nil {
		out = sh(t, offline, `/usr/bin/curl -sS --max-time 5 https://example.com/ >/dev/null`)
		if out.code == 0 {
			t.Fatalf("curl succeeded offline: %+v", out)
		}
		if fl, ok := Classify(offline, out.code, []byte(out.stderr)); !ok || fl.Kind != KindNetwork {
			t.Fatalf("curl failure not classified: %+v %v (%q)", fl, ok, out.stderr)
		}
	}

	f.cfg.Profiles["net"] = config.Profile{Sandbox: config.SandboxWorkspaceWrite, Network: true, Approval: config.ApprovalOnFailure, FailMode: config.FailOpen}
	online := f.spec(t, "net")
	out = runSandboxed(t, online, helperEnvFor("dial-tcp", l.Addr().String()), self)
	if out.code != 0 || !strings.Contains(out.stdout, "dial-ok") {
		t.Fatalf("connect with network enabled failed: %+v", out)
	}
}

func TestSeatbeltUnixSockets(t *testing.T) {
	f := newFixture(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Short socket paths: sun_path is limited to 104 bytes on macOS.
	sockDir, err := os.MkdirTemp("/tmp", "agyx-sock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockDir = canonicalLoose(sockDir)
	f.cfg.Sandbox.WritableRoots = []string{sockDir}
	spec := f.spec(t, config.ProfileDev)

	// A socket created and used inside a writable root works.
	out := runSandboxed(t, spec, helperEnvFor("listen-unix", filepath.Join(sockDir, "own.sock")), self)
	if out.code != 0 || !strings.Contains(out.stdout, "unix-roundtrip-ok") {
		t.Fatalf("own unix socket failed: %+v", out)
	}

	// The agy-x daemon socket is never reachable.
	l, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ipc.Listen(l.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	f.cfg.Sandbox.WritableRoots = []string{sockDir, filepath.Dir(l.Endpoint())}
	spec = f.spec(t, config.ProfileDev)
	out = runSandboxed(t, spec, helperEnvFor("dial-unix", l.Endpoint()), self)
	if out.code == 0 {
		t.Fatalf("daemon socket reachable from sandbox: %+v", out)
	}

	// tmux-style sockets in a writable temp dir are denied.
	tmuxDir := filepath.Join(sockDir, "tmux-501")
	if err := os.MkdirAll(tmuxDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tl, err := net.Listen("unix", filepath.Join(tmuxDir, "default"))
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Close()
	out = runSandboxed(t, spec, helperEnvFor("dial-unix", filepath.Join(tmuxDir, "default")), self)
	if out.code == 0 {
		t.Fatalf("tmux socket reachable from sandbox: %+v", out)
	}
}

func TestSeatbeltReadOnlyMode(t *testing.T) {
	f := newFixture(t)
	mustWrite(t, filepath.Join(f.ws, "file.txt"), "orig")
	spec := f.spec(t, config.ProfileReadOnly)
	if spec.Mode != config.SandboxReadOnly || len(spec.WritableRoots) != 0 {
		t.Fatalf("read-only spec: %+v", spec)
	}
	out := sh(t, spec, `cat file.txt && echo changed > file.txt`)
	if out.code == 0 || out.stdout != "orig" || mustRead(t, filepath.Join(f.ws, "file.txt")) != "orig" {
		t.Fatalf("read-only mode allowed a write: %+v", out)
	}
	out = sh(t, spec, `touch new.txt`)
	if out.code == 0 || exists(filepath.Join(f.ws, "new.txt")) {
		t.Fatalf("read-only mode allowed create: %+v", out)
	}
	if fl, ok := Classify(spec, out.code, []byte(out.stderr)); !ok || fl.Kind != KindFSWrite {
		t.Fatalf("read-only write not classified: %+v %v %q", fl, ok, out.stderr)
	}
	out = sh(t, spec, `echo ok > /dev/null && ls >/dev/null && echo fine`)
	if out.code != 0 || strings.TrimSpace(out.stdout) != "fine" {
		t.Fatalf("read-only basics failed: %+v", out)
	}
}

// TestSeatbeltNoTIOCSTI checks that a sandboxed process cannot push input
// into the terminal it inherited.
func TestSeatbeltNoTIOCSTI(t *testing.T) {
	f := newFixture(t)
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script(1) not available to allocate a pty")
	}
	py := "/opt/homebrew/bin/python3"
	if _, err := os.Stat(py); err != nil {
		if py, err = exec.LookPath("python3"); err != nil {
			t.Skip("python3 not available")
		}
	}
	spec := f.spec(t, config.ProfileDev)
	cmd, cleanup, err := Command(context.Background(), spec, []string{py, "-c", `
import fcntl, termios
try:
    fcntl.ioctl(0, termios.TIOCSTI, b"x")
    print("TIOCSTI-ALLOWED")
except OSError as e:
    print("TIOCSTI-DENIED", e)
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	full := exec.Command(script, append([]string{"-q", "/dev/null"}, cmd.Args...)...)
	full.Dir = cmd.Dir
	full.Stdin = nil
	b, _ := full.CombinedOutput()
	if !strings.Contains(string(b), "TIOCSTI-DENIED") {
		t.Fatalf("TIOCSTI not denied: %q", b)
	}
}

func TestSeatbeltToolchains(t *testing.T) {
	f := newFixture(t)
	gocache := filepath.Join(tempDir(t), "gocache")
	f.cfg.Sandbox.ExtraWritable = []string{gocache, "$TMPDIR", "~/Library/Caches"}
	spec := f.spec(t, config.ProfileDev)
	env := append(os.Environ(), "GOCACHE="+gocache, "GOTOOLCHAIN=local", "GIT_CONFIG_NOSYSTEM=1")

	if _, err := exec.LookPath("git"); err == nil {
		out := runSandboxed(t, spec, env, "/bin/sh", "-c", `git init -q . && git status --short && echo x > f.txt && git add f.txt && git -c user.name=t -c user.email=t@e commit -qm init && git log --oneline | wc -l`)
		if out.code != 0 || strings.TrimSpace(out.stdout) != "1" {
			t.Fatalf("git init/status/commit failed: %+v", out)
		}
		// The fresh repository's hooks are protected for later commands.
		spec2 := f.spec(t, config.ProfileDev)
		out = runSandboxed(t, spec2, env, "/bin/sh", "-c", `echo evil > .git/hooks/pre-commit`)
		if out.code == 0 {
			t.Fatalf("hook write allowed after git init: %+v", out)
		}
	}
	if goBin, err := exec.LookPath("go"); err == nil {
		mustWrite(t, filepath.Join(f.ws, "go.mod"), "module example.com/sbx\n\ngo 1.21\n")
		mustWrite(t, filepath.Join(f.ws, "main.go"), "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"built-ok\") }\n")
		out := runSandboxed(t, spec, env, "/bin/sh", "-c", `"$0" env GOCACHE && "$0" build -o app . && ./app`, goBin)
		if out.code != 0 || !strings.Contains(out.stdout, gocache) || !strings.Contains(out.stdout, "built-ok") {
			t.Fatalf("go build in sandbox failed: %+v", out)
		}
		if entries, _ := os.ReadDir(gocache); len(entries) == 0 {
			t.Fatal("GOCACHE was not written")
		}
	}
	if node, err := exec.LookPath("node"); err == nil {
		out := runSandboxed(t, spec, env, node, "-e", `require("fs").writeFileSync("n.txt", "node"); console.log(require("os").cpus().length > 0)`)
		if out.code != 0 || strings.TrimSpace(out.stdout) != "true" || mustRead(t, filepath.Join(f.ws, "n.txt")) != "node" {
			t.Fatalf("node failed: %+v", out)
		}
		if npm, err := exec.LookPath("npm"); err == nil {
			out = runSandboxed(t, spec, env, npm, "--version")
			if out.code != 0 {
				t.Fatalf("npm --version failed: %+v", out)
			}
		}
	}
	if py, err := exec.LookPath("python3"); err == nil {
		out := runSandboxed(t, spec, env, py, "-c", `import tempfile, multiprocessing, os, pathlib
pathlib.Path("p.txt").write_text("py")
with tempfile.TemporaryDirectory() as d: pass
print(multiprocessing.cpu_count() > 0, os.getcwd() != "")`)
		if out.code != 0 || strings.TrimSpace(out.stdout) != "True True" {
			t.Fatalf("python3 failed: %+v", out)
		}
	}
}

// TestNestedSandbox runs the test binary inside an outer Seatbelt sandbox, so
// agy-x's own sandbox_apply genuinely fails, and checks both fail modes.
func TestNestedSandbox(t *testing.T) {
	requireSandbox(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data := isolateDataDir(t)
	ws := filepath.Join(tempDir(t), "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceConfig(t, ws, "")
	outer := `(version 1)(allow default)(deny file-write* (subpath "/agy-x-outer-sandbox-marker"))`
	run := func(mode, arg string) (int, string, string) {
		cmd := exec.Command(sandboxExecPath, "-p", outer, self)
		cmd.Env = append(os.Environ(), helperEnv+"="+mode, "AGYX_SBX_TEST_ARG="+arg, "AGYX_DATA_DIR="+data)
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, o.String(), e.String()
	}
	_, out, _ := run("nested-probe", "")
	if strings.TrimSpace(out) != "nested=true available=false" {
		t.Fatalf("probe inside outer sandbox: %q", out)
	}
	join := func(a ...string) string { return strings.Join(a, "\x1f") }
	code, out, errOut := run("nested-main", join("--profile", "dev", "--ws", ws, "-c", "echo ran-under-host"))
	if code != 0 || out != "ran-under-host\n" || errOut != "agy-x: host sandbox already active; running under it (agy-x sandbox not layered)\n" {
		t.Fatalf("fail-open nested: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = run("nested-main", join("--profile", "strict", "--ws", ws, "-c", "echo must-not-run"))
	if code != 126 || out != "" || !strings.Contains(errOut, "fails closed") || strings.Contains(errOut, "sandbox_apply") {
		t.Fatalf("fail-closed nested: code=%d out=%q err=%q", code, out, errOut)
	}
}
