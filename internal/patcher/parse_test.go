package patcher

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, s string) *Patch {
	t.Helper()
	p, err := Parse(s)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return p
}

func TestParseApplyPatch(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want *Patch
	}{
		{
			name: "add update delete",
			in: `*** Begin Patch
*** Add File: hello.txt
+Hello
+
+world
*** Update File: src/app.py
@@ def greet():
-    print("hi")
+    print("hello")
*** Delete File: old.txt
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpAdd, Path: "hello.txt", Content: "Hello\n\nworld\n"},
				{Op: OpUpdate, Path: "src/app.py", Hunks: []Hunk{{Context: "def greet():", Lines: []Line{{'-', `    print("hi")`}, {'+', `    print("hello")`}}}}},
				{Op: OpDelete, Path: "old.txt"},
			}},
		},
		{
			name: "move, multiple hunks, end of file",
			in: `*** Begin Patch
*** Update File: a.txt
*** Move to: dir/b.txt
@@
 one
-two
+TWO
@@ tail
 x
+y
*** End of File
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpUpdate, Path: "a.txt", MoveTo: "dir/b.txt", Hunks: []Hunk{
					{Lines: []Line{{' ', "one"}, {'-', "two"}, {'+', "TWO"}}},
					{Context: "tail", Lines: []Line{{' ', "x"}, {'+', "y"}}, EndOfFile: true},
				}},
			}},
		},
		{
			name: "pure rename",
			in: `*** Begin Patch
*** Update File: a.txt
*** Move to: b.txt
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{{Op: OpUpdate, Path: "a.txt", MoveTo: "b.txt"}}},
		},
		{
			name: "stacked context headers",
			in: `*** Begin Patch
*** Update File: m.py
@@ class Base
@@     def run(self):
-        pass
+        return 1
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpUpdate, Path: "m.py", Hunks: []Hunk{{Context: "class Base\ndef run(self):", Lines: []Line{{'-', "        pass"}, {'+', "        return 1"}}}}},
			}},
		},
		{
			name: "first hunk without @@ and bare blank context lines",
			in: `*** Begin Patch
*** Update File: f
 a

-b
+c
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpUpdate, Path: "f", Hunks: []Hunk{{Lines: []Line{{' ', "a"}, {' ', ""}, {'-', "b"}, {'+', "c"}}}}},
			}},
		},
		{
			name: "blank separator lines are dropped at hunk end",
			in: `*** Begin Patch
*** Update File: f
@@
-a
+b

*** Update File: g
@@
-c
+d

*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpUpdate, Path: "f", Hunks: []Hunk{{Lines: []Line{{'-', "a"}, {'+', "b"}}}}},
				{Op: OpUpdate, Path: "g", Hunks: []Hunk{{Lines: []Line{{'-', "c"}, {'+', "d"}}}}},
			}},
		},
		{
			name: "heredoc wrapper, CRLF and surrounding whitespace",
			in:   "\r\n  \r\napply_patch <<'EOF'\r\n*** Begin Patch\r\n*** Add File: x\r\n+1\r\n*** End Patch\r\nEOF\r\n\r\n",
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{{Op: OpAdd, Path: "x", Content: "1\n"}}},
		},
		{
			name: "markdown fence and BOM",
			in:   "\uFEFF```\n*** Begin Patch\n*** Delete File: x\n*** End Patch\n```",
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{{Op: OpDelete, Path: "x"}}},
		},
		{
			name: "unified-style header inside apply_patch",
			in: `*** Begin Patch
*** Update File: f
@@ -12,3 +12,3 @@ func main() {
-a
+b
*** End Patch`,
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{
				{Op: OpUpdate, Path: "f", Hunks: []Hunk{{Context: "func main() {", OldStart: 12, Lines: []Line{{'-', "a"}, {'+', "b"}}}}},
			}},
		},
		{
			name: "empty add file",
			in:   "*** Begin Patch\n*** Add File: empty\n*** End Patch",
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{{Op: OpAdd, Path: "empty"}}},
		},
		{
			name: "paths with spaces and absolute paths",
			in:   "*** Begin Patch\n*** Add File: dir with space/a b.txt  \n+x\n*** Delete File: /abs/path\n*** End Patch",
			want: &Patch{Format: FormatApplyPatch, Files: []FileChange{{Op: OpAdd, Path: "dir with space/a b.txt", Content: "x\n"}, {Op: OpDelete, Path: "/abs/path"}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mustParse(t, tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %#v\nwant %#v", got, tc.want)
			}
		})
	}
}

