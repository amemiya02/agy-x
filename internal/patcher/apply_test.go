package patcher

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// workspace creates a temp workspace and returns its canonical path.
func workspace(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, root, rel, content string, mode fs.FileMode) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func verifyText(t *testing.T, text string, opts Options) (*Plan, error) {
	t.Helper()
	p, err := Parse(text)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return Verify(p, opts)
}

func mustVerify(t *testing.T, text string, opts Options) *Plan {
	t.Helper()
	plan, err := verifyText(t, text, opts)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return plan
}

func setHook(t *testing.T, h func(phase, step, path string) error) {
	t.Helper()
	testHook = h
	t.Cleanup(func() { testHook = nil })
}

func TestVerifyApplyEndToEnd(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "src/app.go", "package app\n\nfunc A() int {\n\treturn 1\n}\n", 0o644)
	writeFile(t, root, "old.txt", "bye\n", 0o644)
	writeFile(t, root, "mv/from.txt", "one\ntwo\n", 0o644)
	patch := `*** Begin Patch
*** Add File: docs/new/readme.md
+# Title
+text
*** Update File: src/app.go
@@ func A() int {
-	return 1
+	return 2
*** Delete File: old.txt
*** Update File: mv/from.txt
*** Move to: mv/to/dest.txt
@@
 one
-two
+TWO
*** End Patch`
	opts := Options{Root: root}
	plan := mustVerify(t, patch, opts)
	if len(plan.Files) != 4 {
		t.Fatalf("plan has %d files", len(plan.Files))
	}
	want := []struct {
		op           Op
		path, moveTo string
	}{
		{OpAdd, "docs/new/readme.md", ""},
		{OpUpdate, "src/app.go", ""},
		{OpDelete, "old.txt", ""},
		{OpUpdate, "mv/from.txt", "mv/to/dest.txt"},
	}
	for i, w := range want {
		pf := plan.Files[i]
		if pf.Op != w.op || pf.Path != filepath.Join(root, filepath.FromSlash(w.path)) {
			t.Fatalf("file %d = %s %s", i, pf.Op, pf.Path)
		}
		if w.moveTo != "" && pf.MoveTo != filepath.Join(root, filepath.FromSlash(w.moveTo)) {
			t.Fatalf("file %d MoveTo = %s", i, pf.MoveTo)
		}
		if pf.Op != OpAdd && (pf.OldHash != hashBytes(pf.Old) || !pf.Existed) {
			t.Fatalf("file %d: bad hash/existed", i)
		}
	}
	if plan.Added != 4 || plan.Removed != 3 {
		t.Fatalf("added/removed = %d/%d", plan.Added, plan.Removed)
	}
	for _, s := range []string{"--- /dev/null\n+++ b/docs/new/readme.md", "-\treturn 1\n+\treturn 2", "+++ /dev/null", "rename from mv/from.txt\nrename to mv/to/dest.txt"} {
		if !strings.Contains(plan.Diff, s) {
			t.Fatalf("plan diff lacks %q:\n%s", s, plan.Diff)
		}
	}
	// Verify wrote nothing.
	if exists(root, "docs") || !exists(root, "old.txt") || exists(root, "mv/to") {
		t.Fatal("Verify modified the workspace")
	}
	res, err := Apply(plan, opts, Hooks{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(res.Files) != 4 || res.Added != 4 || res.Removed != 3 || res.Diff != plan.Diff {
		t.Fatalf("bad result %+v", res)
	}
	if got := readFile(t, root, "docs/new/readme.md"); got != "# Title\ntext\n" {
		t.Fatalf("added file = %q", got)
	}
	if got := readFile(t, root, "src/app.go"); !strings.Contains(got, "return 2") {
		t.Fatalf("updated file = %q", got)
	}
	if exists(root, "old.txt") || exists(root, "mv/from.txt") {
		t.Fatal("deleted/moved source still exists")
	}
	if got := readFile(t, root, "mv/to/dest.txt"); got != "one\nTWO\n" {
		t.Fatalf("moved file = %q", got)
	}
	// No temp files left behind.
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if strings.Contains(d.Name(), ".agyx-") {
			t.Errorf("leftover temp file %s", p)
		}
		return nil
	})
}

