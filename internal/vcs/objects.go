package vcs

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Capture reasons recorded in PathBlob.Reason.
const (
	ReasonDelete   = "delete"
	ReasonPreWrite = "pre-write"
	ReasonIgnored  = "ignored"
)

// Git file modes used in trees.
const (
	ModeFile    = "100644"
	ModeExec    = "100755"
	ModeSymlink = "120000"
	modeGitlink = "160000"
)

// PathBlob is a blob captured outside a checkpoint tree.
type PathBlob struct {
	Path   string // workspace-relative, slash-separated
	OID    string
	Mode   string // 100644 | 100755 | 120000
	Size   int64
	Reason string // delete | pre-write | ignored
}

func validReason(r string) bool {
	return r == ReasonDelete || r == ReasonPreWrite || r == ReasonIgnored
}

func validBlobMode(m string) bool {
	return m == ModeFile || m == ModeExec || m == ModeSymlink
}

// smallBlobMax is the size up to which files are read into memory, letting
// an already-stored blob be detected before compressing anything.
const smallBlobMax = 4 << 20

var (
	zlibPool = sync.Pool{New: func() any {
		w, _ := zlib.NewWriterLevel(io.Discard, zlib.BestSpeed)
		return w
	}}
	bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}
)

func blobHeader(size int64) []byte {
	return append(strconv.AppendInt([]byte("blob "), size, 10), 0)
}

func (s *Shadow) loosePath(oid string) string {
	return filepath.Join(s.objects, oid[:2], oid[2:])
}

const freshenMinAge = time.Minute

// freshenOrMissing reports whether the loose object exists, bumping its
// mtime when it is older than freshenMinAge so a concurrent gc treats it as
// recent (like git's freshen logic) without burning a write syscall on every
// back-to-back capture.
func (s *Shadow) freshenOrMissing(oid string) (bool, error) {
	p := s.loosePath(oid)
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	minAge := freshenMinAge
	if s.pruneGrace > 0 && s.pruneGrace/2 < minAge {
		minAge = s.pruneGrace / 2
	}
	now := time.Now()
	if age := now.Sub(fi.ModTime()); age < 0 || age >= minAge {
		if err := os.Chtimes(p, now, now); err != nil {
			return false, fmt.Errorf("vcs: freshen object %s: %w", oid, err)
		}
	}
	return true, nil
}

// writeBlobBytes stores data as a loose blob and returns its OID.
func (s *Shadow) writeBlobBytes(data []byte) (string, error) {
	oid, _, err := s.writeBlobBytesForCheckpoint(data, "")
	return oid, err
}

// writeBlobBytesForCheckpoint stores data as a loose blob unless its OID is
// already reachable from checkpointID's tree. needsJournal reports whether the
// caller must still journal the OID so git gc cannot drop it.
func (s *Shadow) writeBlobBytesForCheckpoint(data []byte, checkpointID string) (oid string, needsJournal bool, err error) {
	hdr := blobHeader(int64(len(data)))
	h := sha1.New()
	h.Write(hdr)
	h.Write(data)
	oid = hex.EncodeToString(h.Sum(nil))
	if checkpointID != "" && s.hasTreeOID(checkpointID, oid) {
		return oid, false, nil
	}
	if ok, err := s.freshenOrMissing(oid); err != nil || ok {
		return oid, true, err
	}
	err = s.writeLoose(oid, func(w io.Writer) error {
		if _, err := w.Write(hdr); err != nil {
			return err
		}
		_, err := w.Write(data)
		return err
	})
	return oid, true, err
}

// writeLoose compresses the object produced by fill into objects/xx/yyyy via
// a temp file in the objects directory and an atomic rename.
func (s *Shadow) writeLoose(oid string, fill func(w io.Writer) error) error {
	tmp, err := os.CreateTemp(s.objects, "tmp_obj_")
	if err != nil {
		return fmt.Errorf("vcs: write object: %w", err)
	}
	tmpName := tmp.Name()
	zw := zlibPool.Get().(*zlib.Writer)
	zw.Reset(tmp)
	err = fill(zw)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	zlibPool.Put(zw)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("vcs: write object %s: %w", oid, err)
	}
	return s.installLoose(tmpName, oid)
}

func (s *Shadow) installLoose(tmpName, oid string) error {
	final := s.loosePath(oid)
	if err := os.Chmod(tmpName, 0o444); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("vcs: write object %s: %w", oid, err)
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("vcs: write object %s: %w", oid, err)
	}
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		// A concurrent writer may have installed the same object (on Windows
		// renaming onto the read-only file fails); the content is identical.
		if _, serr := os.Lstat(final); serr == nil {
			return nil
		}
		return fmt.Errorf("vcs: write object %s: %w", oid, err)
	}
	return nil
}

