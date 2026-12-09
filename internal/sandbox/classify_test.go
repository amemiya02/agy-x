package sandbox

import (
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

// classifyFixture uses non-existent absolute paths so canonicalisation is
// the identity and no host file influences the result.
type classifyFixture struct {
	ws, outside, secret, system, hooks string
	spec                               Spec
}

func newClassifyFixture(t *testing.T) classifyFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX paths")
	}
	root := "/agyx-classify-test"
	f := classifyFixture{
		ws:      root + "/ws",
		outside: root + "/home/other",
		secret:  root + "/home/.ssh",
		system:  root + "/sys",
		hooks:   root + "/ws/.git/hooks",
	}
	f.spec = Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     f.ws,
		Cwd:           f.ws,
		WritableRoots: []string{f.ws, root + "/cache"},
		ReadOnly:      []string{f.hooks, f.ws + "/agy-x.toml"},
		DenyRead:      []string{f.secret},
	}
	return f
}

func (f classifyFixture) env(goos string, netIsolated bool) classifyEnv {
	return classifyEnv{
		goos:        goos,
		netIsolated: netIsolated,
		canWrite:    func(p string) bool { return !within(f.system, p) },
		exists:      func(p string) bool { return within(f.secret, p) },
	}
}

func TestClassifyPositive(t *testing.T) {
	f := newClassifyFixture(t)
	x := f.outside + "/x.txt"
	cases := []struct {
		goos, line string
		kind, det  string
	}{
		// macOS Seatbelt (EPERM).
		{"darwin", "touch: " + x + ": Operation not permitted", KindFSWrite, x},
		{"darwin", "bash: " + x + ": Operation not permitted", KindFSWrite, x},
		{"darwin", "zsh:1: operation not permitted: " + x, KindFSWrite, x},
		{"darwin", "mkdir: " + f.outside + "/d: Operation not permitted", KindFSWrite, f.outside + "/d"},
		{"darwin", "Error: EPERM: operation not permitted, open '" + x + "'", KindFSWrite, x},
		{"darwin", "PermissionError: [Errno 1] Operation not permitted: '" + x + "'", KindFSWrite, x},
		{"darwin", "open " + x + ": operation not permitted", KindFSWrite, x},
		{"darwin", "cp: " + f.hooks + "/pre-commit: Operation not permitted", KindFSWrite, f.hooks + "/pre-commit"},
		{"darwin", "error: could not lock config file " + f.ws + "/agy-x.toml: Operation not permitted", KindFSWrite, f.ws + "/agy-x.toml"},
		{"darwin", "touch: ../home/other/x.txt: Operation not permitted", KindFSWrite, x},
		{"darwin", "cat: " + f.secret + "/id_ed25519: Operation not permitted", KindFSRead, f.secret + "/id_ed25519"},
		{"darwin", "ls: " + f.secret + ": Operation not permitted", KindFSRead, f.secret},
		{"darwin", "\x1b[31merror\x1b[0m: open " + x + ": operation not permitted", KindFSWrite, x},
		{"darwin", "curl: (6) Could not resolve host: example.com", KindNetwork, "example.com"},
		{"darwin", "dial tcp: lookup proxy.golang.org: no such host", KindNetwork, "proxy.golang.org"},
		{"darwin", "npm ERR! getaddrinfo ENOTFOUND registry.npmjs.org", KindNetwork, "registry.npmjs.org"},
		{"darwin", "curl: (7) Failed to connect to 127.0.0.1 port 8080 after 0 ms: Couldn't connect to server", KindNetwork, "127.0.0.1:8080"},
		{"darwin", "dial tcp 127.0.0.1:8080: connect: operation not permitted", KindNetwork, "127.0.0.1:8080"},
		{"darwin", "Error: connect EPERM 140.82.112.3:443", KindNetwork, "140.82.112.3:443"},
		{"darwin", "fatal: unable to access 'https://github.com/x/y.git/': Could not resolve host: github.com", KindNetwork, "github.com"},
		{"darwin", "urllib.error.URLError: <urlopen error [Errno 1] Operation not permitted>", KindNetwork, "network"},
		// Linux bubblewrap (EROFS) and Landlock (EACCES).
		{"linux", "sh: 1: cannot create " + x + ": Read-only file system", KindFSWrite, x},
		{"linux", "touch: cannot touch '" + x + "': Permission denied", KindFSWrite, x},
		{"linux", "mkdir: cannot create directory '" + f.outside + "/d': Read-only file system", KindFSWrite, f.outside + "/d"},
		{"linux", "bash: " + f.hooks + "/pre-commit: Read-only file system", KindFSWrite, f.hooks + "/pre-commit"},
		{"linux", "OSError: [Errno 30] Read-only file system: '" + x + "'", KindFSWrite, x},
		{"linux", "cat: " + f.secret + "/config: Permission denied", KindFSRead, f.secret + "/config"},
		{"linux", "cat: " + f.secret + "/id_rsa: No such file or directory", KindFSRead, f.secret + "/id_rsa"},
		{"linux", "curl: (6) Could not resolve host: example.com", KindNetwork, "example.com"},
		{"linux", "ping: connect: Network is unreachable", KindNetwork, "network"},
		{"linux", "Get \"https://proxy.golang.org/x\": dial tcp: lookup proxy.golang.org on [::1]:53: dial udp [::1]:53: connect: network is unreachable", KindNetwork, "proxy.golang.org"},
		// Windows restricted token.
		{"windows", "Access to the path '" + x + "' is denied.", KindFSWrite, x},
		{"windows", "Set-Content : Access to the path '" + x + "' is denied.", KindFSWrite, x},
		{"windows", "Error: EPERM: operation not permitted, open '" + x + "'", KindFSWrite, x},
	}
	for _, c := range cases {
		got, ok := classify(f.env(c.goos, c.goos != "windows"), f.spec, 1, []byte("some output\n"+c.line+"\n"))
		if !ok || got.Kind != c.kind || got.Detail != c.det {
			t.Errorf("%s: %q\n got (%+v, %v)\nwant {%s %s}", c.goos, c.line, got, ok, c.kind, c.det)
		}
	}
}

