//go:build windows

package vcs

import (
	"os/exec"
	"syscall"
)

// createNoWindow keeps console windows from flashing up when the daemon (which
// has no console) spawns git.
const createNoWindow = 0x08000000

func configureCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
