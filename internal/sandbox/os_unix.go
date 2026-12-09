//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

var forwardedSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// killTree kills the command's process group when it leads one (proc.Start),
// otherwise just the process.
func killTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if a := cmd.SysProcAttr; a != nil && a.Setpgid && a.Pgid == 0 {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return cmd.Process.Kill()
}

// exitStatus maps a finished process to a shell-style exit code
// (128+signal for signal deaths).
func exitStatus(ps *os.ProcessState) int {
	if ps == nil {
		return exitCannotRun
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// detachTerminal detaches the child from the controlling terminal when its
// stdin is that terminal. The child runs in its own process group, so it
// would otherwise be stopped by SIGTTIN/SIGTTOU on terminal I/O, and without
// a controlling terminal TIOCSTI cannot inject input into the agent's shell.
func detachTerminal(cmd *exec.Cmd, stdin *os.File) {
	if !isControllingTerminal(stdin) {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Noctty = true
}

func isControllingTerminal(f *os.File) bool {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return false
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer tty.Close()
	var ct unix.Stat_t
	if err := unix.Fstat(int(tty.Fd()), &ct); err != nil {
		return false
	}
	return ct.Rdev == st.Rdev
}

// userCanWrite reports whether the current user could write p, or create it
// in its nearest existing ancestor, outside any sandbox.
func userCanWrite(p string) bool {
	if _, err := os.Lstat(p); err == nil {
		if unix.Access(p, unix.W_OK) == nil {
			return true
		}
		return unix.Access(filepath.Dir(p), unix.W_OK) == nil
	}
	for cur := filepath.Dir(p); ; cur = filepath.Dir(cur) {
		if fi, err := os.Stat(cur); err == nil {
			return fi.IsDir() && unix.Access(cur, unix.W_OK) == nil
		}
		if filepath.Dir(cur) == cur {
			return false
		}
	}
}

// setShellCmdLine is needed only on Windows (cmd.exe quoting).
func setShellCmdLine(*exec.Cmd) {}

// ownedByCurrentUser reports whether fi belongs to this process's uid: the
// temp dir may be shared, as /tmp is.
func ownedByCurrentUser(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