func TestParseUnified(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want *Patch
	}{
		{
			name: "git multi-file with new, deleted, renamed",
			in: `From 1234 Mon Sep 17 00:00:00 2001
Subject: [PATCH] change things

---
 a.txt | 2 +-

diff --git a/a.txt b/a.txt
index 83db48f..bf269f4 100644
--- a/a.txt
+++ b/a.txt
@@ -1,3 +1,3 @@ heading here
 one
-two
+TWO
 three
diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..e69de29
--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+hello
+world
\ No newline at end of file
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/old name.txt b/new name.txt
similarity index 100%
rename from old name.txt
rename to new name.txt
diff --git a/empty b/empty
new file mode 100755
index 0000000..e69de29
--
2.39.0
`,
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "a.txt", Hunks: []Hunk{{Context: "heading here", OldStart: 1, Lines: []Line{{' ', "one"}, {'-', "two"}, {'+', "TWO"}, {' ', "three"}}}}},
				{Op: OpAdd, Path: "new.txt", Content: "hello\nworld"},
				{Op: OpDelete, Path: "gone.txt", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{'-', "bye"}}}}},
				{Op: OpUpdate, Path: "old name.txt", MoveTo: "new name.txt"},
				{Op: OpAdd, Path: "empty"},
			}},
		},
		{
			name: "rename with changes and quoted names",
			in: `diff --git "a/sp\303\244ce\ttab" "b/dir/x"
similarity index 80%
rename from "sp\303\244ce\ttab"
rename to dir/x
--- "a/sp\303\244ce\ttab"
+++ b/dir/x
@@ -2,2 +2,2 @@
 keep
-old
+new
`,
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "späce\ttab", MoveTo: "dir/x", Hunks: []Hunk{{OldStart: 2, Lines: []Line{{' ', "keep"}, {'-', "old"}, {'+', "new"}}}}},
			}},
		},
		{
			name: "plain diff -u with timestamps and no-newline markers",
			in:   "--- a/f.c\t2024-01-01 10:00:00.000000000 +0000\n+++ b/f.c\t2024-01-02 10:00:00.000000000 +0000\n@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+b\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "f.c", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{' ', "a"}, {'-', "b"}, {'+', "b"}}, EndOfFile: true, OldMissingNewline: true}}},
			}},
		},
		{
			name: "plain diff with differing names picks the shorter base",
			in:   "--- foo.c.orig\n+++ foo.c\n@@ -1 +1 @@\n-a\n+b\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "foo.c", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{'-', "a"}, {'+', "b"}}}}},
			}},
		},
		{
			name: "removed line starting with dashes is counted, not a header",
			in:   "--- a/x\n+++ b/x\n@@ -1,2 +1,1 @@\n--- not a header\n keep\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "x", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{'-', "-- not a header"}, {' ', "keep"}}}}},
			}},
		},
		{
			name: "wrong counts are re-delimited by the next header",
			in:   "--- a/x\n+++ b/x\n@@ -1,1 +1,1 @@\n a\n-b\n+c\n d\n@@ -10,1 +10,1 @@\n-y\n+z\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "x", Hunks: []Hunk{
					{OldStart: 1, Lines: []Line{{' ', "a"}, {'-', "b"}, {'+', "c"}, {' ', "d"}}},
					{OldStart: 10, Lines: []Line{{'-', "y"}, {'+', "z"}}},
				}},
			}},
		},
		{
			name: "bare @@ header and stripped blank context",
			in:   "--- a/x\n+++ b/x\n@@\n a\n\n-b\n+c\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "x", Hunks: []Hunk{{Lines: []Line{{' ', "a"}, {' ', ""}, {'-', "b"}, {'+', "c"}}}}},
			}},
		},
		{
			name: "no-prefix git diff",
			in:   "diff --git x/y.go x/y.go\n--- x/y.go\n+++ x/y.go\n@@ -1 +1 @@\n-a\n+b\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "x/y.go", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{'-', "a"}, {'+', "b"}}}}},
			}},
		},
		{
			name: "heredoc around a git diff",
			in:   "cat <<\"PATCH\" | git apply\ndiff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\nPATCH\n",
			want: &Patch{Format: FormatUnified, Files: []FileChange{
				{Op: OpUpdate, Path: "x", Hunks: []Hunk{{OldStart: 1, Lines: []Line{{'-', "a"}, {'+', "b"}}}}},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mustParse(t, tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %#v\nwant %#v", got, tc.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		in   string
		line int
		msg  string
	}{
		{"empty", "  \n\n", 0, "empty patch"},
		{"garbage", "hello world", 1, "unrecognized patch format"},
		{"missing end", "*** Begin Patch\n*** Add File: a\n+x", 3, "missing \"*** End Patch\""},
		{"content after end", "*** Begin Patch\n*** Delete File: a\n*** End Patch\nmore", 4, "after \"*** End Patch\""},
		{"no operations", "*** Begin Patch\n*** End Patch", 2, "no file operations"},
		{"add without plus", "*** Begin Patch\n*** Add File: a\n+x\ny\n*** End Patch", 4, "must start with '+'"},
		{"add missing path", "*** Begin Patch\n*** Add File:   \n*** End Patch", 2, "missing a path"},
		{"unknown directive", "*** Begin Patch\n*** Rename File: a\n*** End Patch", 2, "unknown directive"},
		{"update without hunks", "*** Begin Patch\n*** Update File: a\n*** End Patch", 2, "has no hunks"},
		{"bad hunk line", "*** Begin Patch\n*** Update File: a\n@@\n a\n\tb\n*** End Patch", 5, "hunk lines must start with"},
		{"empty hunk", "*** Begin Patch\n*** Update File: a\n@@ ctx\n*** End Patch", 3, "empty hunk"},
		{"eof marker without lines", "*** Begin Patch\n*** Update File: a\n@@\n*** End of File\n*** End Patch", 4, "must follow hunk lines"},
		{"lines after eof marker", "*** Begin Patch\n*** Update File: a\n@@\n-a\n*** End of File\n+b\n*** End Patch", 6, "after \"*** End of File\""},
		{"move without update", "*** Begin Patch\n*** Move to: b\n*** End Patch", 2, "must directly follow"},
		{"hunk outside update", "*** Begin Patch\n+x\n*** End Patch", 2, "outside an \"*** Update File:\""},
		{"delete with body", "*** Begin Patch\n*** Delete File: a\n-x\n*** End Patch", 3, "has no body"},
		{"nested begin", "*** Begin Patch\n*** Begin Patch\n*** End Patch", 2, "nested"},
		{"bad first directive", "*** Update File: a\n@@\n-x\n*** End Patch", 1, "must start with \"*** Begin Patch\""},
		{"unified hunk without header", "--- a/x\n+++ b/x\n-a\n", 3, "expected an \"@@\" hunk header"},
		{"unified malformed hunk header", "--- a/x\n+++ b/x\n@@ -a +b @@\n-a\n", 3, "malformed hunk header"},
		{"unified empty new name", "--- /dev/null\n+++ b/\n@@\n+", 2, "empty file name"},
		{"unified empty old name", "--- a/\n+++ b/x\n@@\n-a\n", 1, "empty file name"},
		{"git empty name", "diff --git a/x b/x\n--- a/\n+++ b/x\n@@\n-a\n", 2, "empty file name"},
		{"unified binary", "diff --git a/x b/x\nindex 1..2 100644\nBinary files a/x and b/x differ\n", 3, "binary diffs"},
		{"unified git binary patch", "diff --git a/x b/x\nGIT binary patch\nliteral 1\n", 2, "binary diffs"},
		{"unified symlink", "diff --git a/l b/l\nnew file mode 120000\n--- /dev/null\n+++ b/l\n@@ -0,0 +1 @@\n+target\n", 2, "symlink diffs"},
		{"unified submodule", "diff --git a/s b/s\nindex 1..2 160000\nold mode 160000\n", 3, "submodule"},
		{"unified copy", "diff --git a/x b/y\ncopy from x\ncopy to y\n", 2, "copy diffs"},
		{"unified missing plus", "diff --git a/x b/x\n--- a/x\nfoo\n", 3, "expected a \"+++\" line"},
		{"unified mode only", "diff --git a/x b/x\nold mode 100644\nnew mode 100755\n", 1, "mode-only"},
		{"unified combined", "diff --cc x\n--- a/x\n+++ b/x\n@@@ -1,1 -1,1 +1,1 @@@\n", 4, "combined"},
		{"unified stray hunk", "@@ -1 +1 @@\n-a\n+b\n", 1, "without a preceding file header"},
		{"unified add with context", "--- /dev/null\n+++ b/x\n@@ -0,0 +1,2 @@\n+a\n b\n", 1, "only contain added lines"},
		{"unified bad quote", "--- \"a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n", 1, "unterminated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.in)
			if err == nil {
				t.Fatal("expected an error")
			}
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("want *ParseError, got %T %v", err, err)
			}
			if !errors.Is(err, ErrInvalidPatch) {
				t.Fatalf("errors.Is(ErrInvalidPatch) is false for %v", err)
			}
			if pe.Line != tc.line {
				t.Fatalf("line = %d, want %d (%v)", pe.Line, tc.line, err)
			}
			if !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("error %q does not contain %q", err, tc.msg)
			}
		})
	}
}

