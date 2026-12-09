package worktree

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffStatAndPath(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("d", "")
	e.write(w.Path, "a.txt", "line1\nCHANGED\nline3\n")
	e.write(w.Path, "sub/c.txt", "new file\n")
	// The main branch moving on must not show up in the worktree diff.
	e.write(e.repo, "main-only.txt", "m\n")
	e.git(e.repo, "add", "main-only.txt")
	e.git(e.repo, "commit", "-q", "-m", "main moves")

	full, err := e.m.Diff(ctx, e.repo, "d", false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"diff --git a/a.txt b/a.txt", "+CHANGED", "-line2", "diff --git a/sub/c.txt b/sub/c.txt", "+new file"} {
		if !strings.Contains(full, want) {
			t.Fatalf("diff lacks %q:\n%s", want, full)
		}
	}
	if strings.Contains(full, "main-only") {
		t.Fatalf("diff contains base-branch changes:\n%s", full)
	}

	stat, err := e.m.Diff(ctx, e.repo, "d", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stat, "2 files changed") || !strings.Contains(stat, "sub/c.txt") || strings.Contains(stat, "+CHANGED") {
		t.Fatalf("stat = %q", stat)
	}

	one, err := e.m.Diff(ctx, e.repo, "d", false, "sub/c.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(one, "sub/c.txt") || strings.Contains(one, "a.txt") {
		t.Fatalf("path-limited diff = %q", one)
	}
	abs, err := e.m.Diff(ctx, e.repo, "d", true, filepath.Join(w.Path, "a.txt"))
	if err != nil || !strings.Contains(abs, "a.txt") || strings.Contains(abs, "c.txt") {
		t.Fatalf("absolute path diff = %q, %v", abs, err)
	}
	dir, err := e.m.Diff(ctx, e.repo, "d", true, "sub")
	if err != nil || !strings.Contains(dir, "sub/c.txt") || strings.Contains(dir, "a.txt") {
		t.Fatalf("directory diff = %q, %v", dir, err)
	}
	// Pathspec magic is not interpreted.
	if glob, err := e.m.Diff(ctx, e.repo, "d", false, "*.txt"); err != nil || glob != "" {
		t.Fatalf("glob path diff = %q, %v", glob, err)
	}
	for _, bad := range []string{"../x", ".git/config", filepath.Join(e.repo, "README.md"), "sub/../../x"} {
		_, err := e.m.Diff(ctx, e.repo, "d", false, bad)
		wantErr(t, err, ErrInvalidPath)
	}
	// Uncommitted work shows up (it is auto-committed first).
	e.write(w.Path, "late.txt", "late\n")
	late, err := e.m.Diff(ctx, e.repo, "d", true, "")
	if err != nil || !strings.Contains(late, "late.txt") || !strings.Contains(late, "3 files changed") {
		t.Fatalf("diff after a late edit = %q, %v", late, err)
	}
}

func TestDiffTruncation(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	w := e.create("big", "")
	var b strings.Builder
	for i := 0; b.Len() < 600<<10; i++ {
		fmt.Fprintf(&b, "generated line %06d with some padding text to make it longer\n", i)
	}
	e.write(w.Path, "aaa-big.txt", b.String())
	for i := 0; i < 50; i++ {
		e.write(w.Path, fmt.Sprintf("many/f%02d.txt", i), strings.Repeat("x\n", 50))
	}
	out, err := e.m.Diff(ctx, e.repo, "big", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > DiffCap {
		t.Fatalf("diff is %d bytes, cap %d", len(out), DiffCap)
	}
	if !strings.Contains(out, "diff truncated") || !strings.Contains(out, "50 of 51 files not shown") {
		t.Fatalf("no truncation marker in the last bytes: %q", out[max(0, len(out)-300):])
	}
	if !strings.HasPrefix(out, "diff --git a/aaa-big.txt") {
		t.Fatalf("diff starts with %q", out[:80])
	}

	// A file whose blobs exceed the per-invocation budget is summarised.
	var hb strings.Builder
	line := strings.Repeat("h", 99) + "\n"
	for hb.Len() < diffBatchBytes+1024 {
		hb.WriteString(line)
	}
	e.write(w.Path, "aaa-big.txt", "small now\n")
	e.write(w.Path, "huge.txt", hb.String())
	out, err = e.m.Diff(ctx, e.repo, "big", false, "huge.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "diff of a") || !strings.Contains(out, "omitted") || len(out) > 1024 {
		t.Fatalf("huge-file diff = %q", out)
	}
	stat, err := e.m.Diff(ctx, e.repo, "big", true, "")
	if err != nil || !strings.Contains(stat, "huge.txt") || len(stat) > DiffCap {
		t.Fatalf("stat = %q, %v", stat, err)
	}
}
