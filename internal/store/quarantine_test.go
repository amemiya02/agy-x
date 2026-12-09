package store

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCorruptFileIsDetectedAndQuarantined(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agy-x.db")
	junk := make([]byte, 70000)
	_, _ = rand.Read(junk)
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckHeader(path); err == nil {
		t.Fatal("CheckHeader accepted random bytes")
	}
	_, err := Open(context.Background(), path, Options{})
	if err == nil {
		t.Fatal("opened random bytes as a database")
	}
	if !IsCorrupt(err) {
		t.Fatalf("IsCorrupt(%v) = false", err)
	}
	// A -wal present at quarantine time moves with the main file.
	os.WriteFile(path+"-wal", []byte("wal"), 0o600)
	dst, err := Quarantine(path, time.UnixMilli(1700000000000))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || len(b) != len(junk) {
		t.Fatalf("quarantined file: %d bytes, %v", len(b), err)
	}
	if _, err := os.Stat(dst + "-wal"); err != nil {
		t.Fatalf("wal not moved: %v", err)
	}
	if got := Quarantined(path); len(got) != 1 || got[0] != dst {
		t.Fatalf("Quarantined = %v, want [%s]", got, dst)
	}
	s, err := Open(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("fresh database after quarantine: %v", err)
	}
	s.Close()
	if err := CheckHeader(path); err != nil {
		t.Fatalf("fresh database header: %v", err)
	}
}

func TestHealthyAndMissingFilesAreNotCorrupt(t *testing.T) {
	dir := t.TempDir()
	if err := CheckHeader(filepath.Join(dir, "missing.db")); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	empty := filepath.Join(dir, "empty.db")
	os.WriteFile(empty, nil, 0o600)
	if err := CheckHeader(empty); err != nil {
		t.Fatalf("empty file: %v", err)
	}
	if IsCorrupt(os.ErrPermission) || IsCorrupt(nil) {
		t.Fatal("IsCorrupt of a non-sqlite error")
	}
}