var errChangedDuringRead = errors.New("vcs: file changed while it was read")

// writeBlobStream stores the next size bytes of r as a blob, hashing and
// compressing in one pass. It fails with errChangedDuringRead if r does not
// hold exactly size bytes.
func (s *Shadow) writeBlobStream(r io.Reader, size int64) (string, error) {
	tmp, err := os.CreateTemp(s.objects, "tmp_obj_")
	if err != nil {
		return "", fmt.Errorf("vcs: write object: %w", err)
	}
	tmpName := tmp.Name()
	h := sha1.New()
	zw := zlibPool.Get().(*zlib.Writer)
	zw.Reset(tmp)
	err = copyBlob(io.MultiWriter(h, zw), r, size)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	zlibPool.Put(zw)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmpName)
		return "", err
	}
	oid := hex.EncodeToString(h.Sum(nil))
	if ok, ferr := s.freshenOrMissing(oid); ferr != nil || ok {
		os.Remove(tmpName)
		return oid, ferr
	}
	return oid, s.installLoose(tmpName, oid)
}

// copyBlob writes the blob header and exactly size bytes from r to w.
func copyBlob(w io.Writer, r io.Reader, size int64) error {
	if _, err := w.Write(blobHeader(size)); err != nil {
		return err
	}
	n, err := io.CopyN(w, r, size)
	if err == io.EOF || n != size {
		return errChangedDuringRead
	}
	if err != nil {
		return err
	}
	var probe [1]byte
	if k, _ := r.Read(probe[:]); k > 0 {
		return errChangedDuringRead
	}
	return nil
}

// hashBlobStream computes the blob OID of exactly size bytes from r.
func hashBlobStream(r io.Reader, size int64) (string, error) {
	h := sha1.New()
	if err := copyBlob(h, r, size); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashBytes(h hash.Hash, data []byte) string {
	h.Write(blobHeader(int64(len(data))))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// fileBlob describes the blob a workspace entry would produce.
type fileBlob struct {
	OID  string
	Mode string
	Size int64
}

// blobOfPath hashes (write=false) or stores (write=true) the entry at abs.
// ok=false means the path does not exist or is not a regular file or symlink.
func (s *Shadow) blobOfPath(abs string, write bool) (fileBlob, bool, error) {
	fb, ok, _, err := s.blobOfPathForCheckpoint(abs, write, "")
	return fb, ok, err
}

func (s *Shadow) blobOfPathForCheckpoint(abs string, write bool, checkpointID string) (fileBlob, bool, bool, error) {
	for attempt := 0; ; attempt++ {
		fb, ok, needsJournal, err := s.blobOfPathOnce(abs, write, checkpointID)
		if errors.Is(err, errChangedDuringRead) && attempt < 3 {
			continue
		}
		return fb, ok, needsJournal, err
	}
}

func (s *Shadow) blobOfPathOnce(abs string, write bool, checkpointID string) (fileBlob, bool, bool, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || isNotDirErr(err) {
			return fileBlob{}, false, false, nil
		}
		return fileBlob{}, false, false, err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(abs)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fileBlob{}, false, false, nil
			}
			return fileBlob{}, false, false, err
		}
		if isWindows {
			target = filepath.ToSlash(target)
		}
		data := []byte(target)
		fb := fileBlob{Mode: ModeSymlink, Size: int64(len(data))}
		needsJournal := false
		if write {
			fb.OID, needsJournal, err = s.writeBlobBytesForCheckpoint(data, checkpointID)
		} else {
			fb.OID = hashBytes(sha1.New(), data)
		}
		return fb, true, needsJournal, err
	case fi.Mode().IsRegular():
		f, err := os.Open(abs)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fileBlob{}, false, false, nil
			}
			return fileBlob{}, false, false, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return fileBlob{}, false, false, err
		}
		if !os.SameFile(fi, st) || !st.Mode().IsRegular() {
			return fileBlob{}, false, false, errChangedDuringRead // swapped between lstat and open
		}
		fb := fileBlob{Mode: ModeFile}
		if !isWindows && st.Mode()&0o111 != 0 {
			fb.Mode = ModeExec
		}
		if st.Size() <= smallBlobMax {
			buf := bufPool.Get().(*bytes.Buffer)
			defer bufPool.Put(buf)
			buf.Reset()
			if _, err := buf.ReadFrom(f); err != nil {
				return fileBlob{}, false, false, err
			}
			data := buf.Bytes()
			fb.Size = int64(len(data))
			needsJournal := false
			if write {
				fb.OID, needsJournal, err = s.writeBlobBytesForCheckpoint(data, checkpointID)
			} else {
				fb.OID = hashBytes(sha1.New(), data)
			}
			return fb, true, needsJournal, err
		}
		fb.Size = st.Size()
		if write {
			fb.OID, err = s.writeBlobStream(f, st.Size())
			return fb, true, true, err
		}
		fb.OID, err = hashBlobStream(f, st.Size())
		return fb, true, false, err
	default:
		return fileBlob{}, false, false, nil
	}
}

