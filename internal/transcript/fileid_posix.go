//go:build !windows

package transcript

import (
	"fmt"
	"os"
	"syscall"
)

// openShared opens path read-only. POSIX lets the writer rename or unlink
// the file while it is open.
func openShared(path string) (*os.File, error) { return os.Open(path) }

// identityOf returns "dev:ino" for an open file.
func identityOf(f *os.File, fi os.FileInfo) (string, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", fmt.Errorf("transcript: %s: no device/inode information", f.Name())
	}
	return fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino)), nil
}
