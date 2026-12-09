//go:build darwin

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

const sandboxExecPath = "/usr/bin/sandbox-exec"

// applyFailurePrefix is how sandbox-exec reports a failed sandbox_apply.
func applyFailurePrefix() string { return "sandbox-exec: sandbox_apply: " }

func networkIsolatedHere() bool { return true }

func checkSandboxExec() error {
	fi, err := os.Stat(sandboxExecPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%w: %s is not an executable file", ErrUnavailable, sandboxExecPath)
	}
	return nil
}

func platformCommand(ctx context.Context, spec Spec, argv []string) (*exec.Cmd, func(), error) {
	if err := checkSandboxExec(); err != nil {
		return nil, nil, err
	}
	pol := seatbeltProfile(spec, seatbeltOptions{DenySockets: agyxSocketDirs(), Pins: pinTargets(spec)})
	cmd := exec.CommandContext(ctx, sandboxExecPath, seatbeltArgs(pol, argv)...)
	return cmd, func() {}, nil
}

func seatbeltArgs(pol seatbeltPolicy, argv []string) []string {
	args := make([]string, 0, 2+2*len(pol.Params)+1+len(argv))
	args = append(args, "-p", pol.Profile)
	for _, p := range pol.Params {
		args = append(args, "-D", p)
	}
	args = append(args, "--")
	return append(args, argv...)
}

func probePlatform() Capabilities {
	c := Capabilities{Platform: "darwin", Mechanism: MechNone}
	if err := checkSandboxExec(); err != nil {
		c.Detail = err.Error()
		return c
	}
	c.Mechanism = MechSeatbelt
	code, stderr, err := runSeatbeltProbe()
	switch {
	case err == nil:
		c.Available = true
		c.Network = true
		c.ReadDeny = true
		c.WriteDeny = true
		c.Detail = "sandbox-exec applied a deny-by-default profile"
	case isNestedApplyError("darwin", code, stderr):
		c.Nested = true
		c.Detail = "already running inside a macOS sandbox; Seatbelt profiles cannot be nested (sandbox_apply: Operation not permitted)"
	default:
		c.Detail = fmt.Sprintf("sandbox-exec probe failed (exit %d): %s", code, oneLine(string(stderr), 300))
	}
	return c
}

// runSeatbeltProbe applies a profile generated exactly like a real one (so a
// profile the running macOS cannot compile is caught) and runs /usr/bin/true.
func runSeatbeltProbe() (int, []byte, error) {
	tmp := canonicalLoose(os.TempDir())
	spec := Spec{
		Mode:          config.SandboxWorkspaceWrite,
		Workspace:     tmp,
		Cwd:           "/",
		WritableRoots: []string{tmp},
		ReadOnly:      []string{filepath.Join(tmp, ".agy-x-probe-protected")},
		DenyRead:      []string{filepath.Join(tmp, ".agy-x-probe-denied")},
	}
	pol := seatbeltProfile(spec, seatbeltOptions{
		DenySockets: []string{filepath.Join(tmp, ".agy-x-probe-socket")},
		Pins:        []string{tmp},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sandboxExecPath, seatbeltArgs(pol, []string{"/usr/bin/true"})...)
	cmd.Dir = "/"
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
	}
	return code, stderr.Bytes(), err
}

// nestedNow runs an uncached probe and reports whether a host sandbox blocks
// sandbox_apply.
func nestedNow() bool {
	code, stderr, err := runSeatbeltProbe()
	return err != nil && isNestedApplyError("darwin", code, stderr)
}
