//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
)

// bwrapCandidates are the only locations bubblewrap is trusted from. A PATH
// lookup could pick up a binary planted by the agent inside a writable root.
var bwrapCandidates = []string{"/usr/bin/bwrap", "/bin/bwrap", "/usr/local/bin/bwrap"}

// linuxState is the probed Linux sandbox configuration.
type linuxState struct {
	caps        Capabilities
	bwrap       string          // trusted bwrap path when bubblewrap works
	landlock    landlockSupport // ABI 0 when Landlock cannot be applied
	netIsolated bool            // the active mechanism denies TCP without network
}

var (
	linuxOnce  sync.Once
	linuxCache linuxState
)

func linuxProbeCached() linuxState {
	linuxOnce.Do(func() { linuxCache = probeLinux() })
	return linuxCache
}

func probePlatform() Capabilities { return linuxProbeCached().caps }

// applyFailurePrefix is how bubblewrap reports setup failures.
func applyFailurePrefix() string {
	if linuxProbeCached().bwrap != "" {
		return "bwrap: "
	}
	return ""
}

func networkIsolatedHere() bool { return linuxProbeCached().netIsolated }

// nestedNow re-probes and reports whether a host sandbox now prevents every
// Linux mechanism from being layered.
func nestedNow() bool {
	st := probeLinux()
	return st.caps.Nested && !st.caps.Available
}

func probeLinux() linuxState {
	st := linuxState{caps: Capabilities{Platform: "linux", Mechanism: MechNone}}
	var notes []string
	// Read before the Landlock self-test, which sets no_new_privs on one of
	// this process's threads (possibly the one /proc/self/status reports).
	evidence := confinementEvidence()

	if path, err := findBwrap(); err != nil {
		notes = append(notes, err.Error())
	} else if code, stderr, err := runBwrapProbe(path); err != nil {
		notes = append(notes, fmt.Sprintf("bubblewrap probe failed (exit %d): %s", code, oneLine(string(stderr), 300)))
	} else {
		st.bwrap = path
	}

	sup, err := landlockProbeSupport()
	if err == nil {
		err = landlockSelfTest(sup)
	}
	if err != nil {
		notes = append(notes, "Landlock unavailable: "+err.Error())
	} else {
		st.landlock = sup
	}

	st.caps.Nested = evidence != ""

	switch {
	case st.bwrap != "":
		st.caps.Mechanism = MechBwrap
		st.caps.Available = true
		st.caps.Network = true
		st.caps.ReadDeny = true
		st.caps.WriteDeny = true
		st.netIsolated = true
		detail := "bubblewrap " + st.bwrap + " (mount, PID, IPC and network namespaces)"
		if st.landlock.Scoped&llScopeAbstractUnix != 0 {
			detail += "; Landlock scopes abstract unix sockets when network is allowed"
		} else {
			detail += "; abstract unix sockets of the host are reachable when network is allowed"
		}
		notes = append([]string{detail}, notes...)
	case st.landlock.ABI > 0:
		st.caps.Mechanism = MechLandlock
		st.caps.Available = true
		tcp := st.landlock.Net&(llNetBindTCP|llNetConnectTCP) == llNetBindTCP|llNetConnectTCP
		udp := st.landlock.Net&(llNetBindUDP|llNetConnectSendUDP) == llNetBindUDP|llNetConnectSendUDP
		st.caps.Network = tcp && udp
		st.netIsolated = tcp
		notes = append([]string{landlockSummary(st.landlock)}, notes...)
	}
	if evidence != "" {
		notes = append(notes, "host sandbox detected ("+evidence+")")
	}
	st.caps.Detail = strings.Join(notes, "; ")
	return st
}

// findBwrap returns a bubblewrap binary that only root can have modified.
func findBwrap() (string, error) {
	for _, c := range bwrapCandidates {
		p, err := trustedRootExecutable(c)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("bubblewrap at %s not trusted: %v", c, err)
		}
	}
	return "", errors.New("bubblewrap (bwrap) is not installed in /usr/bin, /bin or /usr/local/bin")
}

// trustedRootExecutable resolves p and checks that the file and every
// directory above it are owned by root and not writable by group or others.
func trustedRootExecutable(p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", real)
	}
	for cur := real; ; cur = filepath.Dir(cur) {
		fi, err := os.Stat(cur)
		if err != nil {
			return "", err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 {
			return "", fmt.Errorf("%s is not owned by root", cur)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return "", fmt.Errorf("%s is writable by group or others", cur)
		}
		if filepath.Dir(cur) == cur {
			return real, nil
		}
	}
}

