package sandbox

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Mechanism names reported by Probe.
const (
	MechSeatbelt        = "seatbelt"
	MechBwrap           = "bwrap"
	MechLandlock        = "landlock"
	MechRestrictedToken = "restricted-token+job"
	MechNone            = "none"
)

// Capabilities describes what the platform sandbox can enforce here.
type Capabilities struct {
	Platform  string // darwin | linux | windows
	Mechanism string // seatbelt | bwrap | landlock | restricted-token+job | none
	Available bool
	Network   bool // can isolate network
	ReadDeny  bool // can hide deny_read paths
	// WriteDeny reports whether ReadOnly subpaths inside writable roots are
	// enforced (Landlock cannot carve exceptions out of a writable root).
	WriteDeny bool
	// Nested reports that this process already runs inside a host OS sandbox.
	// When the host sandbox prevents layering, Available is false.
	Nested bool
	Detail string // human-readable diagnostics (for doctor)
}

var (
	probeOnce sync.Once
	probeCaps Capabilities
)

// Probe reports the platform sandbox capabilities. It runs real checks once
// per process (spawning a trivial sandboxed command) and caches the result.
func Probe() Capabilities {
	probeOnce.Do(func() { probeCaps = probePlatform() })
	return probeCaps
}

// probeDirPrefixes name the temp dirs the bwrap (Linux) and token (Windows)
// probes create; the seatbelt probe creates none.
var probeDirPrefixes = []string{"agy-x-bwrap-probe-", "agy-x-token-probe-"}

// SweepProbeDirs removes this account's probe temp dirs older than age and
// returns how many it removed. A probe that a hook stopped waiting for at
// its deadline cannot remove its own dir, because the hook process exits
// first; the daemon sweeps at start. age spares a probe still running.
func SweepProbeDirs(age time.Duration) int {
	return sweepProbeDirs(os.TempDir(), probeDirPrefixes, age, time.Now())
}

func sweepProbeDirs(tmp string, prefixes []string, age time.Duration, now time.Time) int {
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		// The entry's own type: a link named like a probe dir is not a dir.
		if !e.IsDir() || !hasAnyPrefix(e.Name(), prefixes) {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) < age || !ownedByCurrentUser(fi) {
			continue
		}
		if os.RemoveAll(filepath.Join(tmp, e.Name())) == nil {
			n++
		}
	}
	return n
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// isNestedApplyError reports whether a sandbox launcher failed while applying
// the sandbox (before the target command was executed) because the current
// process is already confined by another sandbox. goos selects the launcher
// vocabulary; stderr is the launcher's error output.
func isNestedApplyError(goos string, exitCode int, stderr []byte) bool {
	first := firstLine(stderr)
	switch goos {
	case "darwin":
		// sandbox-exec exits with EX_OSERR (71) when sandbox_apply fails.
		return exitCode == 71 && first == "sandbox-exec: sandbox_apply: Operation not permitted"
	case "linux":
		if exitCode == 0 || !strings.HasPrefix(first, "bwrap: ") {
			return false
		}
		for _, s := range bwrapNamespaceErrors {
			if strings.Contains(first, s) {
				return true
			}
		}
	}
	return false
}

// bwrapNamespaceErrors are bubblewrap setup failures caused by a confining
// environment (no user namespaces, seccomp, read-only proc/mount restrictions).
var bwrapNamespaceErrors = []string{
	"No permissions to create new namespace",
	"Creating new namespace failed",
	"setting up uid map",
	"setting up gid map",
	"unshare failed",
	"Can't mount proc",
	"Failed to make / slave",
	"Failed to mount tmpfs",
	"loopback: Failed",
	"Operation not permitted",
}

func firstLine(b []byte) string {
	b = bytes.TrimLeft(b, "\r\n")
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[:i]
	}
	return strings.TrimRight(string(b), "\r ")
}
