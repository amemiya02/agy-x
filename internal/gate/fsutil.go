package gate

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
)

// canonicalExisting returns the absolute, symlink-resolved form of an
// existing path.
func canonicalExisting(p string) (string, error) {
	abs, err := filepath.Abs(paths.ExpandHome(p))
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(r), nil
}

// canonicalLoose resolves symlinks in the deepest existing ancestor of p and
// re-appends the missing tail, so a path that does not exist yet compares
// equal to the canonical writable roots of a sandbox.Spec (on macOS /var is a
// symlink to /private/var).
func canonicalLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	abs = filepath.Clean(abs)
	var tail []string
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			parts := []string{r}
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// within reports whether p is root or beneath it. Both must be canonical.
// Comparison folds case on macOS and Windows, whose default file systems are
// case-insensitive (the sandbox package compares the same way).
func within(root, p string) bool {
	if root == "" || p == "" {
		return false
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		root = strings.ToLower(root)
		p = strings.ToLower(p)
	}
	return paths.IsWithin(root, p)
}

func withinAny(roots []string, p string) bool {
	for _, r := range roots {
		if within(r, p) {
			return true
		}
	}
	return false
}

// relExists reports whether the root-relative slash path rel exists.
func relExists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

// relIsFile reports whether the root-relative slash path rel is an existing
// non-directory.
func relIsFile(root, rel string) bool {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil && !fi.IsDir()
}

// relIsDir reports whether the root-relative slash path rel is an existing
// directory.
func relIsDir(root, rel string) bool {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil && fi.IsDir()
}

// cleanRel turns p (root-relative or absolute) into a clean root-relative
// slash path. It reports false for paths outside root, for root itself and
// for agy-x's own state (.agy-x) and git metadata (.git), which are never
// part of a diff scope.
func cleanRel(root, p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if filepath.IsAbs(p) {
		rel, ok := relTo(root, p)
		if !ok {
			return "", false
		}
		p = rel
	}
	p = path.Clean(filepath.ToSlash(p))
	if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return "", false
	}
	first, _, _ := strings.Cut(p, "/")
	if first == ".git" || first == paths.WorkspaceDirName {
		return "", false
	}
	return p, true
}

// relTo returns abs relative to root, trying the path as given and in
// canonical form (callers pass paths with and without resolved symlinks).
func relTo(root, abs string) (string, bool) {
	root = filepath.Clean(root)
	for _, cand := range []string{filepath.Clean(abs), canonicalLoose(abs)} {
		if !within(root, cand) {
			continue
		}
		if len(cand) == len(root) {
			return ".", true
		}
		// within may have matched case-insensitively; slice instead of
		// filepath.Rel so the file name keeps its on-disk spelling.
		if len(cand) > len(root) && strings.EqualFold(cand[:len(root)], root) {
			return strings.TrimLeft(cand[len(root):], `/\`), true
		}
		if rel, err := filepath.Rel(root, cand); err == nil {
			return rel, true
		}
	}
	return "", false
}
