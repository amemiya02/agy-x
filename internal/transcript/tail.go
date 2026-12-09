package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	// DefaultTailBytes is Tail's per-call read budget when maxBytes <= 0.
	DefaultTailBytes = 8 << 20
	// MaxLineBytes bounds a single transcript line. Longer lines are skipped
	// (and counted) without being buffered.
	MaxLineBytes = 64 << 20

	scanChunk = 1 << 20
)

// maxLineBytes is MaxLineBytes (a variable so tests can exercise the limit).
var maxLineBytes int64 = MaxLineBytes

// Cursor is a tail position in one transcript file. A fresh cursor is
// Cursor{Path: p, LastStep: -1}.
type Cursor struct {
	Path     string `json:"path"`
	Inode    string `json:"inode"`    // platform file identity (dev:ino on POSIX, volume:index on Windows)
	Offset   int64  `json:"offset"`   // byte offset of the next unread line start
	Size     int64  `json:"size"`     // file size observed by the call that produced this cursor
	LastStep int    `json:"lastStep"` // -1 = none
}

// CaughtUp reports whether every byte observed by the last Tail call has
// been consumed (a partially written last line keeps Offset < Size).
func (c Cursor) CaughtUp() bool { return c.Offset >= c.Size }

// Tail reads complete lines after cur. A partially written last line is left
// for the next call. Rotation/truncation (identity change or size < offset)
// restarts from 0 and sets reset=true. Malformed lines are skipped and
// counted. Reads at most maxBytes (0 = 8 MiB) per call.
//
// The one exception to the budget is a single line longer than maxBytes at
// the cursor: it is read whole (up to MaxLineBytes) so the cursor always
// makes progress; a line longer than MaxLineBytes is skipped and counted
// without being buffered. A rewrite in place is also detected when the byte
// before cur.Offset is no longer a line terminator.
//
// next.Size is the file size observed by this call, so a caller drains a
// backlog by looping while next.Offset < next.Size. On error next == cur.
// A missing file returns an error satisfying errors.Is(err, fs.ErrNotExist).
func Tail(cur Cursor, maxBytes int64) (steps []Step, next Cursor, reset bool, skipped int, err error) {
	if cur.Path == "" {
		return nil, cur, false, 0, errors.New("transcript: tail: empty cursor path")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultTailBytes
	}
	f, err := openShared(cur.Path)
	if err != nil {
		return nil, cur, false, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, cur, false, 0, fmt.Errorf("transcript: stat %s: %w", cur.Path, err)
	}
	id, err := identityOf(f, fi)
	if err != nil {
		return nil, cur, false, 0, err
	}
	size := fi.Size()

	next = cur
	switch {
	case cur.Inode != "" && cur.Inode != id, cur.Offset < 0, size < cur.Offset:
		reset = true
	case cur.Offset > 0:
		var prev [1]byte
		if _, rerr := f.ReadAt(prev[:], cur.Offset-1); rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				return nil, cur, false, 0, fmt.Errorf("transcript: read %s: %w", cur.Path, rerr)
			}
			reset = true // shrank between stat and read
		} else if prev[0] != '\n' {
			reset = true
		}
	}
	if reset {
		next.Offset, next.LastStep = 0, -1
	}
	next.Inode, next.Size = id, size
	if next.Offset >= size {
		return nil, next, reset, 0, nil
	}

	off := next.Offset
	budget := min(size-off, maxBytes)
	buf := make([]byte, budget)
	n, rerr := f.ReadAt(buf, off)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return nil, cur, false, 0, fmt.Errorf("transcript: read %s: %w", cur.Path, rerr)
	}
	buf = buf[:n]

	consumed := 0
	for {
		i := bytes.IndexByte(buf[consumed:], '\n')
		if i < 0 {
			break
		}
		line := buf[consumed : consumed+i]
		consumed += i + 1
		if s, ok, bad := parseTailLine(line); ok {
			steps = append(steps, s)
			next.LastStep = s.Index
		} else if bad {
			skipped++
		}
	}
	if consumed == 0 && int64(n) == budget && off+int64(n) < size {
		// One line longer than the budget: finish it or skip it.
		line, used, lerr := readLongLine(f, off, size, buf)
		if lerr != nil {
			return nil, cur, false, 0, fmt.Errorf("transcript: read %s: %w", cur.Path, lerr)
		}
		switch {
		case used == 0:
			// Still being written; retry on a later call.
		case line == nil:
			skipped++
		default:
			if s, ok, bad := parseTailLine(line); ok {
				steps = append(steps, s)
				next.LastStep = s.Index
			} else if bad {
				skipped++
			}
		}
		consumed = int(used)
	}
	next.Offset = off + int64(consumed)
	return steps, next, reset, skipped, nil
}

// parseTailLine parses one complete line; blank lines are neither steps nor
// malformed.
func parseTailLine(line []byte) (Step, bool, bool) {
	if len(bytes.TrimSpace(line)) == 0 {
		return Step{}, false, false
	}
	s, err := ParseLine(line)
	if err != nil {
		return Step{}, false, true
	}
	return s, true, false
}

// readLongLine continues reading the line that starts at off (head holds its
// first bytes) until its terminator. It returns the line and the bytes it
// spans including the terminator; used == 0 means the terminator has not
// been written yet. A line longer than MaxLineBytes is returned as nil with
// its span, so it is skipped without being buffered.
func readLongLine(f *os.File, off, size int64, head []byte) (line []byte, used int64, err error) {
	line = append(make([]byte, 0, min(2*int64(len(head)), maxLineBytes)), head...)
	chunk := make([]byte, scanChunk)
	pos := off + int64(len(head))
	for pos < size {
		want := min(int64(len(chunk)), size-pos)
		n, rerr := f.ReadAt(chunk[:want], pos)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, 0, rerr
		}
		if n == 0 {
			return nil, 0, nil
		}
		part := chunk[:n]
		if i := bytes.IndexByte(part, '\n'); i >= 0 {
			total := pos - off + int64(i)
			if line == nil || total > maxLineBytes {
				return nil, total + 1, nil
			}
			return append(line, part[:i]...), total + 1, nil
		}
		if line != nil && int64(len(line)+n) > maxLineBytes {
			line = nil // too long: keep scanning for the end without buffering
		}
		if line != nil {
			line = append(line, part...)
		}
		pos += int64(n)
	}
	return nil, 0, nil
}

// FileIdentity returns the platform identity of the file at path
// ("dev:ino" on POSIX, "volume:fileid" on Windows). It changes when the
// file is replaced (rotation), not when it is appended to.
func FileIdentity(path string) (string, error) {
	f, err := openShared(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("transcript: stat %s: %w", path, err)
	}
	return identityOf(f, fi)
}
