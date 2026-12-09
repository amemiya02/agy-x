//go:build unix

package vcs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A repository's core.fsmonitor names a command git runs on status, diff
// and add. agy-x's git calls must never run it.
func TestGitIgnoresRepositoryFsmonitor(t *testing.T) {
	g := testGit(t)
	repo := newUserRepo(t, g)
	marker := filepath.Join(canonTempDir(t), "ran")
	hook := filepath.Join(canonTempDir(t), "fsmonitor.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> '"+marker+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, g, repo, "config", "core.fsmonitor", hook)
	writeFile(t, repo, "new.txt", "x\n")

	// Plain git runs the hook: the test would catch a regression.
	cmd := exec.Command(g.Bin, "status", "--porcelain")
	cmd.Dir = repo
	cmd.Env = SanitizeEnv(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("plain git status: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Skipf("this git does not run core.fsmonitor on status: %v", err)
	}
	os.Remove(marker)

	ctx := testCtx(t)
	for _, args := range [][]string{
		{"status", "--porcelain", "--untracked-files=all"},
		{"diff", "HEAD", "--name-only"},
		{"ls-files", "--others", "--exclude-standard"},
		{"add", "-A"},
	} {
		if _, err := g.Run(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("git %v ran the repository's fsmonitor command", args)
		}
	}
}