func TestApplyPreservesModeAndLineEndings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	root := workspace(t)
	writeFile(t, root, "run.sh", "#!/bin/sh\r\necho a\r\n", 0o751)
	writeFile(t, root, "mv.sh", "x\n", 0o700)
	defer setUmask(0o077)()
	opts := Options{Root: root}
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: run.sh\n@@\n-echo a\n+echo b\n+echo c\n*** Update File: mv.sh\n*** Move to: moved.sh\n*** Add File: new.txt\n+n\n*** End Patch", opts)
	if plan.Files[0].Mode != 0o751 || plan.Files[2].Mode != 0o644 {
		t.Fatalf("planned modes %v %v", plan.Files[0].Mode, plan.Files[2].Mode)
	}
	if _, err := Apply(plan, opts, Hooks{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "run.sh"); got != "#!/bin/sh\r\necho b\r\necho c\r\n" {
		t.Fatalf("crlf not preserved: %q", got)
	}
	for rel, want := range map[string]fs.FileMode{"run.sh": 0o751, "moved.sh": 0o700, "new.txt": 0o644} {
		fi, err := os.Stat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Fatalf("%s mode = %v, want %v", rel, fi.Mode().Perm(), want)
		}
	}
}

func threeFilePatch(t *testing.T, root string) (*Plan, Options) {
	t.Helper()
	writeFile(t, root, "a.txt", "a1\n", 0o640)
	writeFile(t, root, "c.txt", "c1\n", 0o644)
	writeFile(t, root, "d.txt", "d1\n", 0o644)
	opts := Options{Root: root}
	plan := mustVerify(t, `*** Begin Patch
*** Update File: a.txt
-a1
+a2
*** Add File: new/deep/b.txt
+b
*** Update File: c.txt
-c1
+c2
*** Delete File: d.txt
*** End Patch`, opts)
	return plan, opts
}

func assertUntouched(t *testing.T, root string) {
	t.Helper()
	if got := readFile(t, root, "a.txt"); got != "a1\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(root, "a.txt")); fi.Mode().Perm() != 0o640 {
			t.Fatalf("a.txt mode = %v", fi.Mode().Perm())
		}
	}
	if got := readFile(t, root, "c.txt"); got != "c1\n" {
		t.Fatalf("c.txt = %q", got)
	}
	if got := readFile(t, root, "d.txt"); got != "d1\n" {
		t.Fatalf("d.txt = %q", got)
	}
	if exists(root, "new") {
		t.Fatal("created directory not removed")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 3 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected entries %v", names)
	}
}

func TestApplyRollbackOnLaterWriteFailure(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	injected := errors.New("injected disk full")
	setHook(t, func(phase, step, path string) error {
		if phase == "apply" && step == "write" && filepath.Base(path) == "c.txt" {
			return injected
		}
		return nil
	})
	_, err := Apply(plan, opts, Hooks{})
	var ae *ApplyError
	if !errors.As(err, &ae) || !errors.Is(err, injected) {
		t.Fatalf("want ApplyError wrapping the injected error, got %v", err)
	}
	if !ae.Written || !ae.RolledBack || len(ae.RollbackErrs) != 0 || ae.Path != filepath.Join(root, "c.txt") {
		t.Fatalf("bad ApplyError %+v", ae)
	}
	if !strings.Contains(err.Error(), "c.txt") || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("error does not describe failure and rollback: %v", err)
	}
	assertUntouched(t, root)
}

func TestApplyRollbackWhenDirectorySyncFailsAfterRename(t *testing.T) {
	for _, target := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		t.Run(target, func(t *testing.T) {
			root := workspace(t)
			plan, opts := threeFilePatch(t, root)
			setHook(t, func(phase, step, path string) error {
				if phase == "apply" && step == "syncdir" && filepath.Base(path) == target {
					return errors.New("injected EIO on directory fsync")
				}
				return nil
			})
			_, err := Apply(plan, opts, Hooks{})
			var ae *ApplyError
			if !errors.As(err, &ae) || !ae.Written || !ae.RolledBack {
				t.Fatalf("got %v", err)
			}
			assertUntouched(t, root)
		})
	}
}