func TestClassifyNegative(t *testing.T) {
	f := newClassifyFixture(t)
	inside := f.ws + "/src/main.go"
	cases := []struct {
		goos, line string
	}{
		{"darwin", "main.go:3:1: syntax error: unexpected }"},
		{"darwin", "--- FAIL: TestSomething (0.00s)"},
		{"darwin", "npm ERR! code E404"},
		{"darwin", "error: pathspec 'nope' did not match any file(s) known to git"},
		// EACCES is an ordinary permission error under Seatbelt.
		{"darwin", "touch: " + f.outside + "/x: Permission denied"},
		// Denials inside writable roots (not ReadOnly) are real permissions.
		{"darwin", "rm: " + inside + ": Operation not permitted"},
		{"linux", "touch: cannot touch '" + inside + "': Permission denied"},
		// Paths the user could not write anyway.
		{"darwin", "touch: " + f.system + "/x: Operation not permitted"},
		{"linux", "touch: cannot touch '" + f.system + "/x': Permission denied"},
		{"linux", "sh: 1: cannot create " + f.system + "/x: Read-only file system"},
		// Denials without any path.
		{"linux", "ERROR: permission denied for table users"},
		{"windows", "Access is denied."},
		{"darwin", "Operation not permitted"},
		// Devices.
		{"darwin", "sh: /dev/tty: Operation not permitted"},
		// Documentation text mentioning the phrase.
		{"darwin", "README.md:12: returns Operation not permitted when the caller lacks rights"},
		// ENOENT outside DenyRead, and inside DenyRead but missing outside too.
		{"linux", "cat: " + f.outside + "/nope: No such file or directory"},
		{"darwin", "cat: " + f.secret + "/x: No such file or directory"},
		// Network errors that a sandbox does not cause.
		{"darwin", "ssh: connect to host github.com port 22: Connection refused"},
		{"darwin", "curl: (22) The requested URL returned error: 404"},
		{"darwin", "Error: connect ECONNREFUSED 127.0.0.1:5432"},
		{"darwin", "fatal: Authentication failed for 'https://github.com/x/y.git/'"},
	}
	for _, c := range cases {
		if got, ok := classify(f.env(c.goos, true), f.spec, 1, []byte(c.line+"\n")); ok {
			t.Errorf("%s: false positive for %q: %+v", c.goos, c.line, got)
		}
	}
}

