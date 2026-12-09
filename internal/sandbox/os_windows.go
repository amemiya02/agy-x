//go:build windows

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// forwardedSignals: Ctrl-C reaches agy-x; proc.Group.Terminate forwards it to
// the command's process group as CTRL_BREAK (a new process group ignores
// Ctrl-C).
var forwardedSignals = []os.Signal{os.Interrupt}

// killTree kills the process; the rest of the tree dies with the Job Object
// owned by proc.Group.
func killTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func exitStatus(ps *os.ProcessState) int {
	if ps == nil {
		return exitCannotRun
	}
	return ps.ExitCode()
}

// detachTerminal is a no-op: Windows consoles have no TIOCSTI equivalent
// reachable through an inherited handle, and job control does not apply.
func detachTerminal(*exec.Cmd, *os.File) {}

// setShellCmdLine passes `cmd.exe /d /s /c <line>` verbatim. Go's argument
// quoting follows CommandLineToArgvW rules, which cmd.exe does not use; with
// /s, cmd.exe strips exactly the outer quotes added here.
func setShellCmdLine(cmd *exec.Cmd) {
	a := cmd.Args
	if len(a) != 5 || !strings.EqualFold(filepath.Base(a[0]), "cmd.exe") || a[1] != "/d" || a[2] != "/s" || a[3] != "/c" {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = a[0] + ` /d /s /c "` + a[4] + `"`
}

// userCanWrite reports whether the current (unsandboxed) user could write p,
// or create it in its nearest existing ancestor, by opening it for writing
// without modifying it.
func userCanWrite(p string) bool {
	if fi, err := os.Lstat(p); err == nil {
		access := uint32(windows.FILE_WRITE_DATA)
		if fi.IsDir() {
			access = winFileWriteData | winFileAppendData // FILE_ADD_FILE | FILE_ADD_SUBDIRECTORY
		}
		return canOpen(p, access)
	}
	for cur := filepath.Dir(p); ; cur = filepath.Dir(cur) {
		if fi, err := os.Stat(cur); err == nil {
			return fi.IsDir() && canOpen(cur, winFileWriteData|winFileAppendData)
		}
		if filepath.Dir(cur) == cur {
			return false
		}
	}
}

func canOpen(p string, access uint32) bool {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}

// ownedByCurrentUser: %TEMP% is normally the account's own. Where TMP or
// TEMP points at a shared dir, the sweep still removes only real directories
// with agy-x's probe names that are older than its age, and RemoveAll does
// not follow junctions or symlinks.
func ownedByCurrentUser(os.FileInfo) bool { return true }