func TestApplyRollbackOnDeleteFailure(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	setHook(t, func(phase, step, path string) error {
		if phase == "apply" && step == "remove" {
			return errors.New("injected EBUSY")
		}
		return nil
	})
	_, err := Apply(plan, opts, Hooks{})
	var ae *ApplyError
	if !errors.As(err, &ae) || !ae.RolledBack || ae.Op != OpDelete {
		t.Fatalf("got %v", err)
	}
	assertUntouched(t, root)
}

func TestApplyRollbackOnMkdirFailure(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	setHook(t, func(phase, step, path string) error {
		if step == "mkdir" && filepath.Base(path) == "deep" {
			return errors.New("injected mkdir failure")
		}
		return nil
	})
	_, err := Apply(plan, opts, Hooks{})
	var ae *ApplyError
	if !errors.As(err, &ae) || !ae.RolledBack || ae.Op != OpAdd {
		t.Fatalf("got %v", err)
	}
	assertUntouched(t, root)
}

func TestApplyRollbackReadOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	root := workspace(t)
	writeFile(t, root, "a.txt", "a1\n", 0o644)
	writeFile(t, root, "ro/c.txt", "c1\n", 0o644)
	opts := Options{Root: root}
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: a.txt\n-a1\n+a2\n*** Update File: ro/c.txt\n-c1\n+c2\n*** End Patch", opts)
	ro := filepath.Join(root, "ro")
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	_, err := Apply(plan, opts, Hooks{})
	var ae *ApplyError
	if !errors.As(err, &ae) || !ae.RolledBack || ae.Path != filepath.Join(ro, "c.txt") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, root, "a.txt"); got != "a1\n" {
		t.Fatalf("a.txt not restored: %q", got)
	}
	if got := readFile(t, root, "ro/c.txt"); got != "c1\n" {
		t.Fatalf("c.txt = %q", got)
	}
}

