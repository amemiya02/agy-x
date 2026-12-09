package codeintel

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/patcher"
)

func TestUnifiedHunks(t *testing.T) {
	cases := []struct {
		name, old, new, want string
	}{
		{"equal", "a\nb\n", "a\nb\n", ""},
		{"modify middle", "1\n2\n3\n4\n5\n6\n7\n8\n9\n", "1\n2\n3\n4\nFIVE\n6\n7\n8\n9\n",
			"@@ -2,7 +2,7 @@\n 2\n 3\n 4\n-5\n+FIVE\n 6\n 7\n 8\n"},
		{"append", "a\n", "a\nb\n", "@@ -1 +1,2 @@\n a\n+b\n"},
		{"from empty", "", "x\ny\n", "@@ -0,0 +1,2 @@\n+x\n+y\n"},
		{"to empty", "x\n", "", "@@ -1 +0,0 @@\n-x\n"},
		{"add final newline", "a\nb", "a\nb\n", "@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+b\n"},
		{"drop final newline", "a\n", "a", "@@ -1 +1 @@\n-a\n+a\n\\ No newline at end of file\n"},
		{"crlf lines", "a\r\nb\r\nc\r\n", "a\r\nB\r\nc\r\n", "@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n"},
		{"two hunks", strings.Repeat("x\n", 3) + "1\n" + strings.Repeat("y\n", 10) + "2\n",
			strings.Repeat("x\n", 3) + "one\n" + strings.Repeat("y\n", 10) + "two\n",
			"@@ -1,7 +1,7 @@\n x\n x\n x\n-1\n+one\n y\n y\n y\n@@ -12,4 +12,4 @@\n y\n y\n y\n-2\n+two\n"},
		{"merged hunk (gap of 6)", "1\n2\n3\n4\n5\n6\n7\n8\n", "ONE\n2\n3\n4\n5\n6\n7\nEIGHT\n",
			"@@ -1,8 +1,8 @@\n-1\n+ONE\n 2\n 3\n 4\n 5\n 6\n 7\n-8\n+EIGHT\n"},
	}
	for _, tc := range cases {
		if got := unifiedHunks(tc.old, tc.new); got != tc.want {
			t.Errorf("%s:\n got: %q\nwant: %q", tc.name, got, tc.want)
		}
	}
}

func lcsLen(a, b []string) int {
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	return dp[0][0]
}

// TestDiffLineOpsMinimal checks that the edit script reproduces b and is
// minimal (Myers is optimal: deletions + insertions = |a| + |b| - 2·LCS).
func TestDiffLineOpsMinimal(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	alphabet := []string{"a\n", "b\n", "c\n", "d\n", "e"}
	gen := func() []string {
		var out []string
		for i := 0; i < rng.Intn(25); i++ {
			out = append(out, alphabet[rng.Intn(len(alphabet)-1)])
		}
		return out
	}
	for iter := 0; iter < 3000; iter++ {
		a, b := gen(), gen()
		ops := diffLineOps(a, b)
		var got []string
		edits, ai, bi := 0, 0, 0
		for _, op := range ops {
			switch op.kind {
			case ' ':
				if op.ai != ai || op.bi != bi || a[op.ai] != b[op.bi] {
					t.Fatalf("bad keep op %+v at a%d b%d", op, ai, bi)
				}
				got = append(got, a[op.ai])
				ai++
				bi++
			case '-':
				if op.ai != ai {
					t.Fatalf("bad delete op %+v at a%d", op, ai)
				}
				ai++
				edits++
			case '+':
				if op.bi != bi {
					t.Fatalf("bad insert op %+v at b%d", op, bi)
				}
				got = append(got, b[op.bi])
				bi++
				edits++
			}
		}
		if ai != len(a) || bi != len(b) || strings.Join(got, "") != strings.Join(b, "") {
			t.Fatalf("script does not transform %q into %q", a, b)
		}
		if want := len(a) + len(b) - 2*lcsLen(a, b); edits != want {
			t.Fatalf("%q→%q: %d edits, minimal is %d", a, b, edits, want)
		}
	}
}

