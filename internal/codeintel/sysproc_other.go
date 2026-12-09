//go:build !windows

package codeintel

import "os/exec"

// configureSysProcAttr is a no-op on POSIX: internal/proc puts the server in
// its own process group.
func configureSysProcAttr(*exec.Cmd) {}
