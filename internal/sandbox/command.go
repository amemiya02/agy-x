package sandbox

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

// waitDelay bounds how long Wait waits for stdio copying after the command
// exits (a background process may still hold an inherited pipe).
const waitDelay = time.Second

// Command builds a sandboxed *exec.Cmd running argv under spec. cleanup
// must be called after the process exits (temp profiles, handles).
//
// Start the command with proc.Start so the whole tree is killed on timeout or
// cancellation; ctx cancellation kills the process group (POSIX) or the
// process (Windows, where the Job Object owned by proc.Group kills the rest).
// full-access mode runs argv directly. When the platform sandbox cannot be
// used the error wraps ErrUnavailable, or is ErrNestedSandbox when a host
// sandbox prevents layering (detected by Probe on Linux and Windows; on macOS
// sandbox-exec itself fails with "sandbox_apply: Operation not permitted",
// which Main detects before the command runs).
func Command(ctx context.Context, spec Spec, argv []string) (cmd *exec.Cmd, cleanup func(), err error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, errors.New("sandbox: empty command")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := spec.validate(); err != nil {
		return nil, nil, err
	}
	if spec.Mode == config.SandboxFullAccess {
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
		cleanup = func() {}
	} else {
		cmd, cleanup, err = platformCommand(ctx, spec, argv)
		if err != nil {
			return nil, nil, err
		}
	}
	if cmd.Dir == "" {
		cmd.Dir = spec.cwdOrPrimary()
	}
	if cmd.Env == nil && spec.Env != nil {
		cmd.Env = spec.Env
	}
	prepareCommand(cmd)
	return cmd, cleanup, nil
}

// prepareCommand makes context cancellation kill the whole process group,
// bounds Wait's stdio drain and passes a cmd.exe command line verbatim.
func prepareCommand(cmd *exec.Cmd) {
	setShellCmdLine(cmd)
	cmd.Cancel = func() error { return killTree(cmd) }
	cmd.WaitDelay = waitDelay
}