func TestDiffLargeFallback(t *testing.T) {
	// Completely different large inputs exceed myersMaxD and fall back to a
	// block replacement, which must still be a correct script.
	var a, b strings.Builder
	for i := 0; i < 3000; i++ {
		a.WriteString("old line " + string(rune('a'+i%26)) + "\n")
		b.WriteString("new line " + string(rune('a'+i%26)) + "\n")
	}
	h := unifiedHunks(a.String(), b.String())
	if !strings.HasPrefix(h, "@@ -1,3000 +1,3000 @@\n") || strings.Count(h, "\n-") != 3000 || strings.Count(h, "\n+") != 3000 {
		t.Fatalf("unexpected fallback diff header %q", h[:min(len(h), 80)])
	}
}

func TestQuoteDiffPath(t *testing.T) {
	cases := map[string]string{
		"plain/file.go":  "plain/file.go",
		"with space.go":  "with space.go",
		"tab\there":      `"tab\there"`,
		`back\slash`:     `"back\\slash"`,
		`quo"te`:         `"quo\"te"`,
		"ü.go":           `"\303\274.go"`,
		" lead":          `" lead"`,
		"newline\nin.go": `"newline\nin.go"`,
	}
	for in, want := range cases {
		if got := quoteDiffPath(in); got != want {
			t.Errorf("quoteDiffPath(%q) = %s, want %s", in, got, want)
		}
	}
	if got := prefixedPath("a/", "ü.go"); got != `"a/\303\274.go"` {
		t.Errorf("prefixedPath = %s", got)
	}
	if got := prefixedPath("b/", "x.go"); got != "b/x.go" {
		t.Errorf("prefixedPath = %s", got)
	}
}

// lspPos returns the LSP position (in enc units) of the first occurrence of
// needle in text, skipping skip occurrences.
func lspPos(t *testing.T, text, needle string, skip int, enc posEncoding) lspPosition {
	t.Helper()
	off := -1
	for i := 0; i <= skip; i++ {
		j := strings.Index(text[off+1:], needle)
		if j < 0 {
			t.Fatalf("%q not found in %q", needle, text)
		}
		off += 1 + j
	}
	l, c := newTextIndex([]byte(text)).positionOf(off, enc)
	return lspPosition{Line: l, Character: c}
}