type captureBudget struct {
	files int
	bytes int64
}

func (b *captureBudget) take(size int64) error {
	b.files--
	b.bytes -= size
	if b.files < 0 || b.bytes < 0 {
		return ErrCaptureLimit
	}
	return nil
}

// CaptureFiles writes blobs for the given workspace-relative or absolute
// paths in-process (zlib loose objects, no git subprocess) — used on the
// PreToolUse fast path before a write/delete. Missing paths are skipped.
// Symlinks captured as links (mode 120000). Paths outside the workspace are rejected.
//
// A directory is captured recursively (symlinks inside are captured as
// links, nested .git directories are skipped). Captures are journaled and
// anchored to a ref by the next locked operation so gc cannot drop them.
// When the capture limits are exceeded the blobs captured so far are
// returned together with an error wrapping ErrCaptureLimit.
func (s *Shadow) CaptureFiles(paths []string, reason string) ([]PathBlob, error) {
	out, _, err := s.CaptureFilesForCheckpoint(paths, reason, "")
	return out, err
}

// CaptureFilesForCheckpoint is CaptureFiles with an optional hint naming the
// checkpoint the caller will attach the blobs to. Blobs already reachable from
// checkpointID's git tree skip loose-object writes and capture journaling;
// skippedJournal reports whether any returned blob relied on checkpointID
// (callers that end up attaching to a different checkpoint, or observe a
// PruneGen change before attaching, must re-run CaptureFiles so the bytes are
// written and journaled).
func (s *Shadow) CaptureFilesForCheckpoint(paths []string, reason, checkpointID string) ([]PathBlob, bool, error) {
	if !validReason(reason) {
		return nil, false, fmt.Errorf("vcs: invalid capture reason %q", reason)
	}
	rels := make([]string, 0, len(paths))
	for _, p := range paths {
		rel, err := s.relInput(p)
		if err != nil {
			return nil, false, err
		}
		rels = append(rels, rel)
	}
	budget := &captureBudget{files: s.maxCaptureFiles, bytes: s.maxCaptureBytes}
	seen := map[string]bool{}
	var out, toJournal []PathBlob
	var capErr error
	for _, rel := range rels {
		if err := s.captureTree(rel, reason, checkpointID, budget, seen, &out, &toJournal); err != nil {
			capErr = err
			break
		}
	}
	if len(toJournal) > 0 {
		if err := s.journalCaptures(toJournal); err != nil {
			return out, len(toJournal) < len(out), err
		}
	}
	return out, len(toJournal) < len(out), capErr
}

func (s *Shadow) captureTree(rel, reason, checkpointID string, budget *captureBudget, seen map[string]bool, out, toJournal *[]PathBlob) error {
	abs := s.absPath(rel)
	fi, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || isNotDirErr(err) {
			return nil
		}
		return fmt.Errorf("vcs: capture %s: %w", rel, err)
	}
	if !fi.IsDir() {
		return s.captureOne(rel, reason, checkpointID, fi.Size(), budget, seen, out, toJournal)
	}
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("vcs: capture %s: %w", rel, err)
		}
		if p == abs {
			return nil
		}
		if strings.EqualFold(d.Name(), ".git") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		r, err := filepath.Rel(s.ws, p)
		if err != nil {
			return err
		}
		r = filepath.ToSlash(r)
		if validTreePath(r) != nil {
			return nil
		}
		var size int64
		if info, err := d.Info(); err == nil {
			size = info.Size()
		}
		return s.captureOne(r, reason, checkpointID, size, budget, seen, out, toJournal)
	})
}

