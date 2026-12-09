package patcher

import (
	"strings"
	"testing"
)

var fuzzSeeds = []string{
	"*** Begin Patch\n*** Add File: a\n+x\n*** End Patch",
	"*** Begin Patch\n*** Update File: a\n*** Move to: b\n@@ ctx\n@@ ctx2\n a\n-b\n+c\n\n*** End of File\n*** Delete File: c\n*** End Patch",
	"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: x\n-a\n+b\n*** End Patch\nEOF",
	"diff --git a/x b/x\nindex 1..2 100644\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@ h\n a\n-b\n\\ No newline at end of file\n+c\n",
	"diff --git \"a/q\\\"\" \"b/q\\\"\"\nrename from x\nrename to y\n",
	"--- /dev/null\n+++ b/n\n@@ -0,0 +1 @@\n+n\n",
	"--- a/x\n+++ b/x\n@@\n a\n\n-b\n",
	"--- a/x\n+++ b/x\n@@ -1,99999999 +1 @@\n",
	"```\n*** Begin Patch\n```",
}

func FuzzParse(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, err := Parse(s)
		if err != nil {
			if p != nil {
				t.Fatal("non-nil patch with error")
			}
			return
		}
		if len(p.Files) == 0 {
			t.Fatal("successful parse without files")
		}
		for _, fc := range p.Files {
			if fc.Path == "" {
				t.Fatalf("empty path in %+v", fc)
			}
			switch fc.Op {
			case OpAdd, OpDelete:
				if fc.MoveTo != "" {
					t.Fatalf("MoveTo on %s", fc.Op)
				}
			case OpUpdate:
				if len(fc.Hunks) == 0 && fc.MoveTo == "" {
					t.Fatalf("update without hunks or move: %+v", fc)
				}
			default:
				t.Fatalf("bad op %q", fc.Op)
			}
			for _, h := range fc.Hunks {
				if len(h.Lines) == 0 {
					t.Fatal("empty hunk")
				}
				for _, l := range h.Lines {
					if l.Kind != ' ' && l.Kind != '-' && l.Kind != '+' {
						t.Fatalf("bad line kind %q", l.Kind)
					}
				}
				// Applying parsed hunks to arbitrary content must not panic.
				applyHunks([]byte(s), []Hunk{h}, p.Format == FormatUnified)
			}
		}
	})
}

func FuzzDiffRoundTrip(f *testing.F) {
	f.Add("a\nb\nc\n", "a\nB\nc")
	f.Add("", "x\n")
	f.Add("x", "")
	f.Add("}\n}\n}\n", "}\n};\n}\n")
	f.Fuzz(func(t *testing.T, old, nw string) {
		if len(old) > 4096 || len(nw) > 4096 {
			return
		}
		// The diff text cannot carry line endings other than LF exactly.
		old = strings.ReplaceAll(old, "\r", "")
		nw = strings.ReplaceAll(nw, "\r", "")
		roundTrip(t, old, nw)
	})
}