func rangeOf(t *testing.T, text, needle string, skip int, enc posEncoding) lspRange {
	t.Helper()
	s := lspPos(t, text, needle, skip, enc)
	idx := newTextIndex([]byte(text))
	off := idx.offsetOf(s.Line, s.Character, enc) + len(needle)
	l, c := idx.positionOf(off, enc)
	return lspRange{Start: s, End: lspPosition{Line: l, Character: c}}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func canonTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newTestEditFS(dir string, enc posEncoding, versions map[string]int32) *editFS {
	return newEditFS(dir, enc, os.ReadFile, func(p string) (int32, bool) {
		v, ok := versions[p]
		return v, ok
	})
}

// verifyThroughPatcher parses diff with internal/patcher, verifies it
// against dir and returns the planned content per final relative path
// (deleted files map to "<deleted>").
func verifyThroughPatcher(t *testing.T, dir, diff string) map[string]string {
	t.Helper()
	patch, err := patcher.Parse(diff)
	if err != nil {
		t.Fatalf("patcher.Parse: %v\n%s", err, diff)
	}
	plan, err := patcher.Verify(patch, patcher.Options{Root: dir})
	if err != nil {
		t.Fatalf("patcher.Verify: %v\n%s", err, diff)
	}
	out := map[string]string{}
	for _, f := range plan.Files {
		target := f.Path
		if f.MoveTo != "" {
			target = f.MoveTo
		}
		rel, err := filepath.Rel(dir, target)
		if err != nil {
			t.Fatal(err)
		}
		rel = filepath.ToSlash(rel)
		if f.Op == patcher.OpDelete {
			out[rel] = "<deleted>"
		} else {
			out[rel] = string(f.New)
		}
		if f.MoveTo != "" {
			from, _ := filepath.Rel(dir, f.Path)
			out[filepath.ToSlash(from)] = "<moved>"
		}
	}
	return out
}

func TestEditFSRoundTripThroughPatcher(t *testing.T) {
	for _, enc := range []posEncoding{encUTF16, encUTF8} {
		t.Run(enc.String(), func(t *testing.T) {
			dir := canonTempDir(t)
			files := map[string]string{
				"main.go":          "package main\n\n// 😀 emoji before Foo\nfunc Foo() {}\n\nfunc main() { Foo(); /* 𝄞 */ Foo() }\n",
				"crlf.ts":          "export function foo() {}\r\nfoo();\r\n",
				"nonl.py":          "def foo():\n    pass\n\nfoo()",
				"dir/old name.go":  "package dir\n\nvar X = foo\n",
				"gone.go":          "package gone\n",
				"ünï/código.go":    "package u\n\nvar café = foo\n",
				"untouched/keep.c": "int x;\n",
			}
			writeFiles(t, dir, files)
			uri := func(name string) string { return PathToURI(filepath.Join(dir, filepath.FromSlash(name))) }
			te := func(name, needle string, skip int, newText string) textEdit {
				return textEdit{Range: rangeOf(t, files[name], needle, skip, enc), NewText: newText}
			}
			var dc []json.RawMessage
			add := func(v any) {
				b, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				dc = append(dc, b)
			}
			add(map[string]any{"textDocument": map[string]any{"uri": uri("main.go"), "version": 3},
				"edits": []textEdit{te("main.go", "Foo", 2, "Bar"), te("main.go", "Foo", 0, "Bar"), te("main.go", "Foo", 3, "Bar"), te("main.go", "Foo", 1, "Bar")}})
			add(map[string]any{"textDocument": map[string]any{"uri": uri("crlf.ts"), "version": nil},
				"edits": []textEdit{te("crlf.ts", "foo", 0, "bar"), te("crlf.ts", "foo", 1, "bar")}})
			add(map[string]any{"textDocument": map[string]any{"uri": uri("nonl.py")},
				"edits": []textEdit{te("nonl.py", "foo", 1, "bar"), te("nonl.py", "foo", 0, "bar")}})
			// Edit then rename (edits refer to the old URI before the move).
			add(map[string]any{"textDocument": map[string]any{"uri": uri("dir/old name.go")},
				"edits": []textEdit{te("dir/old name.go", "foo", 0, "bar")}})
			add(map[string]any{"kind": "rename", "oldUri": uri("dir/old name.go"), "newUri": uri("dir/new name.go")})
			add(map[string]any{"kind": "create", "uri": uri("created/new.go")})
			add(map[string]any{"textDocument": map[string]any{"uri": uri("created/new.go")},
				"edits": []textEdit{{Range: lspRange{}, NewText: "package created\n"}}})
			add(map[string]any{"kind": "create", "uri": uri("created/empty.txt")})
			add(map[string]any{"kind": "delete", "uri": uri("gone.go")})
			add(map[string]any{"textDocument": map[string]any{"uri": uri("ünï/código.go")},
				"edits": []textEdit{te("ünï/código.go", "foo", 0, "bar")}})
			// Ignored operations.
			add(map[string]any{"kind": "create", "uri": uri("untouched/keep.c"), "options": map[string]any{"ignoreIfExists": true}})
			add(map[string]any{"kind": "delete", "uri": uri("missing.go"), "options": map[string]any{"ignoreIfNotExists": true}})

			efs := newTestEditFS(dir, enc, map[string]int32{filepath.Join(dir, "main.go"): 3})
			if err := efs.apply(&workspaceEdit{DocumentChanges: dc}); err != nil {
				t.Fatal(err)
			}
			diff, n, err := efs.diff()
			if err != nil {
				t.Fatal(err)
			}
			if n != 8 {
				t.Errorf("files = %d, want 8\n%s", n, diff)
			}
			for _, want := range []string{
				"diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n",
				"diff --git a/dir/old name.go b/dir/new name.go\nsimilarity index 66%\n",
				"rename from dir/old name.go\nrename to dir/new name.go\n",
				"diff --git a/created/new.go b/created/new.go\nnew file mode 100644\n--- /dev/null\n+++ b/created/new.go\n@@ -0,0 +1 @@\n+package created\n",
				"diff --git a/created/empty.txt b/created/empty.txt\nnew file mode 100644\n",
				"diff --git a/gone.go b/gone.go\ndeleted file mode 100644\n--- a/gone.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-package gone\n",
				`diff --git "a/\303\274n\303\257/c\303\263digo.go" "b/\303\274n\303\257/c\303\263digo.go"`,
				"-foo()\n\\ No newline at end of file\n+bar()\n\\ No newline at end of file\n",
			} {
				if !strings.Contains(diff, want) {
					t.Errorf("diff lacks %q:\n%s", want, diff)
				}
			}
			if strings.Contains(diff, "keep.c") || strings.Contains(diff, "missing.go") {
				t.Errorf("ignored operations rendered:\n%s", diff)
			}
			// Nothing was written.
			for name, content := range files {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				if err != nil || string(data) != content {
					t.Fatalf("%s modified on disk", name)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "created")); !os.IsNotExist(err) {
				t.Fatal("created directory on disk")
			}

			got := verifyThroughPatcher(t, dir, diff)
			want := map[string]string{
				"main.go":           "package main\n\n// 😀 emoji before Bar\nfunc Bar() {}\n\nfunc main() { Bar(); /* 𝄞 */ Bar() }\n",
				"crlf.ts":           "export function bar() {}\r\nbar();\r\n",
				"nonl.py":           "def bar():\n    pass\n\nbar()",
				"dir/new name.go":   "package dir\n\nvar X = bar\n",
				"dir/old name.go":   "<moved>",
				"created/new.go":    "package created\n",
				"created/empty.txt": "",
				"gone.go":           "<deleted>",
				"ünï/código.go":     "package u\n\nvar café = bar\n",
			}
			keys := func(m map[string]string) []string {
				var ks []string
				for k := range m {
					ks = append(ks, k)
				}
				sort.Strings(ks)
				return ks
			}
			if strings.Join(keys(got), ",") != strings.Join(keys(want), ",") {
				t.Fatalf("planned files %q, want %q\n%s", keys(got), keys(want), diff)
			}
			for k, w := range want {
				if got[k] != w {
					t.Errorf("%s: planned %q, want %q", k, got[k], w)
				}
			}
		})
	}
}

func TestEditFSChangesMap(t *testing.T) {
	dir := canonTempDir(t)
	writeFiles(t, dir, map[string]string{"b.go": "x := 1\n", "a.go": "y := x\n"})
	efs := newTestEditFS(dir, encUTF16, nil)
	we := &workspaceEdit{Changes: map[string][]textEdit{
		PathToURI(filepath.Join(dir, "b.go")): {{Range: lspRange{Start: lspPosition{0, 0}, End: lspPosition{0, 1}}, NewText: "z"}},
		PathToURI(filepath.Join(dir, "a.go")): {{Range: lspRange{Start: lspPosition{0, 5}, End: lspPosition{0, 6}}, NewText: "z"}},
	}}
	if err := efs.apply(we); err != nil {
		t.Fatal(err)
	}
	diff, n, err := efs.diff()
	if err != nil || n != 2 {
		t.Fatalf("diff: %d, %v", n, err)
	}
	if strings.Index(diff, "a/a.go") > strings.Index(diff, "a/b.go") {
		t.Errorf("files not in sorted order:\n%s", diff)
	}
	got := verifyThroughPatcher(t, dir, diff)
	if got["a.go"] != "y := z\n" || got["b.go"] != "z := 1\n" {
		t.Errorf("planned %q", got)
	}
}

func TestEditFSErrors(t *testing.T) {
	dir := canonTempDir(t)
	outside := canonTempDir(t)
	writeFiles(t, dir, map[string]string{"a.go": "abc\n", "b.go": "b\n"})
	writeFiles(t, outside, map[string]string{"o.go": "o\n"})
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := func(name string) string { return PathToURI(filepath.Join(dir, name)) }
	edit := func(sl, sc, el, ec int, text string) textEdit {
		return textEdit{Range: lspRange{Start: lspPosition{sl, sc}, End: lspPosition{el, ec}}, NewText: text}
	}
	raw := func(vs ...any) []json.RawMessage {
		var out []json.RawMessage
		for _, v := range vs {
			b, _ := json.Marshal(v)
			out = append(out, b)
		}
		return out
	}
	cases := []struct {
		name string
		we   workspaceEdit
		want string
	}{
		{"outside workspace", workspaceEdit{Changes: map[string][]textEdit{PathToURI(filepath.Join(outside, "o.go")): {edit(0, 0, 0, 1, "x")}}}, "outside the workspace"},
		{"overlap", workspaceEdit{Changes: map[string][]textEdit{u("a.go"): {edit(0, 0, 0, 2, "x"), edit(0, 1, 0, 3, "y")}}}, "overlapping"},
		{"inverted", workspaceEdit{Changes: map[string][]textEdit{u("a.go"): {edit(0, 2, 0, 1, "x")}}}, "inverted"},
		{"missing file", workspaceEdit{Changes: map[string][]textEdit{u("nope.go"): {edit(0, 0, 0, 0, "x")}}}, "missing file"},
		{"stale version", workspaceEdit{DocumentChanges: raw(map[string]any{"textDocument": map[string]any{"uri": u("a.go"), "version": 1}, "edits": []textEdit{edit(0, 0, 0, 1, "x")}})}, "version 1"},
		{"create existing", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "create", "uri": u("a.go")})}, "creates existing"},
		{"rename onto existing", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "rename", "oldUri": u("a.go"), "newUri": u("b.go")})}, "onto existing"},
		{"rename missing", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "rename", "oldUri": u("x.go"), "newUri": u("y.go")})}, "renames missing"},
		{"rename directory", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "rename", "oldUri": u("sub"), "newUri": u("sub2")})}, "directory"},
		{"delete directory", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "delete", "uri": u("sub"), "options": map[string]any{"recursive": true}})}, "directory"},
		{"rename out of workspace", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "rename", "oldUri": u("a.go"), "newUri": PathToURI(filepath.Join(outside, "a.go"))})}, "outside the workspace"},
		{"edit after delete", workspaceEdit{DocumentChanges: raw(
			map[string]any{"kind": "delete", "uri": u("a.go")},
			map[string]any{"textDocument": map[string]any{"uri": u("a.go")}, "edits": []textEdit{edit(0, 0, 0, 1, "x")}})}, "after moving or deleting"},
		{"unknown kind", workspaceEdit{DocumentChanges: raw(map[string]any{"kind": "chmod", "uri": u("a.go")})}, "unsupported"},
		{"non-file uri", workspaceEdit{Changes: map[string][]textEdit{"untitled:1": {edit(0, 0, 0, 0, "x")}}}, "not a file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			efs := newTestEditFS(dir, encUTF16, map[string]int32{filepath.Join(dir, "a.go"): 2})
			err := efs.apply(&tc.we)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
	// Overwriting rename and create are allowed with options.
	efs := newTestEditFS(dir, encUTF16, nil)
	if err := efs.apply(&workspaceEdit{DocumentChanges: raw(
		map[string]any{"kind": "rename", "oldUri": u("a.go"), "newUri": u("b.go"), "options": map[string]any{"overwrite": true}},
	)}); err != nil {
		t.Fatal(err)
	}
	diff, n, err := efs.diff()
	if err != nil || n != 2 || !strings.Contains(diff, "rename from a.go\nrename to b.go\n") || !strings.Contains(diff, "deleted file mode") {
		t.Fatalf("overwrite rename: %d %v\n%s", n, err, diff)
	}
}

// TestEditFSSymlinkSpelling: a server reporting a file through a symlinked
// spelling of the workspace is still recognised as inside it.
func TestEditFSSymlinkSpelling(t *testing.T) {
	real := canonTempDir(t)
	link := filepath.Join(canonTempDir(t), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeFiles(t, real, map[string]string{"a.go": "abc\n"})
	efs := newTestEditFS(real, encUTF16, nil)
	err := efs.apply(&workspaceEdit{Changes: map[string][]textEdit{
		PathToURI(filepath.Join(link, "a.go")): {{Range: lspRange{End: lspPosition{0, 1}}, NewText: "x"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	diff, n, err := efs.diff()
	if err != nil || n != 1 || !strings.Contains(diff, "-abc\n+xbc\n") {
		t.Fatalf("%d %v\n%s", n, err, diff)
	}
}

func TestSimilarity(t *testing.T) {
	if s := similarity([]byte("a\nb\nc\nd\n"), []byte("a\nb\nc\nX\n")); s != 75 {
		t.Errorf("similarity = %d", s)
	}
	if s := similarity(nil, nil); s != 100 {
		t.Errorf("similarity(empty) = %d", s)
	}
}
