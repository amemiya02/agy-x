//go:build windows

package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ioReparseTagMountPoint identifies NTFS directory junctions and volume mount
// points (Windows SDK IO_REPARSE_TAG_MOUNT_POINT).
const ioReparseTagMountPoint = 0xA0000003

// winVolumeNameDOS is VOLUME_NAME_DOS | FILE_NAME_NORMALIZED (0x0) for
// GetFinalPathNameByHandleW.
const winVolumeNameDOS = 0x0

// normVolumeName uppercases a Windows drive volume ("c:" -> "C:") and
// normalizes slashes on UNC/device volumes ("//server/share" -> "\\server\share",
// "//?/C:" -> "\\?\C:"), matching filepath.EvalSymlinks and Win32 prefix checks.
func normVolumeName(vol string) string {
	if len(vol) == 2 && vol[1] == ':' {
		return strings.ToUpper(vol)
	}
	return filepath.FromSlash(vol)
}

// normalizeComponent validates and normalizes one Windows path component
// (after "." and ".." have already been handled by the caller):
//   - Any ":" remaining after volume stripping is an NTFS Alternate Data
//     Stream specifier. Streams on a parent dir (":stream") or non-final
//     components fail closed; a final "base:stream" resolves "base" so
//     deny_write and symlink targets still govern default/named streams.
//   - Dot/space-only components (".. ", ". ", "...", "   ", "..:$DATA") fail
//     closed because Win32 strips trailing dots/spaces and can turn them into
//     "." or ".." (parent-directory escape).
//   - On normal Win32 paths (not \\?\ verbatim paths), trailing dots and
//     spaces are stripped even for missing entries so "agy-x.toml." or
//     ".agy-x.\shadow\x" matches the file/dir Win32 CreateFileW would create.
func normalizeComponent(dir, name string, isFinal bool) (string, bool) {
	if idx := strings.IndexByte(name, ':'); idx >= 0 {
		if idx == 0 || !isFinal {
			return "", false
		}
		name = name[:idx]
	}
	trimmed := strings.TrimRight(name, ". ")
	if trimmed == "" {
		return "", false
	}
	if !strings.HasPrefix(dir, `\\?\`) {
		name = trimmed
	}
	return name, true
}

// winFindPath converts an already-cleaned absolute Windows path of 248+ bytes
// into extended-length \\?\ form so Win32 APIs still work (and expand 8.3
// short names) above MAX_PATH.
func winFindPath(next string) string {
	if len(next) < 248 || strings.HasPrefix(next, `\\?\`) || strings.HasPrefix(next, `\\.\`) {
		return next
	}
	if strings.HasPrefix(next, `\\`) {
		return `\\?\UNC\` + next[2:]
	}
	return `\\?\` + next
}

// resolveExistingFast resolves an existing Windows path of plain components in
// a single CreateFileW + GetFinalPathNameByHandleW round-trip instead of
// walking every ancestor component. It validates every component through
// normalizeComponent first (returning handled=true, ok=false on invalid
// components so callers fail closed). Returns handled=false when the path does
// not exist, is a dangling link/loop, uses verbatim \\?\ syntax, or contains
// "." / "..", letting the component walk handle it.
func resolveExistingFast(vol string, comps []string, hasTail bool) (string, bool, bool) {
	if len(comps) == 0 || strings.HasPrefix(vol, `\\?\`) || strings.HasPrefix(vol, `\\.\`) {
		return "", false, false
	}
	root := vol + `\`
	var normComps []string
	for i, c := range comps {
		if c == "" || c == "." || c == ".." {
			return "", false, false
		}
		norm, valid := normalizeComponent(root, c, !hasTail && i == len(comps)-1)
		if !valid {
			return "", false, true
		}
		if strings.ContainsAny(norm, `*?<>"`) {
			return "", false, false
		}
		if normComps == nil && norm != c {
			normComps = make([]string, len(comps))
			copy(normComps, comps[:i])
		}
		if normComps != nil {
			normComps[i] = norm
		}
	}
	use := comps
	if normComps != nil {
		use = normComps
	}
	if canon, ok := winResolveExisting(root + strings.Join(use, `\`)); ok {
		return canon, true, true
	}
	return "", false, false
}

// winResolveExisting opens an existing file or directory with metadata-only
// access (following symlinks and junctions) and asks the kernel for its final
// normalized DOS path (canonical NTFS casing, 8.3 long names, and link targets
// resolved in one round-trip).
func winResolveExisting(path string) (string, bool) {
	p, err := windows.UTF16PtrFromString(winFindPath(path))
	if err != nil {
		return "", false
	}
	const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(p, 0, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)

	var stackBuf [260]uint16
	buf := stackBuf[:]
	for attempt := 0; attempt < 3; attempt++ {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), winVolumeNameDOS)
		if err != nil || n == 0 {
			return "", false
		}
		if n < uint32(len(buf)) {
			s := syscall.UTF16ToString(buf[:n])
			switch {
			case strings.HasPrefix(s, `\\?\UNC\`):
				return `\\` + s[8:], true
			case len(s) >= 7 && strings.HasPrefix(s, `\\?\`) && s[5] == ':' && s[6] == '\\':
				return strings.ToUpper(s[4:6]) + s[6:], true
			default:
				return "", false
			}
		}
		if n > 32768 {
			return "", false
		}
		buf = make([]uint16, n)
	}
	return "", false
}

// lstatComponent inspects filepath.Join(dir, name) without following links.
// On Windows, GetFileAttributesEx rejects missing paths in one fast-I/O call,
// and FindFirstFile resolves reparse tags (symlinks and NTFS directory
// junctions), 8.3 short names, and canonical NTFS casing for existing entries.
func lstatComponent(dir, name string) (string, componentKind) {
	next := filepath.Join(dir, name)
	// FindFirstFileW expands *, ?, and the DOS wildcards <, >, ". Skip it for
	// components containing any of them so wildcards never resolve to a real
	// directory entry.
	if !strings.ContainsAny(name, `*?<>"`) {
		if p, err := syscall.UTF16PtrFromString(winFindPath(next)); err == nil {
			// Fast negative check: GetFileAttributesEx avoids opening a
			// directory-search handle for missing paths without following
			// reparse points (dangling links still succeed here).
			var fa syscall.Win32FileAttributeData
			if err := syscall.GetFileAttributesEx(p, syscall.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&fa))); err != nil && isWinNotExist(err) {
				return name, compMissing
			}
			var data syscall.Win32finddata
			h, err := syscall.FindFirstFile(p, &data)
			if err == nil {
				syscall.FindClose(h)
				canon := syscall.UTF16ToString(data.FileName[:])
				if canon == "" {
					canon = name
				}
				if data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
					if data.Reserved0 == syscall.IO_REPARSE_TAG_SYMLINK || data.Reserved0 == ioReparseTagMountPoint {
						return canon, compLink
					}
				}
				return canon, compRegular
			}
			if isWinNotExist(err) {
				return name, compMissing
			}
		}
	}
	fi, err := os.Lstat(next)
	if err != nil {
		return name, compMissing
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return name, compLink
	}
	if fi.Mode()&os.ModeIrregular != 0 {
		// Go 1.23+ reports NTFS junctions as ModeIrregular rather than
		// ModeSymlink; os.Readlink returns syscall.ENOENT for non-link
		// reparse points and succeeds for symlinks and junctions. Any other
		// readlink error fails closed by treating the entry as compLink.
		if _, err := os.Readlink(next); err == nil || !errors.Is(err, syscall.ENOENT) {
			return name, compLink
		}
	}
	return name, compRegular
}

func isWinNotExist(err error) bool {
	return errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) ||
		errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, syscall.ENOENT)
}
