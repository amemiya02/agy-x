package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// SQLite primary result codes that mean the file cannot be used as it is.
const (
	sqliteCorrupt = 11 // SQLITE_CORRUPT
	sqliteNotADB  = 26 // SQLITE_NOTADB
)

// IsCorrupt reports whether err says the database file is damaged or not a
// database at all (as opposed to busy, locked, full or unreadable).
func IsCorrupt(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case sqliteCorrupt, sqliteNotADB:
		return true
	}
	return false
}

// header is the first 16 bytes of every SQLite 3 database file.
var header = []byte("SQLite format 3\x00")

// CheckHeader reads path's header without opening it as a database. A
// missing or empty file is fine (SQLite creates it); anything else that
// does not start with the SQLite header is not a database.
func CheckHeader(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, len(header))
	n, err := io.ReadFull(f, b)
	if n == 0 && (errors.Is(err, io.EOF) || err == nil) {
		return nil
	}
	if !bytes.Equal(b[:n], header) {
		return fmt.Errorf("store: %s is not a SQLite database (header %q)", path, b[:n])
	}
	return nil
}

// QuarantineSuffix marks a database moved aside by Quarantine.
const QuarantineSuffix = ".corrupt-"

// Quarantine moves a damaged database and its -wal/-shm files aside as
// <path>.corrupt-<unix ms>[-wal|-shm], so a fresh database can be created
// while the damaged bytes stay available for inspection. It returns the new
// path of the main file. The caller must hold the daemon lock.
func Quarantine(path string, now time.Time) (string, error) {
	dst := fmt.Sprintf("%s%s%d", path, QuarantineSuffix, now.UnixMilli())
	if err := os.Rename(path, dst); err != nil {
		return "", fmt.Errorf("store: quarantine %s: %w", path, err)
	}
	for _, ext := range []string{"-wal", "-shm"} {
		if err := os.Rename(path+ext, dst+ext); err != nil && !errors.Is(err, os.ErrNotExist) {
			return dst, fmt.Errorf("store: quarantine %s: %w", path+ext, err)
		}
	}
	return dst, nil
}

// Quarantined lists the databases moved aside next to path, oldest first.
func Quarantined(path string) []string {
	m, _ := filepath.Glob(path + QuarantineSuffix + "*")
	out := m[:0]
	for _, p := range m {
		if !strings.HasSuffix(p, "-wal") && !strings.HasSuffix(p, "-shm") {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
