//go:build !linux

package sandbox

import (
	"fmt"
	"io"
	"runtime"
)

// landlockExecMain is the Linux re-exec helper; Landlock exists only on Linux.
func landlockExecMain(_ []string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "agy-x: %s is a Linux-only helper (Landlock is not available on %s)\n", landlockExecFlag, runtime.GOOS)
	return exitCannotRun
}