func (s *Shadow) captureOne(rel, reason, checkpointID string, size int64, budget *captureBudget, seen map[string]bool, out, toJournal *[]PathBlob) error {
	if seen[rel] {
		return nil
	}
	seen[rel] = true
	if err := budget.take(size); err != nil {
		return fmt.Errorf("%w at %s (max %d files / %d bytes)", err, rel, s.maxCaptureFiles, s.maxCaptureBytes)
	}
	fb, ok, needsJournal, err := s.blobOfPathForCheckpoint(s.absPath(rel), true, checkpointID)
	if err != nil {
		return fmt.Errorf("vcs: capture %s: %w", rel, err)
	}
	if ok {
		pb := PathBlob{Path: rel, OID: fb.OID, Mode: fb.Mode, Size: fb.Size, Reason: reason}
		*out = append(*out, pb)
		if needsJournal {
			*toJournal = append(*toJournal, pb)
		}
	}
	return nil
}

func randomSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// journalCaptures records captured OIDs in shadow/captures/<unixnano>-<rand>.
// Entries are created atomically and removed only after anchoring.
func (s *Shadow) journalCaptures(blobs []PathBlob) error {
	var b strings.Builder
	for _, pb := range blobs {
		b.WriteString(pb.OID)
		b.WriteByte('\n')
	}
	name := strconv.FormatInt(s.now().UnixNano(), 10) + "-" + randomSuffix()
	f, err := os.CreateTemp(s.captures, ".tmp-")
	if err != nil {
		return fmt.Errorf("vcs: capture journal: %w", err)
	}
	tmp := f.Name()
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("vcs: capture journal: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: capture journal: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.captures, name)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: capture journal: %w", err)
	}
	return nil
}

const staleJournalTemp = time.Hour

// anchorCaptures (lock held) makes every journaled capture reachable from a
// refs/agy-x/captures/<newest unixnano>-<rand> tree and clears the journal.
func (s *Shadow) anchorCaptures(ctx context.Context) error {
	entries, err := os.ReadDir(s.captures)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("vcs: read capture journal: %w", err)
	}
	var files []string
	oids := map[string]bool{}
	var newest int64
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(s.captures, name)
		if strings.HasPrefix(name, ".tmp-") {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > staleJournalTemp {
				_ = os.Remove(full)
			}
			continue
		}
		ts, _, _ := strings.Cut(name, "-")
		n, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return fmt.Errorf("vcs: read capture journal: %w", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line = strings.TrimSpace(line); isHexOID(line) {
				oids[line] = true
			}
		}
		if n > newest {
			newest = n
		}
		files = append(files, full)
	}
	if len(files) == 0 {
		return nil
	}
	present, err := s.existingObjects(ctx, oids)
	if err != nil {
		return err
	}
	if len(present) > 0 {
		tree, err := s.mkAnchorTree(ctx, present)
		if err != nil {
			return err
		}
		ref := refCapturesPrefix + strconv.FormatInt(newest, 10) + "-" + randomSuffix()
		if err := s.updateRefs(ctx, []refUpdate{{ref: ref, newOID: tree, oldOID: zeroOID}}); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("vcs: clear capture journal: %w", err)
		}
	}
	return nil
}

// existingObjects filters oids down to objects present in the shadow.
func (s *Shadow) existingObjects(ctx context.Context, oids map[string]bool) ([]string, error) {
	list := make([]string, 0, len(oids))
	for o := range oids {
		list = append(list, o)
	}
	sort.Strings(list)
	if len(list) == 0 {
		return nil, nil
	}
	out, err := s.run(ctx, strings.NewReader(strings.Join(list, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	var present []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "blob" && isHexOID(f[0]) {
			present = append(present, f[0])
		}
	}
	return present, nil
}

// mkAnchorTree builds a flat tree whose entries (named by OID) are the given
// blobs, so a ref to the tree keeps them reachable.
func (s *Shadow) mkAnchorTree(ctx context.Context, oids []string) (string, error) {
	uniq := map[string]bool{}
	var b strings.Builder
	for _, o := range oids {
		if uniq[o] {
			continue
		}
		uniq[o] = true
		fmt.Fprintf(&b, "100644 blob %s\t%s\x00", o, o)
	}
	out, err := s.run(ctx, strings.NewReader(b.String()), "mktree", "-z")
	if err != nil {
		return "", fmt.Errorf("vcs: anchor blobs: %w", err)
	}
	tree := strings.TrimSpace(string(out))
	if !isHexOID(tree) {
		return "", fmt.Errorf("vcs: mktree returned %q", tree)
	}
	return tree, nil
}