func trueBinary() string {
	for _, p := range []string{"/usr/bin/true", "/bin/true"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return "/bin/true"
}

// runBwrapProbe runs /bin/true under a spec exercising every mount type a
// real command uses (writable bind, read-only bind, pin, tmpfs, file mask,
// network namespace).
func runBwrapProbe(bwrap string) (int, []byte, error) {
	dir, err := os.MkdirTemp("", "agy-x-bwrap-probe-")
	if err != nil {
		return -1, []byte(err.Error()), err
	}
	defer os.RemoveAll(dir)
	dir = canonicalLoose(dir)
	ro := filepath.Join(dir, "protected", "ro")
	hiddenDir := filepath.Join(dir, "hidden")
	hiddenFile := filepath.Join(dir, "hidden.txt")
	for _, d := range []string{ro, hiddenDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return -1, []byte(err.Error()), err
		}
	}
	if err := os.WriteFile(hiddenFile, nil, 0o600); err != nil {
		return -1, []byte(err.Error()), err
	}
	spec := Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     dir,
		Cwd:           dir,
		WritableRoots: []string{dir},
		ReadOnly:      []string{ro},
		DenyRead:      []string{hiddenFile},
	}
	args := bwrapArgs(spec, bwrapOptions{Hide: []string{hiddenDir}, Pins: pinTargets(spec)}, []string{trueBinary()})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwrap, args...)
	cmd.Dir = "/"
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
		stderr.WriteString(err.Error())
	}
	return code, stderr.Bytes(), err
}

// confinementEvidence describes signs that this process already runs inside
// a container or sandbox ("" when there are none).
func confinementEvidence() string {
	var ev []string
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			switch {
			case k == "Seccomp" && v == "2":
				ev = append(ev, "seccomp filter")
			case k == "NoNewPrivs" && v == "1":
				ev = append(ev, "no_new_privs")
			}
		}
	}
	if b, err := os.ReadFile("/proc/self/uid_map"); err == nil {
		if f := strings.Fields(string(b)); len(f) != 3 || f[0] != "0" || f[1] != "0" || f[2] != "4294967295" {
			ev = append(ev, "user namespace")
		}
	}
	for _, m := range []struct{ path, name string }{
		{"/.dockerenv", "docker"},
		{"/run/.containerenv", "container engine"},
		{"/.flatpak-info", "flatpak"},
	} {
		if _, err := os.Lstat(m.path); err == nil {
			ev = append(ev, m.name)
		}
	}
	if c := os.Getenv("container"); c != "" {
		ev = append(ev, "container="+oneLine(c, 40))
	}
	return strings.Join(ev, ", ")
}

func platformCommand(ctx context.Context, spec Spec, argv []string) (*exec.Cmd, func(), error) {
	st := linuxProbeCached()
	switch {
	case st.bwrap != "":
		ensureWorkspaceStateDirs(spec)
		inner := argv
		if spec.Network && st.landlock.Scoped&llScopeAbstractUnix != 0 {
			// With the host network namespace, abstract unix sockets (X11,
			// D-Bus) stay reachable; Landlock scoping closes them.
			exe, err := paths.Executable()
			if err != nil {
				return nil, nil, fmt.Errorf("%w: cannot locate the agy-x executable: %v", ErrUnavailable, err)
			}
			inner = landlockHelperArgv(exe, landlockPolicy{Network: true, ScopeOnly: true}, argv)
		}
		hide := linuxHiddenPaths(os.Getuid(), spec.Network, envValue(spec.Env, "XDG_RUNTIME_DIR"), agyxSocketDirs())
		args := bwrapArgs(spec, bwrapOptions{Hide: hide, Pins: pinTargets(spec)}, inner)
		return exec.CommandContext(ctx, st.bwrap, args...), func() {}, nil
	case st.landlock.ABI > 0:
		exe, err := paths.Executable()
		if err != nil {
			return nil, nil, fmt.Errorf("%w: cannot locate the agy-x executable for the Landlock helper: %v", ErrUnavailable, err)
		}
		pol := landlockPolicyFor(spec, envValue(spec.Env, "SSH_AUTH_SOCK"))
		full := landlockHelperArgv(exe, pol, argv)
		return exec.CommandContext(ctx, full[0], full[1:]...), func() {}, nil
	case st.caps.Nested:
		return nil, nil, fmt.Errorf("%w: %s", ErrNestedSandbox, st.caps.Detail)
	default:
		return nil, nil, fmt.Errorf("%w: %s", ErrUnavailable, st.caps.Detail)
	}
}

// landlockHelperArgv is the re-exec command line of the Landlock helper.
func landlockHelperArgv(exe string, pol landlockPolicy, argv []string) []string {
	out := []string{exe, "sbx", landlockExecFlag, pol.encode(), "--"}
	return append(out, argv...)
}

// envValue returns the last value of key in env (nil env: the process
// environment).
func envValue(env []string, key string) string {
	if env == nil {
		return os.Getenv(key)
	}
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}