func TestApplyRollbackIncompleteIsReported(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	setHook(t, func(phase, step, path string) error {
		switch {
		case phase == "apply" && step == "write" && filepath.Base(path) == "c.txt":
			return errors.New("injected write failure")
		case phase == "rollback" && filepath.Base(path) == "a.txt":
			return errors.New("injected restore failure")
		}
		return nil
	})
	_, err := Apply(plan, opts, Hooks{})
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.RolledBack || len(ae.RollbackErrs) != 1 {
		t.Fatalf("got %+v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "ROLLBACK INCOMPLETE") || !strings.Contains(msg, "a.txt") || !strings.Contains(msg, "injected restore failure") {
		t.Fatalf("message: %s", msg)
	}
	// Everything else was still undone.
	if exists(root, "new") || readFile(t, root, "c.txt") != "c1\n" {
		t.Fatal("other steps not rolled back")
	}
}

func TestApplyStale(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(root string)
	}{
		{"updated file modified", func(root string) { os.WriteFile(filepath.Join(root, "c.txt"), []byte("other\n"), 0o644) }},
		{"deleted file removed", func(root string) { os.Remove(filepath.Join(root, "d.txt")) }},
		{"added file created", func(root string) {
			os.MkdirAll(filepath.Join(root, "new", "deep"), 0o755)
			os.WriteFile(filepath.Join(root, "new", "deep", "b.txt"), []byte("x"), 0o644)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := workspace(t)
			plan, opts := threeFilePatch(t, root)
			tc.mutate(root)
			before := snapshot(t, root)
			_, err := Apply(plan, opts, Hooks{})
			var ae *ApplyError
			if !errors.Is(err, ErrStale) || !errors.As(err, &ae) || ae.Written {
				t.Fatalf("want ErrStale before any write, got %v", err)
			}
			if after := snapshot(t, root); after != before {
				t.Fatalf("workspace changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// snapshot renders every file and directory under root.
func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		b.WriteString(rel)
		if !d.IsDir() {
			data, _ := os.ReadFile(p)
			b.WriteString("=" + string(data))
		}
		b.WriteString(";")
		return nil
	})
	return b.String()
}

func TestBeforeApplyHook(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	calls := 0
	_, err := Apply(plan, opts, Hooks{BeforeApply: func(p *Plan) error {
		calls++
		if p != plan {
			t.Fatal("hook got a different plan")
		}
		if readFile(t, root, "a.txt") != "a1\n" {
			t.Fatal("hook ran after a write")
		}
		return errors.New("snapshot failed")
	}})
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "snapshot failed") || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	assertUntouched(t, root)

	// A file modified by someone else while the hook runs is caught by the
	// per-file check right before writing, and earlier writes are undone.
	_, err = Apply(plan, opts, Hooks{BeforeApply: func(*Plan) error {
		return os.WriteFile(filepath.Join(root, "c.txt"), []byte("racing\n"), 0o644)
	}})
	var ae *ApplyError
	if !errors.Is(err, ErrStale) || !errors.As(err, &ae) || !ae.RolledBack {
		t.Fatalf("got %v", err)
	}
	if readFile(t, root, "a.txt") != "a1\n" || readFile(t, root, "c.txt") != "racing\n" || exists(root, "new") {
		t.Fatal("not rolled back correctly")
	}
}

func TestApplyRejectsTamperedPlan(t *testing.T) {
	root := workspace(t)
	plan, opts := threeFilePatch(t, root)
	outside := workspace(t)

	p1 := *plan
	p1.Files = append([]PlannedFile(nil), plan.Files...)
	p1.Files[1].Path = filepath.Join(outside, "evil.txt")
	if _, err := Apply(&p1, opts, Hooks{}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("outside path: %v", err)
	}
	p2 := *plan
	p2.Files = append([]PlannedFile(nil), plan.Files...)
	p2.Files[0].Old = []byte("forged")
	if _, err := Apply(&p2, opts, Hooks{}); !errors.Is(err, ErrInvalidPatch) {
		t.Fatalf("inconsistent hash: %v", err)
	}
	p3 := *plan
	p3.Files = append([]PlannedFile(nil), plan.Files...)
	p3.Files[2].Path = root + string(filepath.Separator) + "sub" + string(filepath.Separator) + ".." + string(filepath.Separator) + "c.txt"
	if _, err := Apply(&p3, opts, Hooks{}); !errors.Is(err, ErrInvalidPatch) {
		t.Fatalf("unclean path: %v", err)
	}
	p4 := *plan
	p4.Files = append([]PlannedFile(nil), plan.Files...)
	p4.Files = append(p4.Files, p4.Files[0])
	if _, err := Apply(&p4, opts, Hooks{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate file: %v", err)
	}
	if _, err := Apply(nil, opts, Hooks{}); err == nil {
		t.Fatal("nil plan accepted")
	}
	assertUntouched(t, root)
}

func TestVerifyErrorListsEveryProblem(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "a.txt", "x\ny\nz\n", 0o644)
	writeFile(t, root, "exists.txt", "e\n", 0o644)
	_, err := verifyText(t, `*** Begin Patch
*** Update File: a.txt
@@
 x
-nope
+p
@@
-y
+Y
@@
-also missing
+q
*** Add File: exists.txt
+again
*** Update File: missing.txt
-a
+b
*** Delete File: ../outside.txt
*** Add File: .git/config
+x
*** End Patch`, Options{Root: root})
	var ve *VerifyError
	if !errors.As(err, &ve) {
		t.Fatalf("want *VerifyError, got %v", err)
	}
	type key struct {
		path string
		hunk int
	}
	got := map[key]error{}
	for _, p := range ve.Problems {
		got[key{p.Path, p.Hunk}] = p.Err()
	}
	want := map[key]error{
		{"a.txt", 1}:          ErrConflict,
		{"a.txt", 3}:          ErrConflict,
		{"exists.txt", 0}:     ErrConflict,
		{"missing.txt", 0}:    ErrConflict,
		{"../outside.txt", 0}: ErrOutsideRoot,
		{".git/config", 0}:    ErrDenied,
	}
	if len(got) != len(want) {
		t.Fatalf("problems: %+v", ve.Problems)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("problem %v = %v, want %v (all: %+v)", k, got[k], w, ve.Problems)
		}
	}
	for _, s := range []error{ErrConflict, ErrOutsideRoot, ErrDenied} {
		if !errors.Is(err, s) {
			t.Fatalf("errors.Is(%v) false", s)
		}
	}
	if !strings.Contains(err.Error(), "nearest match") {
		t.Fatalf("error lacks nearest context: %v", err)
	}
}

func TestVerifyMergesAndReplaces(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "f.txt", "1\n2\n3\n", 0o644)
	writeFile(t, root, "r.txt", "old content\n", 0o600)
	writeFile(t, root, "m.txt", "m\n", 0o644)
	opts := Options{Root: root}
	plan := mustVerify(t, `*** Begin Patch
*** Update File: f.txt
-1
+one
*** Update File: f.txt
-3
+three
*** Delete File: r.txt
*** Add File: r.txt
+new content
*** Add File: n.txt
+a
*** Update File: n.txt
-a
+b
*** Update File: m.txt
*** Move to: m2.txt
*** Update File: m2.txt
-m
+M
*** End Patch`, opts)
	if len(plan.Files) != 4 {
		t.Fatalf("plan files: %d", len(plan.Files))
	}
	if string(plan.Files[0].New) != "one\n2\nthree\n" {
		t.Fatalf("merged update = %q", plan.Files[0].New)
	}
	if pf := plan.Files[1]; pf.Op != OpUpdate || string(pf.New) != "new content\n" || pf.Mode != 0o600 && runtime.GOOS != "windows" {
		t.Fatalf("replace = %+v", pf)
	}
	if string(plan.Files[2].New) != "b\n" || plan.Files[2].Op != OpAdd {
		t.Fatalf("add+update = %+v", plan.Files[2])
	}
	if string(plan.Files[3].New) != "M\n" || plan.Files[3].MoveTo != filepath.Join(root, "m2.txt") {
		t.Fatalf("move+update = %+v", plan.Files[3])
	}
	if _, err := Apply(plan, opts, Hooks{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, root, "m2.txt") != "M\n" || exists(root, "m.txt") {
		t.Fatal("move not applied")
	}
}

func TestVerifyConflicts(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "a.txt", "a\n", 0o644)
	writeFile(t, root, "b.txt", "b\n", 0o644)
	cases := map[string]string{
		"double add":          "*** Add File: x\n+1\n*** Add File: x\n+2",
		"move onto existing":  "*** Update File: a.txt\n*** Move to: b.txt",
		"two moves same dest": "*** Update File: a.txt\n*** Move to: c.txt\n*** Update File: b.txt\n*** Move to: c.txt",
		"update moved source": "*** Update File: a.txt\n*** Move to: c.txt\n*** Update File: a.txt\n-a\n+A",
		"delete twice":        "*** Delete File: a.txt\n*** Delete File: a.txt",
		"delete missing":      "*** Delete File: nope.txt",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := verifyText(t, "*** Begin Patch\n"+body+"\n*** End Patch", Options{Root: root})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("want ErrConflict, got %v", err)
			}
		})
	}
}

