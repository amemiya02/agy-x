package sandbox

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIsNestedApplyError(t *testing.T) {
	cases := []struct {
		goos   string
		code   int
		stderr string
		want   bool
	}{
		{"darwin", 71, "sandbox-exec: sandbox_apply: Operation not permitted\n", true},
		{"darwin", 71, "\nsandbox-exec: sandbox_apply: Operation not permitted\r\n", true},
		// The command itself printing the text, with its own exit code.
		{"darwin", 1, "sandbox-exec: sandbox_apply: Operation not permitted\n", false},
		{"darwin", 71, "sandbox-exec: sandbox_apply: Operation not permitted (extra)\n", false},
		{"darwin", 71, "touch: /x: Operation not permitted\n", false},
		{"darwin", 71, "sandbox-exec: invalid profile\n", false},
		{"darwin", 71, "", false},
		{"linux", 1, "bwrap: No permissions to create new namespace, likely because the kernel does not allow non-privileged user namespaces.\n", true},
		{"linux", 1, "bwrap: Creating new namespace failed: Operation not permitted\n", true},
		{"linux", 1, "bwrap: setting up uid map: Permission denied\n", true},
		{"linux", 1, "bwrap: Can't mount proc on /newroot/proc: Operation not permitted\n", true},
		{"linux", 0, "bwrap: Creating new namespace failed: Operation not permitted\n", false},
		{"linux", 1, "bwrap: Can't find source path /nope: No such file or directory\n", false},
		{"linux", 1, "sh: bwrap: Creating new namespace failed\n", false},
		{"linux", 1, "make: *** [all] Error 1\nbwrap: Creating new namespace failed\n", false},
		{"windows", 1, "sandbox-exec: sandbox_apply: Operation not permitted\n", false},
	}
	for _, c := range cases {
		if got := isNestedApplyError(c.goos, c.code, []byte(c.stderr)); got != c.want {
			t.Errorf("isNestedApplyError(%s, %d, %q) = %v, want %v", c.goos, c.code, c.stderr, got, c.want)
		}
	}
}

func TestStderrSinkHolding(t *testing.T) {
	const prefix = "sandbox-exec: sandbox_apply: "
	write := func(s *stderrSink, parts ...string) {
		for _, p := range parts {
			s.Write([]byte(p))
		}
	}
	// A launcher failure is withheld completely.
	var out bytes.Buffer
	s := &stderrSink{out: &out, tail: newTailBuffer(1 << 10), prefix: prefix, holding: true}
	write(s, "sandbox-exec: sand", "box_apply: Operation not permitted\n")
	if out.Len() != 0 || !s.withheldApplyFailure() || string(s.held()) != "sandbox-exec: sandbox_apply: Operation not permitted\n" {
		t.Fatalf("launcher error leaked or lost: out=%q held=%q", out.String(), s.held())
	}
	s.release()
	if out.String() != "sandbox-exec: sandbox_apply: Operation not permitted\n" {
		t.Fatalf("release: %q", out.String())
	}

	// Ordinary output is forwarded as soon as it diverges from the prefix.
	out.Reset()
	s = &stderrSink{out: &out, tail: newTailBuffer(1 << 10), prefix: prefix, holding: true}
	write(s, "sand", "wich\n", "more\n")
	if out.String() != "sandwich\nmore\n" || s.withheldApplyFailure() {
		t.Fatalf("diverging output: %q", out.String())
	}

	// Output that merely starts like the launcher error is released once it
	// continues past the first line.
	out.Reset()
	s = &stderrSink{out: &out, tail: newTailBuffer(1 << 10), prefix: prefix, holding: true}
	write(s, "sandbox-exec: sandbox_apply: fake\n", "second line\n")
	if out.String() != "sandbox-exec: sandbox_apply: fake\nsecond line\n" || s.withheldApplyFailure() {
		t.Fatalf("multi-line output withheld: %q", out.String())
	}

	// The tail always records everything.
	if got := string(s.tail.Bytes()); got != "sandbox-exec: sandbox_apply: fake\nsecond line\n" {
		t.Fatalf("tail %q", got)
	}
}

