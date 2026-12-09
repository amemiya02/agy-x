package patcher

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// testHook, when set by tests, is called before every mutating filesystem
// step ("write", "remove", "mkdir", "rmdir", and "syncdir" right after a
// rename or removal took effect) of the given phase ("apply" or "rollback")
// with the absolute target path; a non-nil error makes that step fail as if
// the filesystem had refused it.
var testHook func(phase, step, path string) error

func runTestHook(phase, step, path string) error {
	if testHook == nil {
		return nil
	}
	return testHook(phase, step, path)
}

// errLinkInPath reports a path component that is a link (symlink, junction)
// or was swapped while being opened.
var errLinkInPath = errors.New("path component is a symlink, junction or was replaced concurrently")

// isPlainDir reports whether an Lstat result is a directory that is not a
// symlink. Junctions and other reparse points on Windows are caught by the
// SameFile check in openDirChain.
func isPlainDir(fi fs.FileInfo) bool {
	return fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0
}

// openDirChain opens the directory root/comps... through os.Root handles,
// verifying at each step that the component is a real directory and not a
// link. With mk non-nil, missing components are created (0755) and their
// absolute paths appended to *mk in creation order.
func openDirChain(root string, comps []string, phase string, mk *[]string) (*os.Root, error) {
	cur, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	// The writable root is the trust anchor and may itself be reached
	// through a link (e.g. a junction on Windows, where EvalSymlinks does
	// not resolve mount points); only make sure the handle is the
	// directory the path designates right now.
	pfi, err := os.Stat(root)
	if err != nil {
		cur.Close()
		return nil, err
	}
	sfi, err := cur.Stat(".")
	if err != nil || !pfi.IsDir() || !os.SameFile(pfi, sfi) {
		cur.Close()
		return nil, fmt.Errorf("%s: %w", root, errLinkInPath)
	}
	at := root
	for _, c := range comps {
		at = filepath.Join(at, c)
		fi, err := cur.Lstat(c)
		if err != nil && errors.Is(err, fs.ErrNotExist) && mk != nil {
			if err := runTestHook(phase, "mkdir", at); err != nil {
				cur.Close()
				return nil, err
			}
			if err := cur.Mkdir(c, 0o755); err != nil {
				cur.Close()
				return nil, fmt.Errorf("mkdir %s: %w", at, err)
			}
			*mk = append(*mk, at)
			fi, err = cur.Lstat(c)
		}
		if err != nil {
			cur.Close()
			return nil, err
		}
		next, err := stepInto(cur, c, fi)
		cur.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		cur = next
	}
	return cur, nil
}

// stepInto opens the subdirectory c of cur, whose Lstat result is fi, and
// verifies that the opened directory is that very directory entry: a symlink
// or junction (which os.Root would follow) or a concurrent swap makes the
// identities differ.
func stepInto(cur *os.Root, c string, fi fs.FileInfo) (*os.Root, error) {
	if !isPlainDir(fi) {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, errLinkInPath
		}
		return nil, errNotDir
	}
	next, err := cur.OpenRoot(c)
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", errLinkInPath, err)
	}
	nfi, err := next.Stat(".")
	if err != nil || !os.SameFile(fi, nfi) {
		next.Close()
		return nil, errLinkInPath
	}
	return next, nil
}

var (
	errNotDir     = errors.New("not a directory")
	errNotRegular = errors.New("not a regular file")
	errIsSymlink  = errors.New("is a symlink")
	errIsDir      = errors.New("is a directory")
	errTooLarge   = errors.New("file too large")
)

// statEntry Lstats name inside dir and classifies it.
func statEntry(dir *os.Root, name string) (fs.FileInfo, error) {
	fi, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	return fi, classify(fi)
}

func classify(fi fs.FileInfo) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return errIsSymlink
	case fi.IsDir():
		return errIsDir
	case !isRegularish(fi):
		return errNotRegular
	}
	return nil
}

