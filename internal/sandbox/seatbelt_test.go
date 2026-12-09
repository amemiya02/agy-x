package sandbox

import (
	"regexp"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

var sbplParamRef = regexp.MustCompile(`\(param "([A-Z_]+_[0-9]+)"\)`)

func seatbeltTestSpec() Spec {
	return Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     "/ws",
		Cwd:           "/ws",
		WritableRoots: []string{"/ws", `/tmp/evil") (allow default) ("`},
		ReadOnly:      []string{"/ws/.git/hooks", "/ws/agy-x.toml"},
		DenyRead:      []string{"/home/u/.ssh", "/home/u/new\nline"},
	}
}

func paramMap(t *testing.T, pol seatbeltPolicy) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, kv := range pol.Params {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed param %q", kv)
		}
		if _, dup := m[k]; dup {
			t.Fatalf("duplicate param %q", k)
		}
		m[k] = v
	}
	return m
}

func TestSeatbeltProfilePathsOnlyInParams(t *testing.T) {
	spec := seatbeltTestSpec()
	pol := seatbeltProfile(spec, seatbeltOptions{DenySockets: []string{"/run/agy-x"}, Pins: []string{"/ws/.git"}})
	params := paramMap(t, pol)
	for _, p := range append(append(append([]string{}, spec.WritableRoots...), spec.ReadOnly...), spec.DenyRead...) {
		if strings.Contains(pol.Profile, p) {
			t.Errorf("profile text contains path %q", p)
		}
	}
	if strings.Contains(pol.Profile, "allow default") {
		t.Fatal("injected SBPL reached the profile")
	}
	referenced := map[string]bool{}
	for _, r := range sbplParamRef.FindAllStringSubmatch(pol.Profile, -1) {
		if _, ok := params[r[1]]; !ok {
			t.Errorf("reference to undefined param %s", r[1])
		}
		referenced[r[1]] = true
	}
	for k := range params {
		if !referenced[k] {
			t.Errorf("param %s is never referenced", k)
		}
	}
	want := map[string]string{
		"WRITABLE_ROOT_0": "/ws",
		"WRITABLE_ROOT_1": `/tmp/evil") (allow default) ("`,
		"READ_ONLY_0":     "/ws/.git/hooks",
		"READ_ONLY_1":     "/ws/agy-x.toml",
		"DENY_READ_0":     "/home/u/.ssh",
		"DENY_READ_1":     "/home/u/new\nline",
		"PIN_0":           "/ws/.git",
		"DENY_SOCKET_0":   "/run/agy-x",
	}
	for k, v := range want {
		if params[k] != v {
			t.Errorf("param %s = %q, want %q", k, params[k], v)
		}
	}
}

func TestSeatbeltProfileOrdering(t *testing.T) {
	pol := seatbeltProfile(seatbeltTestSpec(), seatbeltOptions{Pins: []string{"/ws/.git"}})
	p := pol.Profile
	if !strings.HasPrefix(p, "(version 1)\n(deny default)\n") {
		t.Fatalf("profile must start deny-by-default:\n%s", p)
	}
	order := []string{
		"(allow file-read*)\n",
		"(deny file-read*\n  (subpath (param \"DENY_READ_0\"))",
		"(allow file-write*\n  (subpath (param \"WRITABLE_ROOT_0\"))",
		"(deny file-write*\n  (subpath (param \"READ_ONLY_0\"))",
		"(deny file-write-unlink\n  (literal (param \"PIN_0\"))",
		"(deny network-outbound",
	}
	last := -1
	for _, s := range order {
		i := strings.Index(p, s)
		if i < 0 {
			t.Fatalf("missing %q in\n%s", s, p)
		}
		if i <= last {
			t.Fatalf("%q out of order (last-match-wins) in\n%s", s, p)
		}
		last = i
	}
	if !strings.Contains(p, `(allow file-ioctl (require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty")))`) {
		t.Error("tty ioctl must be limited to sandbox-created ptys")
	}
}

func TestSeatbeltProfileNetwork(t *testing.T) {
	spec := seatbeltTestSpec()
	off := seatbeltProfile(spec, seatbeltOptions{}).Profile
	if strings.Contains(off, "(allow network-outbound)\n") || strings.Contains(off, "(allow network-bind)") {
		t.Fatal("network allowed without network access")
	}
	if strings.Contains(off, "com.apple.mDNSResponder") || strings.Contains(off, "com.apple.dnssd.service") {
		t.Fatal("DNS services reachable without network access")
	}
	if !strings.Contains(off, "(remote unix-socket (subpath (param \"SOCKET_ROOT_0\")))") {
		t.Fatal("unix sockets beneath writable roots must stay reachable")
	}
	for _, re := range seatbeltOfflineSocketRegexes {
		if !strings.Contains(off, re) {
			t.Errorf("offline deny regex %q missing", re)
		}
	}
	spec.Network = true
	on := seatbeltProfile(spec, seatbeltOptions{}).Profile
	for _, s := range []string{"(allow network-outbound)\n", "(allow network-inbound)\n", "(allow network-bind)\n", "com.apple.mDNSResponder"} {
		if !strings.Contains(on, s) {
			t.Errorf("network profile missing %q", s)
		}
	}
	for _, re := range seatbeltDeniedSocketRegexes {
		if !strings.Contains(on, re) {
			t.Errorf("command-execution socket %q must be denied with network too", re)
		}
	}
	if !strings.Contains(on, `(remote unix-socket (subpath (param "DENY_SOCKET_0")))`) {
		t.Error("DenyRead sockets must be denied with network")
	}
}

func TestSeatbeltProfileReadOnlyMode(t *testing.T) {
	spec := seatbeltTestSpec()
	spec.Mode = config.SandboxReadOnly
	pol := seatbeltProfile(spec, seatbeltOptions{Pins: []string{"/ws/.git"}})
	for _, kv := range pol.Params {
		if strings.HasPrefix(kv, "WRITABLE_ROOT_") || strings.HasPrefix(kv, "SOCKET_ROOT_") || strings.HasPrefix(kv, "PIN_") {
			t.Errorf("read-only profile has %q", kv)
		}
	}
	if strings.Contains(pol.Profile, "(allow file-write*\n  (subpath") {
		t.Fatal("read-only profile allows writes beneath a root")
	}
	if !strings.Contains(pol.Profile, `(literal "/dev/null")`) {
		t.Fatal("devices must stay writable")
	}
}
