//go:build unix

package vcs

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
)

func TestArchiveDirRefusesSpecialFiles(t *testing.T) {
	g := testGit(t)
	ws := newUserRepo(t, g)
	s := openShadowT(t, g, ws)
	special := filepath.Join(canonTempDir(t), "special")
	writeFile(t, special, "f.txt", "x")
	if err := syscall.Mkfifo(filepath.Join(special, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveDir(testCtx(t), special, ArchiveOpts{}); !errors.Is(err, ErrUnarchivable) {
		t.Fatalf("fifo: %v", err)
	}
}