func TestClassifyConditions(t *testing.T) {
	f := newClassifyFixture(t)
	dns := []byte("curl: (6) Could not resolve host: example.com\n")
	write := []byte("touch: " + f.outside + "/x: Operation not permitted\n")
	env := f.env("darwin", true)
	if _, ok := classify(env, f.spec, 0, write); ok {
		t.Error("exit code 0 must never classify")
	}
	if _, ok := classify(env, f.spec, 1, nil); ok {
		t.Error("empty stderr must not classify")
	}
	withNet := f.spec
	withNet.Network = true
	if got, ok := classify(env, withNet, 6, dns); ok {
		t.Errorf("network failure classified although the profile has network: %+v", got)
	}
	if got, ok := classify(f.env("windows", false), f.spec, 6, dns); ok {
		t.Errorf("network failure classified although the platform cannot isolate the network: %+v", got)
	}
	full := f.spec
	full.Mode = config.SandboxFullAccess
	if got, ok := classify(env, full, 1, write); ok {
		t.Errorf("full-access failure classified: %+v", got)
	}
	ro := f.spec
	ro.Mode = config.SandboxReadOnly
	inside := []byte("touch: " + f.ws + "/x: Operation not permitted\n")
	if got, ok := classify(env, ro, 1, inside); !ok || got.Kind != KindFSWrite || got.Detail != f.ws+"/x" {
		t.Errorf("read-only mode write inside the workspace: (%+v, %v)", got, ok)
	}
	// The last relevant line wins and unrelated trailing lines are skipped.
	mixed := []byte("touch: " + f.outside + "/a: Operation not permitted\ncurl: (6) Could not resolve host: example.com\nexit status 1\n")
	if got, ok := classify(env, f.spec, 1, mixed); !ok || got.Kind != KindNetwork {
		t.Errorf("mixed output: (%+v, %v)", got, ok)
	}
}

func TestCandidatePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	cwd := "/agyx-classify-test/ws"
	got := candidatePaths(`open "./a b/c": operation not permitted (see /agyx-classify-test/log)`, cwd)
	want := []string{cwd + "/a b/c", "/agyx-classify-test/log"}
	for _, w := range want {
		found := false
		for _, g := range got {
			if g == w {
				found = true
			}
		}
		if !found {
			t.Errorf("candidatePaths missing %q in %q", w, got)
		}
	}
	for _, g := range candidatePaths("GET https://example.com/x failed: operation not permitted", cwd) {
		if strings.Contains(g, "example.com") {
			t.Errorf("URL taken as a path: %q", g)
		}
	}
	if !isDevicePath("/dev/tty") || !isDevicePath(`\\.\pipe\x`) || isDevicePath("/devices") {
		t.Error("isDevicePath")
	}
}

// A denial whose path and error sit on different lines (cargo, some build
// tools) is still attributed to the sandbox, and only when the path is one
// the sandbox protects.
func TestClassifySplitLineDenial(t *testing.T) {
	f := newClassifyFixture(t)
	x := f.outside + "/target/debug/.cargo-lock"
	out := "   Compiling demo v0.1.0\nerror: failed to open: " + x + "\n\nCaused by:\n  Operation not permitted (os error 1)\n"
	got, ok := classify(f.env("darwin", true), f.spec, 101, []byte(out))
	if !ok || got.Kind != KindFSWrite || got.Detail != x {
		t.Fatalf("split denial: %+v %v", got, ok)
	}
	inside := f.ws + "/target/debug/.cargo-lock"
	out = "error: failed to open: " + inside + "\n\nCaused by:\n  Operation not permitted (os error 1)\n"
	if got, ok := classify(f.env("darwin", true), f.spec, 101, []byte(out)); ok {
		t.Fatalf("denial on a writable path attributed to the sandbox: %+v", got)
	}
	// Too far apart: not joined.
	out = "error: " + x + "\n1\n2\n3\n4\n5\nOperation not permitted\n"
	if got, ok := classify(f.env("darwin", true), f.spec, 1, []byte(out)); ok {
		t.Fatalf("distant lines joined: %+v", got)
	}
}
