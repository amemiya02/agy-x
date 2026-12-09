//go:build !darwin && !linux && !windows

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

func applyFailurePrefix() string { return "" }

func networkIsolatedHere() bool { return false }

func nestedNow() bool { return false }

func probePlatform() Capabilities {
	return Capabilities{
		Platform:  runtime.GOOS,
		Mechanism: MechNone,
		Detail:    "agy-x has no OS sandbox for " + runtime.GOOS + "; only full-access profiles can run commands",
	}
}

func platformCommand(context.Context, Spec, []string) (*exec.Cmd, func(), error) {
	return nil, nil, fmt.Errorf("%w: no OS sandbox for %s", ErrUnavailable, runtime.GOOS)
}
