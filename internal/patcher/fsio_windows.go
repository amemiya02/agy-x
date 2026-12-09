//go:build windows

package patcher

import (
	"io/fs"
	"os"
)

const readFlags = os.O_RDONLY

// isRegularish accepts regular files and non-link reparse points (cloud-file
// placeholders, WOF-compressed and deduplicated files), which Go reports as
// ModeIrregular. Links are rejected before this is consulted and the SameFile
// check after opening catches any link that was followed.
func isRegularish(fi fs.FileInfo) bool {
	t := fi.Mode().Type()
	return t == 0 || t == fs.ModeIrregular
}

// syncDir is best effort on Windows: directory handles cannot be flushed
// (FlushFileBuffers needs write access to a directory handle and NTFS
// journals the rename itself).
func syncDir(dir *os.Root) error {
	d, err := dir.Open(".")
	if err != nil {
		return nil
	}
	_ = d.Sync()
	_ = d.Close()
	return nil
}

// preserveOwner is a no-op on Windows: the replacement file inherits the
// directory's ACL, and ownership changes require privileges.
func preserveOwner(*os.File, fs.FileInfo) {}
