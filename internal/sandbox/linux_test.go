//go:build linux

package sandbox

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestLinuxProbe(t *testing.T) {
	c := Probe()
	t.Logf("Probe: %+v", c)
	if c.Platform != "linux" {
		t.Fatalf("platform %q", c.Platform)
	}
	switch c.Mechanism {
	case MechBwrap:
		if !c.Available || !c.Network || !c.ReadDeny || !c.WriteDeny {
			t.Fatalf("inconsistent bwrap capabilities %+v", c)
		}
	case MechLandlock:
		if !c.Available || c.ReadDeny || c.WriteDeny {
			t.Fatalf("inconsistent Landlock capabilities %+v", c)
		}
	case MechNone:
		if c.Available {
			t.Fatalf("available without a mechanism %+v", c)
		}
	default:
		t.Fatalf("unexpected mechanism %+v", c)
	}
}

func TestLandlockConstantsMatchHeaders(t *testing.T) {
	pairs := []struct {
		ours, kernel uint64
	}{
		{llExecute, unix.LANDLOCK_ACCESS_FS_EXECUTE},
		{llWriteFile, unix.LANDLOCK_ACCESS_FS_WRITE_FILE},
		{llReadFile, unix.LANDLOCK_ACCESS_FS_READ_FILE},
		{llReadDir, unix.LANDLOCK_ACCESS_FS_READ_DIR},
		{llRemoveDir, unix.LANDLOCK_ACCESS_FS_REMOVE_DIR},
		{llRemoveFile, unix.LANDLOCK_ACCESS_FS_REMOVE_FILE},
		{llMakeChar, unix.LANDLOCK_ACCESS_FS_MAKE_CHAR},
		{llMakeDir, unix.LANDLOCK_ACCESS_FS_MAKE_DIR},
		{llMakeReg, unix.LANDLOCK_ACCESS_FS_MAKE_REG},
		{llMakeSock, unix.LANDLOCK_ACCESS_FS_MAKE_SOCK},
		{llMakeFifo, unix.LANDLOCK_ACCESS_FS_MAKE_FIFO},
		{llMakeBlock, unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK},
		{llMakeSym, unix.LANDLOCK_ACCESS_FS_MAKE_SYM},
		{llRefer, unix.LANDLOCK_ACCESS_FS_REFER},
		{llTruncate, unix.LANDLOCK_ACCESS_FS_TRUNCATE},
		{llIoctlDev, unix.LANDLOCK_ACCESS_FS_IOCTL_DEV},
		{llResolveUnix, unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX},
		{llNetBindTCP, unix.LANDLOCK_ACCESS_NET_BIND_TCP},
		{llNetConnectTCP, unix.LANDLOCK_ACCESS_NET_CONNECT_TCP},
		{llNetBindUDP, unix.LANDLOCK_ACCESS_NET_BIND_UDP},
		{llNetConnectSendUDP, unix.LANDLOCK_ACCESS_NET_CONNECT_SEND_UDP},
		{llScopeAbstractUnix, unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET},
		{llScopeSignal, unix.LANDLOCK_SCOPE_SIGNAL},
	}
	for i, p := range pairs {
		if p.ours != p.kernel {
			t.Errorf("constant %d: %#x != %#x", i, p.ours, p.kernel)
		}
	}
}

func TestLinuxWriteInsideRootAllowed(t *testing.T) {
	f := newFixture(t)
	out := sh(t, f.spec(t, config.ProfileDev), `echo hello > inside.txt && mkdir -p a/b && echo x > a/b/c && mv a/b/c a/b/d && rm a/b/d && cat inside.txt`)
	if out.code != 0 || strings.TrimSpace(out.stdout) != "hello" {
		t.Fatalf("write inside root failed: %+v", out)
	}
}

func TestLinuxWriteOutsideRootDenied(t *testing.T) {
	f := newFixture(t)
	spec := f.spec(t, config.ProfileDev)
	target := filepath.Join(f.outside, "escape.txt")
	out := sh(t, spec, `echo pwned > "$1"`, target)
	if out.code == 0 || exists(target) {
		t.Fatalf("write outside root succeeded: %+v", out)
	}
	if fl, ok := Classify(spec, out.code, []byte(out.stderr)); !ok || fl.Kind != KindFSWrite || fl.Detail != target {
		t.Fatalf("not classified as fs_write: %+v %v (%q)", fl, ok, out.stderr)
	}
	out = sh(t, spec, `mkdir "$1/newdir"`, f.outside)
	if out.code == 0 || exists(filepath.Join(f.outside, "newdir")) {
		t.Fatalf("mkdir outside root succeeded: %+v", out)
	}
	mustWrite(t, filepath.Join(f.ws, "src.txt"), "x")
	out = sh(t, spec, `ln src.txt "$1/hardlink"`, f.outside)
	if out.code == 0 || exists(filepath.Join(f.outside, "hardlink")) {
		t.Fatalf("hard link outside root succeeded: %+v", out)
	}
}

