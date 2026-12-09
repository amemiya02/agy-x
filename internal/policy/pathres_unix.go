//go:build !windows

package policy

import (
	"os"
	"path/filepath"
)

func normVolumeName(vol string) string { return vol }

func normalizeComponent(_, name string, _ bool) (string, bool) {
	return name, true
}

func resolveExistingFast(_ string, _ []string, _ bool) (string, bool, bool) {
	return "", false, false
}

func lstatComponent(dir, name string) (string, componentKind) {
	fi, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return name, compMissing
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return name, compLink
	}
	return name, compRegular
}
