package vcs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// testGit returns a Git isolated from the developer's global configuration.
func testGit(t testing.TB) *Git {
	t.Helper()
	g, err := FindGit()
	if err != nil {
		t.Skipf("git not available: %v", err)
	}
	home := t.TempDir()
	g.Env = append(g.Env,
		"HOME="+home,
		"USERPROFILE="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
	)
	return g
}

func testCtx(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// gitT runs git in dir with a test identity and fails the test on error.
func gitT(t testing.TB, g *Git, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "-c", "init.defaultBranch=main"}, args...)
	out, err := g.Run(testCtx(t), dir, full...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// canonTempDir returns a symlink-free temp dir (macOS /var -> /private/var).
func canonTempDir(t testing.TB) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newUserRepo(t testing.TB, g *Git) string {
	t.Helper()
	dir := canonTempDir(t)
	gitT(t, g, dir, "init", "-q")
	writeFile(t, dir, "README.md", "hello\n")
	gitT(t, g, dir, "add", ".")
	gitT(t, g, dir, "commit", "-q", "-m", "init")
	return dir
}

func openShadowT(t testing.TB, g *Git, ws string) *Shadow {
	t.Helper()
	s, err := OpenShadow(testCtx(t), g, ws)
	if err != nil {
		t.Fatalf("OpenShadow: %v", err)
	}
	return s
}

func writeFile(t testing.TB, root, rel, content string) {
	t.Helper()
	writeFileMode(t, root, rel, content, 0o644)
}

func writeFileMode(t testing.TB, root, rel, content string, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func removeT(t testing.TB, root, rel string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}

func symlinkT(t testing.TB, target, root, rel string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink tests need unix semantics")
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// treeState fingerprints every entry under root (except .agy-x and .git):
// rel -> "f:<sha256>:<perm>" | "l:<target>" | "d".
func treeState(t testing.TB, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if rel == ".agy-x" || rel == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // a worktree's .git pointer file (SkipDir would skip its siblings)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			state[rel] = "l:" + target
		case info.IsDir():
			state[rel] = "d"
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			perm := info.Mode().Perm()
			if runtime.GOOS == "windows" {
				perm = 0
			}
			state[rel] = "f:" + hex.EncodeToString(sum[:]) + ":" + perm.String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func diffStates(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok {
			out = append(out, "-"+k)
		} else if v != w {
			out = append(out, "~"+k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, "+"+k)
		}
	}
	sort.Strings(out)
	return out
}

func assertSameState(t testing.TB, want, got map[string]string) {
	t.Helper()
	if d := diffStates(want, got); len(d) > 0 {
		t.Fatalf("workspace state differs: %v", d)
	}
}

func checkpointT(t testing.TB, s *Shadow, o CheckpointOpts) *Checkpoint {
	t.Helper()
	if o.Kind == "" {
		o.Kind = KindTurn
	}
	cp, err := s.Checkpoint(testCtx(t), o)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	return cp
}

func rewindT(t testing.TB, s *Shadow, id string, o RewindOpts) *RewindResult {
	t.Helper()
	res, err := s.Rewind(testCtx(t), id, o)
	if err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	return res
}

func contains(list []string, x string) bool {
	for _, v := range list {
		if v == x {
			return true
		}
	}
	return false
}

func skippedReason(res *RewindResult, p string) string {
	for _, s := range res.Skipped {
		if s.Path == p {
			return s.Reason
		}
	}
	return ""
}

// lsTreeT lists the paths of a shadow tree.
func lsTreeT(t testing.TB, s *Shadow, tree string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	if err := s.lsTree(testCtx(t), tree, func(mode, typ, oid, p string) { entries[p] = mode + " " + oid }); err != nil {
		t.Fatal(err)
	}
	return entries
}
