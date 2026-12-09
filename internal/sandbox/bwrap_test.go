package sandbox

import (
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

// fakeFS is a statFunc over a fixed set of paths (true = directory).
type fakeFS map[string]bool

func (f fakeFS) stat(p string) (bool, bool) {
	dir, ok := f[p]
	return ok, dir
}

func indexOfSeq(args []string, seq ...string) int {
	for i := 0; i+len(seq) <= len(args); i++ {
		match := true
		for j, s := range seq {
			if args[i+j] != s {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func TestBwrapArgs(t *testing.T) {
	fs := fakeFS{
		"/ws": true, "/ws/.git": true, "/ws/.git/hooks": true, "/ws/agy-x.toml": false,
		"/cache": true, "/home/u/.ssh": true, "/home/u/.netrc": false, "/run/user/1000": true,
	}
	spec := Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     "/ws",
		Cwd:           "/ws/sub",
		WritableRoots: []string{"/ws", "/cache", "/missing-root"},
		ReadOnly:      []string{"/ws/.git/hooks", "/ws/agy-x.toml", "/ws/.agy-x"},
		DenyRead:      []string{"/home/u/.ssh", "/home/u/.netrc"},
	}
	argv := []string{"/bin/sh", "-c", "--bind / / ; echo"}
	args := bwrapArgs(spec, bwrapOptions{Hide: []string{"/run/user/1000", "/home/u/.ssh", "/nope"}, Pins: []string{"/ws/.git"}, Stat: fs.stat}, argv)

	sep := indexOfSeq(args, "--")
	if sep < 0 || strings.Join(args[sep+1:], "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("argv must follow -- verbatim: %q", args)
	}
	opts := args[:sep]
	for _, f := range []string{"--new-session", "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-net"} {
		if indexOfSeq(opts, f) < 0 {
			t.Errorf("missing %s", f)
		}
	}
	steps := [][]string{
		{"--ro-bind", "/", "/"},
		{"--dev", "/dev"},
		{"--proc", "/proc"},
		{"--bind", "/ws", "/ws"},
		{"--bind", "/cache", "/cache"},
		{"--bind", "/ws/.git", "/ws/.git"},
		{"--ro-bind", "/ws/.git/hooks", "/ws/.git/hooks"},
		{"--ro-bind", "/ws/agy-x.toml", "/ws/agy-x.toml"},
		{"--tmpfs", "/home/u/.ssh", "--remount-ro", "/home/u/.ssh"},
		{"--ro-bind", "/dev/null", "/home/u/.netrc"},
		{"--tmpfs", "/run/user/1000", "--remount-ro", "/run/user/1000"},
		{"--chdir", "/ws/sub"},
	}
	last := -1
	for _, s := range steps {
		i := indexOfSeq(opts, s...)
		if i < 0 {
			t.Fatalf("missing %q in %q", s, opts)
		}
		if i <= last {
			t.Fatalf("%q out of order in %q", s, opts)
		}
		last = i
	}
	joined := strings.Join(opts, " ")
	for _, absent := range []string{"/missing-root", "/ws/.agy-x", "/nope"} {
		if strings.Contains(joined, absent) {
			t.Errorf("non-existent path %s mounted", absent)
		}
	}
	if strings.Count(joined, "--tmpfs /home/u/.ssh") != 1 {
		t.Error("hidden path mounted twice")
	}

	spec.Network = true
	if indexOfSeq(bwrapArgs(spec, bwrapOptions{Stat: fs.stat}, argv), "--unshare-net") >= 0 {
		t.Error("--unshare-net with network access")
	}
	spec.Mode = config.SandboxReadOnly
	roArgs := bwrapArgs(spec, bwrapOptions{Pins: []string{"/ws/.git"}, Stat: fs.stat}, argv)
	ro := strings.Join(roArgs[:indexOfSeq(roArgs, "--")], " ")
	if strings.Contains(ro, "--bind ") {
		t.Errorf("read-only mode binds writable paths: %s", ro)
	}
}

// On most hosts /var/run is a symlink to /run. bwrap cannot create a mount
// target through it, so the whole sandbox failed wherever the docker socket
// existed; targets are mounted at their resolved path, once.
func TestBwrapMountsResolvedTargets(t *testing.T) {
	fs := fakeFS{"/ws": true, "/home/link": true, "/var/run/docker.sock": false, "/run/docker.sock": false}
	resolve := func(p string) string {
		switch {
		case strings.HasPrefix(p, "/var/run/"):
			return "/run/" + strings.TrimPrefix(p, "/var/run/")
		case p == "/home/link":
			return "/srv/home"
		}
		return p
	}
	spec := Spec{Mode: config.SandboxWorkspaceWrite, Workspace: "/ws", WritableRoots: []string{"/ws", "/home/link"}}
	args := bwrapArgs(spec, bwrapOptions{Hide: []string{"/var/run/docker.sock", "/run/docker.sock"}, Stat: fs.stat, Resolve: resolve}, []string{"true"})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "/var/run") || strings.Count(joined, "--ro-bind /dev/null /run/docker.sock") != 1 {
		t.Errorf("the docker socket must be hidden once at its resolved path: %s", joined)
	}
	if strings.Contains(joined, "/srv/home") || strings.Contains(joined, "/home/link") || indexOfSeq(args, "--bind", "/ws", "/ws") < 0 {
		t.Errorf("a writable root that now resolves elsewhere must not be bound: %s", joined)
	}
}

// A pin swapped for a link must not make the link's target writable, and a
// path inside a hidden directory is left to that directory's tmpfs.
func TestBwrapRefusesSwappedPinsAndNestedHides(t *testing.T) {
	fs := fakeFS{"/ws": true, "/ws/a": true, "/ws/a/b": false, "/home/u/.ssh": true, "/home/u/.ssh/agent.sock": false}
	resolve := func(p string) string {
		if p == "/ws/a" {
			return "/home/u"
		}
		return p
	}
	spec := Spec{Mode: config.SandboxWorkspaceWrite, Workspace: "/ws", WritableRoots: []string{"/ws"},
		ReadOnly: []string{"/ws/a/b"}, DenyRead: []string{"/home/u/.ssh", "/home/u/.ssh/agent.sock"}}
	args := bwrapArgs(spec, bwrapOptions{Pins: []string{"/ws/a"}, Stat: fs.stat, Resolve: resolve}, []string{"true"})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--bind /home/u") || strings.Contains(joined, "--bind /ws/a ") {
		t.Errorf("a swapped pin was bound writable: %s", joined)
	}
	if indexOfSeq(args, "--tmpfs", "/home/u/.ssh", "--remount-ro") < 0 || strings.Contains(joined, "agent.sock") {
		t.Errorf("the nested hidden path must be left to its directory's tmpfs: %s", joined)
	}
}

func TestLinuxHiddenPaths(t *testing.T) {
	t.Setenv("TMUX_TMPDIR", "/var/tmux")
	off := linuxHiddenPaths(1000, false, "", []string{"/data/agy-x/run"})
	on := linuxHiddenPaths(1000, true, "/run/user/1000", nil)
	has := func(list []string, p string) bool {
		for _, v := range list {
			if v == p {
				return true
			}
		}
		return false
	}
	for _, p := range []string{"/run/user/1000", "/tmp/tmux-1000", "/var/run/docker.sock", "/tmp/.X11-unix", "/var/tmux/tmux-1000", "/data/agy-x/run", "/run/dbus/system_bus_socket"} {
		if !has(off, p) {
			t.Errorf("offline hide list lacks %s", p)
		}
	}
	if has(on, "/run/user/1000") || !has(on, "/run/user/1000/bus") || !has(on, "/run/user/1000/systemd") {
		t.Errorf("network hide list must keep the runtime dir but hide its control sockets: %q", on)
	}
}

func allSupport() landlockSupport {
	return landlockSupport{ABI: 10, FS: llFSBase | llFSOptional, Net: llNetOptional, Scoped: llScopeKnown}
}

func TestLandlockPolicyEncoding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Landlock policies hold Linux paths, and a test root here has a drive")
	}
	spec := Spec{Mode: config.SandboxWorkspaceWrite, Network: true, WritableRoots: []string{t.TempDir(), "/definitely/missing"}}
	p := landlockPolicyFor(spec, "/tmp/ssh-x/agent.1")
	if len(p.ReadWrite) != 1 || p.ReadWrite[0] != spec.WritableRoots[0] {
		t.Fatalf("missing roots must be dropped: %+v", p)
	}
	if !p.Network || p.UnixDirs[len(p.UnixDirs)-1] != "/tmp/ssh-x" {
		t.Fatalf("network policy: %+v", p)
	}
	got, err := decodeLandlockPolicy(p.encode())
	if err != nil || got.Network != p.Network || strings.Join(got.ReadWrite, ",") != strings.Join(p.ReadWrite, ",") || strings.Join(got.UnixDirs, ",") != strings.Join(p.UnixDirs, ",") {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	spec.Network = false
	if p := landlockPolicyFor(spec, "/tmp/ssh-x/agent.1"); p.Network || strings.Contains(strings.Join(p.UnixDirs, ","), "ssh") || strings.Contains(strings.Join(p.UnixDirs, ","), "resolve") {
		t.Fatalf("offline policy must not reach resolver or agent sockets: %+v", p)
	}
	spec.Mode = config.SandboxReadOnly
	if p := landlockPolicyFor(spec, ""); len(p.ReadWrite) != 0 {
		t.Fatalf("read-only mode grants writes: %+v", p)
	}
	for _, bad := range []string{"!!", b64("{"), b64(`{"rw":["relative"]}`), b64(`{"unix":["/a\u0000b"]}`)} {
		if _, err := decodeLandlockPolicy(bad); err == nil {
			t.Errorf("decodeLandlockPolicy(%q) accepted", bad)
		}
	}
}

func TestLandlockRuleset(t *testing.T) {
	fs := fakeFS{"/": true, "/ws": true, "/ws/file": false, "/dev/null": false, "/dev/tty": false, "/dev/pts": true, "/run/nscd": true}
	pol := landlockPolicy{ReadWrite: []string{"/ws", "/ws/file", "/gone"}, UnixDirs: []string{"/run/nscd", "/run/missing"}}

	rs := landlockRulesetFor(pol, allSupport(), fs.stat)
	if rs.HandledFS != llFSBase|llFSOptional || rs.HandledNet != llNetOptional || rs.Scoped != llScopeKnown {
		t.Fatalf("handled rights: %+v", rs)
	}
	rules := map[string]uint64{}
	for _, r := range rs.Rules {
		rules[r.Path] = r.Access
	}
	if rules["/"] != llRead {
		t.Errorf("root must be read/execute only: %#x", rules["/"])
	}
	if a := rules["/ws"]; a&llWriteFile == 0 || a&llMakeReg == 0 || a&llRemoveFile == 0 || a&llRefer == 0 || a&llTruncate == 0 || a&(llIoctlDev|llResolveUnix) != 0 {
		t.Errorf("writable root rights %#x", a)
	}
	if a := rules["/ws/file"]; a&^llFileRights != 0 || a&llWriteFile == 0 {
		t.Errorf("file rule must carry file rights only: %#x", a)
	}
	if _, ok := rules["/gone"]; ok {
		t.Error("missing path got a rule")
	}
	if a := rules["/dev/null"]; a&llWriteFile == 0 || a&llIoctlDev == 0 {
		t.Errorf("/dev/null rights %#x", a)
	}
	if a := rules["/run/nscd"]; a&llResolveUnix == 0 || a&llWriteFile != 0 {
		t.Errorf("nscd rights %#x", a)
	}

	pol.Network = true
	if rs := landlockRulesetFor(pol, allSupport(), fs.stat); rs.HandledNet != 0 {
		t.Errorf("network policy restricts network: %#x", rs.HandledNet)
	}

	abi1 := landlockSupport{ABI: 1, FS: llFSBase}
	rs = landlockRulesetFor(landlockPolicy{ReadWrite: []string{"/ws"}, UnixDirs: []string{"/run/nscd"}}, abi1, fs.stat)
	if rs.HandledFS != llFSBase || rs.HandledNet != 0 || rs.Scoped != 0 {
		t.Fatalf("ABI 1 ruleset: %+v", rs)
	}
	for _, r := range rs.Rules {
		if r.Access&^llFSBase != 0 {
			t.Errorf("rule %s uses rights the kernel lacks: %#x", r.Path, r.Access)
		}
		if r.Path == "/run/nscd" {
			t.Error("unix socket rule without RESOLVE_UNIX support")
		}
	}

	scope := landlockRulesetFor(landlockPolicy{Network: true, ScopeOnly: true}, allSupport(), fs.stat)
	if scope.HandledFS != 0 || scope.HandledNet != 0 || scope.Scoped != llScopeKnown || len(scope.Rules) != 0 {
		t.Fatalf("scope-only ruleset: %+v", scope)
	}
}

func TestLandlockSummary(t *testing.T) {
	s := landlockSummary(landlockSupport{ABI: 4, FS: llFSBase | llRefer | llTruncate, Net: llNetBindTCP | llNetConnectTCP})
	for _, want := range []string{"ABI 4", "UDP (including DNS) is not", "pathname unix sockets not restricted", "not enforced"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary %q lacks %q", s, want)
		}
	}
	if s := landlockSummary(allSupport()); !strings.Contains(s, "TCP and UDP restricted") || !strings.Contains(s, "scoped") {
		t.Errorf("full summary %q", s)
	}
}
