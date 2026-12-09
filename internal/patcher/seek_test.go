package patcher

import (
	"strings"
	"testing"
)

// patchFile parses an apply_patch body for a single "*** Update File: f"
// and applies it to old in memory.
func patchFile(t *testing.T, old, body string) (string, []hunkError) {
	t.Helper()
	p := mustParse(t, "*** Begin Patch\n*** Update File: f\n"+body+"\n*** End Patch")
	out, errs := applyHunks([]byte(old), p.Files[0].Hunks, false)
	return string(out), errs
}

func unifiedFile(t *testing.T, old, diff string) (string, []hunkError) {
	t.Helper()
	p := mustParse(t, "--- a/f\n+++ b/f\n"+diff)
	out, errs := applyHunks([]byte(old), p.Files[0].Hunks, true)
	return string(out), errs
}

func TestSeekApply(t *testing.T) {
	cases := []struct {
		name, old, body, want string
	}{
		{"exact", "a\nb\nc\n", "@@\n a\n-b\n+B\n c", "a\nB\nc\n"},
		{"trailing whitespace in file", "a  \nb\t\nc\n", "@@\n a\n-b\n+B\n c", "a  \nB\nc\n"},
		{"indentation differs", "    a\n    b\n", "@@\n a\n-b\n+    B", "    a\n    B\n"},
		{"unicode punctuation", "say(“hi”) — ok\nx\n", "@@\n-say(\"hi\") - ok\n+say(\"bye\")\n x", "say(\"bye\")\nx\n"},
		{"nbsp", "a\u00a0b\n", "@@\n-a b\n+ab", "ab\n"},
		{"context kept byte-for-byte", "keep  \nold\n", "@@\n keep\n-old\n+new", "keep  \nnew\n"},
		{"crlf preserved", "a\r\nb\r\nc\r\n", "@@\n a\n-b\n+B\n+B2\n c", "a\r\nB\r\nB2\r\nc\r\n"},
		{"mixed endings keep per-line endings", "a\r\nb\nc\r\nd\r\n", "@@\n a\n b\n-c\n+C", "a\r\nb\nC\r\nd\r\n"},
		{"no trailing newline preserved", "a\nb", "@@\n a\n-b\n+B", "a\nB"},
		{"append at eof without trailing newline", "a\nb", "@@\n b\n+c\n*** End of File", "a\nb\nc"},
		{"end of file anchors to the last occurrence", "x\ny\nx\ny\n", "@@\n x\n-y\n+Y\n*** End of File", "x\ny\nx\nY\n"},
		{"multiple hunks in order", "1\n2\n3\n4\n5\n6\n7\n8\n", "@@\n-2\n+two\n@@\n-7\n+seven", "1\ntwo\n3\n4\n5\n6\nseven\n8\n"},
		{"second hunk searched after the first", "a\nx\nb\nx\n", "@@\n a\n-x\n+A\n@@\n-x\n+B", "a\nA\nb\nB\n"},
		{"insertion at start", "b\nc\n", "@@\n+a\n b", "a\nb\nc\n"},
		{"pure insertion appends at end", "a\n", "@@\n+b", "a\nb\n"},
		{"pure insertion after context header", "def f():\n    pass\ndef g():\n    pass\n", "@@ def f():\n+    # doc", "def f():\n    # doc\n    pass\ndef g():\n    pass\n"},
		{"empty file", "", "@@\n+first\n+second", "first\nsecond\n"},
		{"delete everything", "a\nb\n", "@@\n-a\n-b", ""},
		{"trailing empty context stands for final newline", "a\nb\n", "@@\n a\n-b\n+B\n ", "a\nB\n"},
		{"header disambiguates", "def f():\n    x = 1\ndef g():\n    x = 1\n", "@@ def g():\n-    x = 1\n+    x = 2", "def f():\n    x = 1\ndef g():\n    x = 2\n"},
		{"stacked headers disambiguate", "class A:\n  def run():\n    pass\nclass B:\n  def run():\n    pass\n", "@@ class B:\n@@   def run():\n-    pass\n+    return", "class A:\n  def run():\n    pass\nclass B:\n  def run():\n    return\n"},
		{"header prefix match", "func veryLongName(a, b int) error {\n\treturn nil\n}\nfunc other() error {\n\treturn nil\n}\n", "@@ func veryLongName(\n-\treturn nil\n+\treturn errX", "func veryLongName(a, b int) error {\n\treturn errX\n}\nfunc other() error {\n\treturn nil\n}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, errs := patchFile(t, tc.old, tc.body)
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %+v", errs)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSeekErrors(t *testing.T) {
	cases := []struct {
		name, old, body string
		hunk            int
		reason          string
		nearest         string
	}{
		{"ambiguous", "x = 1\ny\nx = 1\n", "@@\n-x = 1\n+x = 2", 1, "ambiguous", ""},
		{"ambiguous despite header", "def f():\n  a\ndef f():\n  a\n", "@@ def f():\n-  a\n+  b", 1, "does not narrow it down", ""},
		{"not found", "alpha\nbeta\ngamma\n", "@@\n alpha\n-betta\n+delta", 1, "could not find", "lines 1-2 (1 of 2 lines similar)"},
		{"names the missing line", "alpha\nbeta\n", "@@\n alpha\n-zeta\n+x", 1, `"zeta"`, ""},
		{"end of file mismatch", "a\nb\nc\n", "@@\n-a\n+A\n*** End of File", 1, "end of the file", ""},
		{"second hunk fails", "a\nb\n", "@@\n-a\n+A\n@@\n-zzz\n+y", 2, "could not find", ""},
		{"hunk before previous", "a\nb\n", "@@\n-b\n+B\n@@\n-a\n+A", 2, "after line 2", ""},
		{"insertion context missing", "a\n", "@@ nothere\n+x", 1, "not found", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := patchFile(t, tc.old, tc.body)
			if len(errs) != 1 {
				t.Fatalf("want 1 error, got %+v", errs)
			}
			e := errs[0]
			if e.hunk != tc.hunk || !strings.Contains(e.reason, tc.reason) {
				t.Fatalf("got hunk %d %q; want hunk %d containing %q", e.hunk, e.reason, tc.hunk, tc.reason)
			}
			if tc.nearest != "" && !strings.Contains(e.nearest, tc.nearest) {
				t.Fatalf("nearest %q does not contain %q", e.nearest, tc.nearest)
			}
		})
	}
}

func TestSeekStricterPassWins(t *testing.T) {
	// The exact pass finds one match; the looser pass would find two.
	got, errs := patchFile(t, "  x\nx\n", "@@\n-x\n+y")
	if len(errs) > 0 || got != "  x\ny\n" {
		t.Fatalf("got %q %+v", got, errs)
	}
}

func TestSeekUnified(t *testing.T) {
	cases := []struct {
		name, old, diff, want string
	}{
		{"line hint picks the nearest of repeated blocks", "}\n}\n}\n}\n}\n", "@@ -4,1 +4,1 @@\n-}\n+};\n", "}\n}\n}\n};\n}\n"},
		{"drift from earlier hunk carries over", "a\n}\nx\ny\n}\nz\nw\nv\n}\nq\n", "@@ -5,1 +5,1 @@\n-a\n+A\n@@ -10,1 +10,1 @@\n-}\n+};\n", "A\n}\nx\ny\n};\nz\nw\nv\n}\nq\n"},
		{"insertion at start", "b\n", "@@ -0,0 +1 @@\n+a\n", "a\nb\n"},
		{"insertion after line", "a\nc\n", "@@ -1,0 +2 @@\n+b\n", "a\nb\nc\n"},
		{"insertion at end", "a\n", "@@ -1,0 +2 @@\n+b\n", "a\nb\n"},
		{"remove final newline", "a\nb\n", "@@ -1,2 +1,2 @@\n a\n-b\n+b\n\\ No newline at end of file\n", "a\nb"},
		{"add final newline", "a\nb", "@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+b\n", "a\nb\n"},
		{"context without newline", "a\nb", "@@ -1,2 +1,2 @@\n-a\n+A\n b\n\\ No newline at end of file\n", "A\nb"},
		{"crlf file", "a\r\nb\r\n", "@@ -1,2 +1,2 @@\n a\n-b\n+B\n", "a\r\nB\r\n"},
		{"empty file", "", "@@ -0,0 +1,2 @@\n+x\n+y\n", "x\ny\n"},
		{"stripped trailing empty context before an insertion", "\n", "@@ -1 +1,2 @@\n+x", "x\n\n"},
		{"wrong counts still apply", "a\nb\nc\n", "@@ -1,9 +1,9 @@\n a\n-b\n+B\n c\n", "a\nB\nc\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, errs := unifiedFile(t, tc.old, tc.diff)
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %+v", errs)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSeekBothHunksAmbiguousWithoutContext(t *testing.T) {
	_, errs := patchFile(t, "x\nx\n", "@@\n-x\n+A\n@@\n-x\n+B")
	if len(errs) != 2 || !strings.Contains(errs[0].reason, "ambiguous") {
		t.Fatalf("want two ambiguity errors, got %+v", errs)
	}
}

func TestSeekUnifiedTieIsAmbiguous(t *testing.T) {
	_, errs := unifiedFile(t, "x\n-\nx\n", "@@ -2,1 +2,1 @@\n-x\n+y\n")
	if len(errs) != 1 || !strings.Contains(errs[0].reason, "ambiguous") {
		t.Fatalf("want ambiguity, got %+v", errs)
	}
}

func TestSplitFileRoundTrip(t *testing.T) {
	for _, s := range []string{"", "\n", "a", "a\n", "a\r\nb", "a\r\n\r\n", "x\ny\r\nz"} {
		if got := string(splitFile([]byte(s)).bytes()); got != s {
			t.Fatalf("round trip %q -> %q", s, got)
		}
	}
}
