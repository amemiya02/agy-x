//go:build !windows

package patcher

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// readFlags opens files without blocking on FIFOs swapped in after the type
// check; the SameFile check then rejects them.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK

func isRegularish(fi fs.FileInfo) bool { return fi.Mode().IsRegular() }

// syncDir flushes directory metadata (the rename) to disk. File systems that
// do not support fsync on directories report EINVAL/ENOTSUP; that is not an
// error for us.
func syncDir(dir *os.Root) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
			return nil
		}
		return err
	}
	return nil
}

// preserveOwner keeps the original owner/group of a replaced file when the
// process is allowed to (best effort: unprivileged processes can usually only
// keep the group).
func preserveOwner(f *os.File, orig fs.FileInfo) {
	st, ok := orig.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	cur, err := f.Stat()
	if err != nil {
		return
	}
	cst, ok := cur.Sys().(*syscall.Stat_t)
	if !ok || (cst.Uid == st.Uid && cst.Gid == st.Gid) {
		return
	}
	if f.Chown(int(st.Uid), int(st.Gid)) != nil {
		_ = f.Chown(-1, int(st.Gid))
	}
}