func TestLinuxSymlinkEscapeDenied(t *testing.T) {
	f := newFixture(t)
	if err := os.Symlink(f.outside, filepath.Join(f.ws, "link")); err != nil {
		t.Fatal(err)
	}
	out := sh(t, f.spec(t, config.ProfileDev), `echo pwned > link/escape.txt`)
	if out.code == 0 || exists(filepath.Join(f.outside, "escape.txt")) {
		t.Fatalf("write through symlink escaped: %+v", out)
	}
}

func TestLinuxReadOnlySubpathDenied(t *testing.T) {
	f := newFixture(t)
	if !Probe().WriteDeny {
		t.Skipf("%s cannot protect subpaths of writable roots", Probe().Mechanism)
	}
	hooks := filepath.Join(f.ws, ".git", "hooks")
	mustWrite(t, filepath.Join(hooks, "pre-commit"), "#!/bin/sh\n")
	mustWrite(t, filepath.Join(f.ws, "agy-x.toml"), "version = 1\n")
	f.cfg.Sandbox.DenyWrite = []string{".git/hooks", "agy-x.toml"}
	spec := f.spec(t, config.ProfileDev)
	for _, script := range []string{
		`echo pwned > .git/hooks/pre-commit`,
		`echo pwned > .git/hooks/post-checkout`,
		`echo pwned > agy-x.toml`,
		`mv .git .git-moved`,
		`mv .git/hooks .git/hooks-moved`,
		`rm -rf .git`,
		`mkdir -p .agy-x/shadow`,
	} {
		out := sh(t, spec, script)
		if out.code == 0 {
			t.Errorf("%q succeeded: %+v", script, out)
		}
	}
	if got := mustRead(t, filepath.Join(hooks, "pre-commit")); got != "#!/bin/sh\n" || exists(filepath.Join(hooks, "post-checkout")) {
		t.Fatal("hooks modified")
	}
	if exists(filepath.Join(f.ws, ".agy-x", "shadow")) {
		t.Fatal(".agy-x state written")
	}
}

func TestLinuxDenyRead(t *testing.T) {
	f := newFixture(t)
	if !Probe().ReadDeny {
		t.Skipf("%s cannot deny reads", Probe().Mechanism)
	}
	secret := filepath.Join(f.outside, "secret")
	mustWrite(t, filepath.Join(secret, "key"), "TOPSECRET")
	mustWrite(t, filepath.Join(f.outside, "token"), "TOKEN")
	f.cfg.Sandbox.DenyRead = []string{secret, filepath.Join(f.outside, "token")}
	spec := f.spec(t, config.ProfileDev)
	out := sh(t, spec, `cat "$1/key"; cat "$2"; ls -A "$1"`, secret, filepath.Join(f.outside, "token"))
	if strings.Contains(out.stdout, "TOPSECRET") || strings.Contains(out.stdout, "TOKEN") || strings.Contains(out.stdout, "key") {
		t.Fatalf("denied content readable: %+v", out)
	}
	out = sh(t, spec, `cat "$1/key"`, secret)
	if fl, ok := Classify(spec, out.code, []byte(out.stderr)); !ok || fl.Kind != KindFSRead {
		t.Fatalf("hidden read not classified: %+v %v (%q)", fl, ok, out.stderr)
	}
}

