package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// posixShells are the shells ShellArgv accepts from $SHELL.
var posixShells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true}

// ShellArgv returns argv that runs commandLine with the platform shell:
// POSIX: $SHELL if it is a POSIX shell (sh, bash, zsh, dash, ksh), else /bin/sh, with -c.
// Windows: powershell -NoProfile -NonInteractive -Command / pwsh / cmd /d /s /c per cfg windows_shell.
func ShellArgv(commandLine, windowsShell string) []string {
	if runtime.GOOS == "windows" {
		return windowsShellArgv(commandLine, windowsShell)
	}
	return posixShellArgv(commandLine, os.Getenv("SHELL"))
}

func posixShellArgv(commandLine, shellEnv string) []string {
	sh := "/bin/sh"
	if shellEnv != "" && filepath.IsAbs(shellEnv) && posixShells[filepath.Base(shellEnv)] {
		if fi, err := os.Stat(shellEnv); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			sh = shellEnv
		}
	}
	return []string{sh, "-c", commandLine}
}

// canonicalWindowsShell maps a configured windows_shell to powershell, pwsh or cmd.
func canonicalWindowsShell(s string) string {
	switch strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".exe") {
	case "pwsh":
		return "pwsh"
	case "cmd":
		return "cmd"
	default:
		return "powershell"
	}
}

func windowsShellArgv(commandLine, windowsShell string) []string {
	switch canonicalWindowsShell(windowsShell) {
	case "pwsh":
		return []string{"pwsh.exe", "-NoProfile", "-NonInteractive", "-Command", commandLine}
	case "cmd":
		return []string{"cmd.exe", "/d", "/s", "/c", commandLine}
	default:
		return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", commandLine}
	}
}
