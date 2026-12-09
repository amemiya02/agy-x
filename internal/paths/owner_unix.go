//go:build !windows

package paths

import (
	"fmt"
	"os"
	"strconv"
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

// currentUser names the account the endpoint belongs to. On POSIX the uid
// is the identity: looking the account up costs every short-lived hook
// process about 2 ms on macOS, where it goes through the directory service.
func currentUser() string {
	return "uid:" + strconv.Itoa(os.Getuid())
}