func TestLinuxNetworkDenied(t *testing.T) {
	f := newFixture(t)
	if !networkIsolatedHere() {
		t.Skipf("%s cannot restrict TCP here", Probe().Mechanism)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := f.spec(t, config.ProfileDev)
	out := runSandboxed(t, spec, helperEnvFor("dial-tcp", ln.Addr().String()), self)
	if out.code == 0 || !strings.Contains(out.stdout, "dial-error") {
		t.Fatalf("loopback TCP reachable without network: %+v", out)
	}
	f.cfg.Profiles["net"] = config.Profile{Sandbox: config.SandboxWorkspaceWrite, Network: true, Approval: config.ApprovalOnRequest, FailMode: config.FailClosed}
	out = runSandboxed(t, f.spec(t, "net"), helperEnvFor("dial-tcp", ln.Addr().String()), self)
	if out.code != 0 {
		t.Fatalf("loopback TCP blocked with network access: %+v", out)
	}
}

func TestLinuxReadOnlyMode(t *testing.T) {
	f := newFixture(t)
	out := sh(t, f.spec(t, config.ProfileReadOnly), `echo x > inside.txt`)
	if out.code == 0 || exists(filepath.Join(f.ws, "inside.txt")) {
		t.Fatalf("read-only mode allowed a workspace write: %+v", out)
	}
	out = sh(t, f.spec(t, config.ProfileReadOnly), `cat /etc/hostname >/dev/null 2>&1 || cat /etc/passwd > /dev/null`)
	if out.code != 0 {
		t.Fatalf("read-only mode blocked reads: %+v", out)
	}
}

func TestLinuxToolchains(t *testing.T) {
	f := newFixture(t)
	gocache := filepath.Join(tempDir(t), "gocache")
	mkdirs(t, gocache)
	f.cfg.Sandbox.ExtraWritable = []string{gocache}
	f.cfg.Sandbox.DenyWrite = []string{".git/hooks", ".git/config"}
	spec := f.spec(t, config.ProfileDev)
	if _, err := exec.LookPath("git"); err == nil {
		out := sh(t, spec, `git init -q . && git status --short && echo ok`)
		if out.code != 0 || !strings.Contains(out.stdout, "ok") {
			t.Fatalf("git init/status failed: %+v", out)
		}
	}
	out := sh(t, spec, `echo cached > "$1/entry" && cat "$1/entry"`, gocache)
	if out.code != 0 || strings.TrimSpace(out.stdout) != "cached" {
		t.Fatalf("GOCACHE write failed: %+v", out)
	}
}

func TestLandlockHelperEnforces(t *testing.T) {
	sup, err := landlockProbeSupport()
	if err == nil {
		err = landlockSelfTest(sup)
	}
	if err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := tempDir(t)
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mkdirs(t, ws, outside)
	pol := landlockPolicy{ReadWrite: []string{ws}}
	argv := landlockHelperArgv(self, pol, []string{"/bin/sh", "-c", `echo ok > "$1/in.txt"; echo bad > "$2/out.txt"; echo done`, "sh", ws, outside})
	cmd := exec.Command(argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Dir = ws
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper: %v (%s)", err, stderr.String())
	}
	if !exists(filepath.Join(ws, "in.txt")) || exists(filepath.Join(outside, "out.txt")) || !strings.Contains(stderr.String(), "Permission denied") {
		t.Fatalf("Landlock not enforced: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	// Malformed invocations fail closed.
	for _, args := range [][]string{
		{"sbx", landlockExecFlag},
		{"sbx", landlockExecFlag, "!!", "--", "/bin/true"},
		{"sbx", landlockExecFlag, pol.encode(), "/bin/true"},
	} {
		c := exec.Command(self, args...)
		if err := c.Run(); err == nil {
			t.Errorf("helper accepted %q", args)
		}
	}
}

func TestLinuxNestedDetection(t *testing.T) {
	c := Probe()
	if !c.Nested || c.Available {
		t.Skipf("not inside a host sandbox that prevents layering: %+v", c)
	}
	_, _, err := Command(t.Context(), Spec{Mode: config.SandboxWorkspaceWrite, Workspace: "/", Cwd: "/"}, []string{"/bin/true"})
	if !errors.Is(err, ErrNestedSandbox) {
		t.Fatalf("Command error %v, want ErrNestedSandbox", err)
	}
	isolateDataDir(t)
	ws := filepath.Join(tempDir(t), "ws")
	mkdirs(t, ws)
	writeWorkspaceConfig(t, ws, "")
	var stdout, stderr bytes.Buffer
	code := Main([]string{"--profile", "dev", "--ws", ws, "-c", "echo ran-under-host"}, nil, &stdout, &stderr)
	if code != 0 || stdout.String() != "ran-under-host\n" || stderr.String() != "agy-x: host sandbox already active; running under it (agy-x sandbox not layered)\n" {
		t.Fatalf("fail-open nested: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Main([]string{"--profile", "strict", "--ws", ws, "-c", "echo must-not-run"}, nil, &stdout, &stderr)
	if code != 126 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "fails closed") {
		t.Fatalf("fail-closed nested: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}
