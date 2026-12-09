//go:build !windows

package paths

import (
	"fmt"
	"os"
	"syscall"
)

func checkOwner(dir string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("paths: %s is owned by uid %d, not %d", dir, st.Uid, os.Getuid())
	}
	return nil
}