func TestVerifyRejectsBinaryAndLargeFiles(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "bin.dat", "a\x00b\n", 0o644)
	writeFile(t, root, "big.txt", strings.Repeat("x", 100)+"\n", 0o644)
	_, err := verifyText(t, "*** Begin Patch\n*** Update File: bin.dat\n-a\x00b\n+c\n*** End Patch", Options{Root: root})
	if !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("binary: %v", err)
	}
	opts := Options{Root: root, MaxFileBytes: 50}
	if _, err := verifyText(t, "*** Begin Patch\n*** Delete File: big.txt\n*** End Patch", opts); !errors.Is(err, ErrDenied) {
		t.Fatalf("large old: %v", err)
	}
	if _, err := verifyText(t, "*** Begin Patch\n*** Add File: n.txt\n+"+strings.Repeat("y", 60)+"\n*** End Patch", opts); !errors.Is(err, ErrDenied) {
		t.Fatalf("large new: %v", err)
	}
	// Deleting a binary file is fine.
	mustVerify(t, "*** Begin Patch\n*** Delete File: bin.dat\n*** End Patch", Options{Root: root})
}

func TestVerifyUnified(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "a.txt", "1\n2\n3\n", 0o644)
	writeFile(t, root, "gone.txt", "bye\n", 0o644)
	opts := Options{Root: root}
	plan := mustVerify(t, "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -2 +2 @@\n-2\n+two\ndiff --git a/gone.txt b/gone.txt\ndeleted file mode 100644\n--- a/gone.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n", opts)
	if string(plan.Files[0].New) != "1\ntwo\n3\n" || plan.Files[1].Op != OpDelete {
		t.Fatalf("plan %+v", plan.Files)
	}
	_, err := verifyText(t, "--- a/gone.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-different\n", opts)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "does not match the deletion") {
		t.Fatalf("delete mismatch: %v", err)
	}
}