// readEntry reads the regular file name inside dir, refusing links, special
// files and files larger than max.
func readEntry(dir *os.Root, name string, max int64) ([]byte, fs.FileInfo, error) {
	fi, err := statEntry(dir, name)
	if err != nil {
		return nil, fi, err
	}
	if fi.Size() > max {
		return nil, fi, fmt.Errorf("%w: %d bytes exceeds the %d byte limit", errTooLarge, fi.Size(), max)
	}
	f, err := dir.OpenFile(name, readFlags, 0)
	if err != nil {
		return nil, fi, err
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return nil, fi, err
	}
	if !os.SameFile(fi, ofi) {
		return nil, fi, fmt.Errorf("%s: %w", name, errLinkInPath)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fi, err
	}
	if int64(len(data)) > max {
		return nil, fi, fmt.Errorf("%w: exceeds the %d byte limit", errTooLarge, max)
	}
	return data, ofi, nil
}

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// writeEntry atomically replaces (or creates) name inside dir with data and
// the given permission bits: temp file (0600, O_EXCL) in the same directory,
// chmod, fsync, rename, directory fsync. abs is the absolute path of the
// target, used for errors and the test hook. orig, when non-nil, is the
// Lstat result of the file being replaced and is used to keep its owner.
// renamed reports whether the new content is in place, even when a later
// step (the directory fsync) failed.
func writeEntry(dir *os.Root, name, abs string, data []byte, mode fs.FileMode, phase string, orig fs.FileInfo) (renamed bool, err error) {
	var (
		tmp string
		f   *os.File
	)
	for range 8 {
		var sfx string
		if sfx, err = randomSuffix(); err != nil {
			return false, err
		}
		tmp = "." + truncName(name) + ".agyx-" + sfx + ".tmp"
		f, err = dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil || !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return false, fmt.Errorf("create temp file for %s: %w", abs, err)
	}
	committed := false
	defer func() {
		if !committed {
			f.Close()
			dir.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return false, fmt.Errorf("write %s: %w", abs, err)
	}
	if orig != nil {
		preserveOwner(f, orig)
	}
	if err := f.Chmod(mode.Perm()); err != nil {
		return false, fmt.Errorf("chmod %s: %w", abs, err)
	}
	if err := f.Sync(); err != nil {
		return false, fmt.Errorf("fsync %s: %w", abs, err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("close %s: %w", abs, err)
	}
	if err := runTestHook(phase, "write", abs); err != nil {
		dir.Remove(tmp)
		committed = true
		return false, err
	}
	// Last-moment check: never replace a symlink, directory or special
	// file, never overwrite a file that appeared after the checks, and never
	// replace a file other than the one whose content was verified.
	fi, err := dir.Lstat(name)
	switch {
	case err == nil:
		if cerr := classify(fi); cerr != nil {
			return false, fmt.Errorf("%s %w", abs, cerr)
		}
		if orig == nil {
			return false, fmt.Errorf("%w: %s appeared after verification", ErrStale, abs)
		}
		if !sameVersion(orig, fi) {
			return false, fmt.Errorf("%w: %s changed while being written", ErrStale, abs)
		}
	case errors.Is(err, fs.ErrNotExist):
		if orig != nil {
			return false, fmt.Errorf("%w: %s disappeared while being written", ErrStale, abs)
		}
	default:
		return false, fmt.Errorf("stat %s: %w", abs, err)
	}
	if err := dir.Rename(tmp, name); err != nil {
		return false, fmt.Errorf("rename into %s: %w", abs, err)
	}
	committed = true
	if err := syncDirHooked(dir, phase, abs); err != nil {
		return true, fmt.Errorf("fsync directory of %s: %w", abs, err)
	}
	return true, nil
}

func syncDirHooked(dir *os.Root, phase, abs string) error {
	if err := runTestHook(phase, "syncdir", abs); err != nil {
		return err
	}
	return syncDir(dir)
}

// truncName keeps temp names within common 255-byte name limits.
func truncName(name string) string {
	const max = 200
	if len(name) <= max {
		return name
	}
	cut := max
	for cut > 0 && !isRuneStart(name[cut]) {
		cut--
	}
	return name[:cut]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// sameVersion reports whether two Lstat results describe the same,
// unmodified file.
func sameVersion(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// removeEntry removes the regular file name inside dir, which must still be
// the version described by expect. removed reports whether the file is gone,
// even when the directory fsync failed.
func removeEntry(dir *os.Root, name, abs, phase string, expect fs.FileInfo) (removed bool, err error) {
	fi, err := statEntry(dir, name)
	if err != nil {
		return false, fmt.Errorf("%s: %w", abs, err)
	}
	if !sameVersion(expect, fi) {
		return false, fmt.Errorf("%w: %s changed while being removed", ErrStale, abs)
	}
	if err := runTestHook(phase, "remove", abs); err != nil {
		return false, err
	}
	if err := dir.Remove(name); err != nil {
		return false, fmt.Errorf("remove %s: %w", abs, err)
	}
	if err := syncDirHooked(dir, phase, abs); err != nil {
		return true, fmt.Errorf("fsync directory of %s: %w", abs, err)
	}
	return true, nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// splitRel splits a relative OS path into components ("" → none).
func splitRel(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, string(filepath.Separator))
}
