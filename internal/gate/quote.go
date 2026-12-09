package gate

import (
	"fmt"
	"runtime"
	"strings"
)

// Shell dialects of the command line sandbox.ShellArgv builds.
const (
	shellPOSIX      = "posix"      // sh -c, or $SHELL -c when it is bash, zsh, dash or ksh
	shellPowerShell = "powershell" // powershell.exe / pwsh.exe -Command
	shellCmd        = "cmd"        // cmd.exe /d /s /c
)

// shellDialect returns the dialect ShellArgv uses on this platform for the
// configured Windows shell (sandbox.canonicalWindowsShell maps the same way).
func shellDialect(windowsShell string) string {
	if runtime.GOOS != "windows" {
		return shellPOSIX
	}
	return windowsDialect(windowsShell)
}

func windowsDialect(windowsShell string) string {
	if strings.TrimSuffix(strings.ToLower(strings.TrimSpace(windowsShell)), ".exe") == "cmd" {
		return shellCmd
	}
	return shellPowerShell
}

// quoteArg quotes one argument for dialect. Arguments made only of
// characters that no supported shell treats specially stay bare so commands
// remain readable. A leading "-" is never emitted: callers pass paths, and a
// path such as "-rf.py" becomes "./-rf.py" so tools cannot read it as a flag.
func quoteArg(dialect, s string) (string, error) {
	if strings.HasPrefix(s, "-") {
		s = "./" + s
	}
	if s != "" && isBare(dialect, s) {
		return s, nil
	}
	switch dialect {
	case shellPowerShell:
		// Single-quoted strings are verbatim; ' is doubled.
		return "'" + strings.ReplaceAll(s, "'", "''") + "'", nil
	case shellCmd:
		// cmd.exe expands %VAR% and (with delayed expansion) !VAR! even inside
		// double quotes, and a double quote cannot be escaped inside them.
		if strings.ContainsAny(s, "%!\"\r\n") {
			return "", fmt.Errorf("cannot quote %q safely for cmd.exe", s)
		}
		return `"` + s + `"`, nil
	default:
		if strings.ContainsRune(s, 0) {
			return "", fmt.Errorf("cannot quote %q: contains NUL", s)
		}
		// Single quotes are verbatim in every POSIX shell; ' is spelled '\''.
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'", nil
	}
}

// isBare reports whether s needs no quoting in dialect. The sets are
// deliberately small: "=" (zsh =cmd expansion), "~", "%", "^", "#", "@" and
// "," (PowerShell) and every glob or expansion character are quoted.
func isBare(dialect, s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '.' || r == '/' || r == '-' || r == '+' || r == ':':
		case r == '\\' && dialect != shellPOSIX:
		default:
			return false
		}
	}
	return true
}

// quoteList quotes and space-joins items.
func quoteList(dialect string, items []string) (string, error) {
	out := make([]string, 0, len(items))
	for _, it := range items {
		q, err := quoteArg(dialect, it)
		if err != nil {
			return "", err
		}
		out = append(out, q)
	}
	return strings.Join(out, " "), nil
}

// displayInDir renders "run cmdline in dir" for humans and the model: the
// form each shell itself would accept.
func displayInDir(dialect, dir, cmdline string) string {
	if dir == "" || dir == "." {
		return cmdline
	}
	q, err := quoteArg(dialect, dir)
	if err != nil {
		q = dir
	}
	if dialect == shellPowerShell {
		return "Set-Location " + q + "; " + cmdline
	}
	return "cd " + q + " && " + cmdline
}
