//go:build windows

package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// openShared opens path for reading with FILE_SHARE_DELETE as well as
// read/write sharing, so the host can keep appending, rename (rotate) or
// delete the transcript while it is being tailed.
func openShared(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// longPath adds the \\?\ prefix to long absolute paths so CreateFile is not
// limited to MAX_PATH.
func longPath(p string) string {
	if len(p) < 248 || strings.HasPrefix(p, `\\`) || !filepath.IsAbs(p) {
		return p
	}
	return `\\?\` + filepath.Clean(p)
}

// fileIDInfo mirrors FILE_ID_INFO (128-bit file id, needed on ReFS).
type fileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// identityOf returns "volume:fileid" for an open file: the 128-bit id from
// FILE_ID_INFO when the file system provides it, else the 64-bit file index.
func identityOf(f *os.File, _ os.FileInfo) (string, error) {
	h := windows.Handle(f.Fd())
	var id fileIDInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err == nil {
		return fmt.Sprintf("%x:%x", id.VolumeSerialNumber, id.FileID), nil
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return "", fmt.Errorf("transcript: file identity %s: %w", f.Name(), err)
	}
	return fmt.Sprintf("%x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