func TestQuoteRoundTrip(t *testing.T) {
	for _, s := range []string{"plain", "tab\there", "quote\"and\\slash", "nl\nx", "bell\a", "del\x7f"} {
		q := quoteC(s)
		if s == "plain" {
			if q != s {
				t.Fatalf("plain name quoted: %q", q)
			}
			continue
		}
		got, rest, err := unquoteC(q)
		if err != nil || rest != "" || got != s {
			t.Fatalf("round trip %q -> %q -> %q (%q, %v)", s, q, got, rest, err)
		}
	}
}

func TestParseGitHeaderNames(t *testing.T) {
	cases := []struct {
		in   string
		a, b string
		ok   bool
	}{
		{"a/x b/x", "a/x", "b/x", true},
		{"a/with space b/with space", "a/with space", "b/with space", true},
		{"a/old b/new", "a/old", "b/new", true},
		{`"a/q\"x" "b/q\"x"`, `a/q"x`, `b/q"x`, true},
		{`a/x "b/y z"`, "a/x", "b/y z", true},
		{"a/p q b/r s", "a/p q", "b/r s", true},
		{"a/p b/q b/r", "", "", false},
	}
	for _, tc := range cases {
		a, b, ok, err := parseGitHeaderNames(tc.in)
		if err != nil || a != tc.a || b != tc.b || ok != tc.ok {
			t.Errorf("parseGitHeaderNames(%q) = %q, %q, %v, %v; want %q, %q, %v", tc.in, a, b, ok, err, tc.a, tc.b, tc.ok)
		}
	}
}