func TestVerifyCwd(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "sub/x.txt", "x\n", 0o644)
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: x.txt\n-x\n+y\n*** End Patch", Options{Root: root, Cwd: "sub"})
	if plan.Files[0].Path != filepath.Join(root, "sub", "x.txt") || !strings.Contains(plan.Diff, "a/sub/x.txt") {
		t.Fatalf("plan %+v", plan.Files[0])
	}
}

func TestVerifyNonRegularTargets(t *testing.T) {
	root := workspace(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := verifyText(t, "*** Begin Patch\n*** Delete File: dir\n*** End Patch", Options{Root: root})
	if !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory: %v", err)
	}
	writeFile(t, root, "file", "f\n", 0o644)
	_, err = verifyText(t, "*** Begin Patch\n*** Add File: file/child\n+x\n*** End Patch", Options{Root: root})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("file as parent: %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	fifo := filepath.Join(root, "fifo")
	if err := mkfifo(fifo); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	_, err = verifyText(t, "*** Begin Patch\n*** Update File: fifo\n-a\n+b\n*** End Patch", Options{Root: root})
	if !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("fifo: %v", err)
	}
}

func TestNewEnvValidation(t *testing.T) {
	root := workspace(t)
	cases := map[string]Options{
		"no root":           {},
		"missing root":      {Root: filepath.Join(root, "nope")},
		"relative writable": {Root: root, WritableRoots: []string{"rel"}},
		"negative max":      {Root: root, MaxFileBytes: -1},
		"invalid deny glob": {Root: root, DenyWrite: []string{"a/[b"}},
		"deny the root":     {Root: root, DenyWrite: []string{"./"}},
		"root is a file":    {Root: writeFile(t, root, "f", "", 0o644)},
		"nul in writable":   {Root: root, WritableRoots: []string{"/a\x00"}},
	}
	for name, o := range cases {
		if _, err := newEnv(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMultipleWritableRoots(t *testing.T) {
	root := workspace(t)
	other := workspace(t)
	writeFile(t, other, "o.txt", "o\n", 0o644)
	opts := Options{Root: root, WritableRoots: []string{root, other}}
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: "+filepath.ToSlash(filepath.Join(other, "o.txt"))+"\n-o\n+O\n*** End Patch", opts)
	if _, err := Apply(plan, opts, Hooks{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, other, "o.txt") != "O\n" {
		t.Fatal("not applied")
	}
	// Root itself is not writable when WritableRoots excludes it.
	_, err := verifyText(t, "*** Begin Patch\n*** Add File: x\n+x\n*** End Patch", Options{Root: root, WritableRoots: []string{other}})
	if !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("got %v", err)
	}
}

func TestApplyKeepsUnrelatedBytes(t *testing.T) {
	root := workspace(t)
	content := "a\n\tb  \r\nc"
	writeFile(t, root, "f", content, 0o644)
	opts := Options{Root: root}
	plan := mustVerify(t, "*** Begin Patch\n*** Update File: f\n@@\n-c\n+C\n*** End of File\n*** End Patch", opts)
	if _, err := Apply(plan, opts, Hooks{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "f"); got != "a\n\tb  \r\nC" {
		t.Fatalf("got %q", got)
	}
	if !bytes.Equal(plan.Files[0].Old, []byte(content)) {
		t.Fatal("Old differs from the file")
	}
}

func TestVerifyRejectsNestedPaths(t *testing.T) {
	root := workspace(t)
	writeFile(t, root, "a.txt", "a\n", 0o644)
	for name, body := range map[string]string{
		"add file and child":    "*** Add File: x\n+1\n*** Add File: x/y\n+2",
		"add child then file":   "*** Add File: x/y\n+2\n*** Add File: x\n+1",
		"move under new file":   "*** Update File: a.txt\n*** Move to: d/e.txt\n*** Add File: d\n+1",
		"move under itself":     "*** Update File: a.txt\n*** Move to: a.txt/b",
		"delete then add below": "*** Delete File: a.txt\n*** Add File: a.txt/b\n+x",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := verifyText(t, "*** Begin Patch\n"+body+"\n*** End Patch", Options{Root: root})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("want ErrConflict, got %v", err)
			}
		})
	}
}

func TestApplyLastMomentChecks(t *testing.T) {
	t.Run("file rewritten just before rename", func(t *testing.T) {
		root := workspace(t)
		plan, opts := threeFilePatch(t, root)
		setHook(t, func(phase, step, path string) error {
			if phase == "apply" && step == "write" && filepath.Base(path) == "c.txt" {
				return os.WriteFile(path, []byte("concurrent edit\n"), 0o644)
			}
			return nil
		})
		_, err := Apply(plan, opts, Hooks{})
		var ae *ApplyError
		if !errors.Is(err, ErrStale) || !errors.As(err, &ae) || !ae.RolledBack {
			t.Fatalf("got %v", err)
		}
		if readFile(t, root, "c.txt") != "concurrent edit\n" || readFile(t, root, "a.txt") != "a1\n" || exists(root, "new") {
			t.Fatal("concurrent edit lost or not rolled back")
		}
	})
	t.Run("file created just before rename", func(t *testing.T) {
		root := workspace(t)
		plan, opts := threeFilePatch(t, root)
		setHook(t, func(phase, step, path string) error {
			if phase == "apply" && step == "write" && filepath.Base(path) == "b.txt" {
				return os.WriteFile(path, []byte("theirs\n"), 0o644)
			}
			return nil
		})
		_, err := Apply(plan, opts, Hooks{})
		if !errors.Is(err, ErrStale) {
			t.Fatalf("got %v", err)
		}
		if readFile(t, root, "new/deep/b.txt") != "theirs\n" || readFile(t, root, "a.txt") != "a1\n" {
			t.Fatal("foreign file overwritten or rollback incomplete")
		}
	})
}

func TestNormalizationAndCaseVariants(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS file systems are normalization-insensitive")
	}
	root := workspace(t)
	nfc, nfd := "résumé.md", "résumé.md"
	writeFile(t, root, nfc, "cv\n", 0o644)
	if _, err := os.Stat(filepath.Join(root, nfd)); err != nil {
		t.Skip("volume is normalization-sensitive")
	}
	opts := Options{Root: root, DenyWrite: []string{nfc}}
	_, err := verifyText(t, "*** Begin Patch\n*** Update File: "+nfd+"\n-cv\n+x\n*** End Patch", opts)
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("NFD spelling of a denied file: %v", err)
	}
	// Two spellings of one file in one patch.
	_, err = verifyText(t, "*** Begin Patch\n*** Update File: "+nfc+"\n-cv\n+x\n*** Update File: "+nfd+"\n-cv\n+y\n*** End Patch", Options{Root: root})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("same file twice: %v", err)
	}
	// The Kelvin sign folds to "k" on case-insensitive APFS.
	if err := os.Mkdir(filepath.Join(root, "keys"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "Keys")); err != nil {
		t.Skip("volume does not fold the Kelvin sign")
	}
	_, err = verifyText(t, "*** Begin Patch\n*** Add File: Keys/id\n+x\n*** End Patch", Options{Root: root, DenyWrite: []string{"keys"}})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("Kelvin-sign spelling of a denied dir: %v", err)
	}
}