func TestTailBuffer(t *testing.T) {
	tb := newTailBuffer(8)
	tb.Write([]byte("0123"))
	tb.Write([]byte("456789"))
	if got := string(tb.Bytes()); got != "23456789" {
		t.Fatalf("tail %q", got)
	}
	tb.Write([]byte("abcdefghijk"))
	if got := string(tb.Bytes()); got != "defghijk" {
		t.Fatalf("tail %q", got)
	}
}

func TestProbeCached(t *testing.T) {
	a, b := Probe(), Probe()
	if a != b {
		t.Fatalf("Probe not stable: %+v vs %+v", a, b)
	}
	if a.Platform == "" || a.Mechanism == "" {
		t.Fatalf("incomplete capabilities %+v", a)
	}
	if a.Available && a.Mechanism == MechNone {
		t.Fatalf("available without a mechanism: %+v", a)
	}
}

// TestSweepProbeDirsRemovesOnlyStaleProbeDirs: stale probe dirs go, with
// their contents; a fresh one, other names, and a file or a link named like
// a probe dir stay, and the link's target is not touched.
func TestSweepProbeDirsRemovesOnlyStaleProbeDirs(t *testing.T) {
	tmp := t.TempDir()
	old := time.Now().Add(-time.Hour)
	mk := func(name string, mtime time.Time) string {
		p := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Join(p, "protected", "ro"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "hidden.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := []string{mk("agy-x-bwrap-probe-1", old), mk("agy-x-token-probe-2", old)}
	keep := []string{mk("agy-x-bwrap-probe-3", time.Now()), mk("agy-x-other-4", old)}
	file := filepath.Join(tmp, "agy-x-bwrap-probe-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(file, old, old)
	keep = append(keep, file)
	target := mk("target", old)
	link := filepath.Join(tmp, "agy-x-bwrap-probe-link")
	if err := os.Symlink(target, link); err == nil {
		keep = append(keep, link)
	}

	if n := sweepProbeDirs(tmp, probeDirPrefixes, time.Minute, time.Now()); n != len(stale) {
		t.Fatalf("removed %d dirs, want %d", n, len(stale))
	}
	for _, p := range stale {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s was not removed: %v", p, err)
		}
	}
	for _, p := range append(keep, filepath.Join(target, "hidden.txt")) {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

// CI sets AGYX_REQUIRE_SANDBOX=1 where the sandbox must work, so that a
// probe regression fails there instead of sending the tests that follow
// Probe() down their "unavailable" branches.
func TestProbeRequired(t *testing.T) {
	c := Probe()
	t.Logf("Probe: %+v", c)
	if os.Getenv("AGYX_REQUIRE_SANDBOX") == "1" && !c.Available {
		t.Fatalf("AGYX_REQUIRE_SANDBOX=1 but the sandbox is unavailable: %s", c.Detail)
	}
}

func TestCapabilitiesCache(t *testing.T) {
	c := Capabilities{Platform: runtime.GOOS, Mechanism: MechNone, Detail: "x"}
	b, err := EncodeCache(c)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := DecodeCache(b); !ok || got != c {
		t.Fatalf("round trip = %+v, %v", got, ok)
	}
	// A file from another build, from before the stamp, or for another
	// platform is ignored.
	for _, in := range []string{
		`{"build":"0.0.1+old","Platform":"` + runtime.GOOS + `","Available":true}`,
		`{"Platform":"` + runtime.GOOS + `","Available":true}`,
		strings.Replace(string(b), runtime.GOOS, "plan9", 1),
		`{`,
	} {
		if got, ok := DecodeCache([]byte(in)); ok {
			t.Fatalf("DecodeCache(%s) = %+v, true", in, got)
		}
	}
}
