package patcher

import (
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileDiffFormat(t *testing.T) {
	old := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n15\n"
	nw := "1\n2\nthree\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n15\nsixteen"
	got, added, removed := fileDiff("dir/f.txt", "dir/f.txt", []byte(old), []byte(nw), 0o644, 0o644)
	want := `diff --git a/dir/f.txt b/dir/f.txt
--- a/dir/f.txt
+++ b/dir/f.txt
@@ -1,6 +1,6 @@
 1
 2
-3
+three
 4
 5
 6
@@ -13,3 +13,4 @@
 13
 14
 15
+sixteen
\ No newline at end of file
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if added != 2 || removed != 1 {
		t.Fatalf("added/removed = %d/%d", added, removed)
	}
}

func TestFileDiffHeaders(t *testing.T) {
	add, a, r := fileDiff("", "n.sh", nil, []byte("x\n"), 0, 0o755)
	if !strings.Contains(add, "new file mode 100755\n--- /dev/null\n+++ b/n.sh\n@@ -0,0 +1 @@\n+x\n") || a != 1 || r != 0 {
		t.Fatalf("add diff:\n%s", add)
	}
	del, a, r := fileDiff("gone", "", []byte("a\nb\n"), nil, 0o644, 0)
	if !strings.Contains(del, "deleted file mode 100644\n--- a/gone\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-a\n-b\n") || a != 0 || r != 2 {
		t.Fatalf("delete diff:\n%s", del)
	}
	mv, _, _ := fileDiff("a", "b", []byte("x\n"), []byte("x\n"), 0o644, 0o644)
	if mv != "diff --git a/a b/b\nrename from a\nrename to b\n" {
		t.Fatalf("rename diff:\n%q", mv)
	}
	same, _, _ := fileDiff("a", "a", []byte("x\n"), []byte("x\n"), 0o644, 0o644)
	if same != "" {
		t.Fatalf("unchanged file produced a diff: %q", same)
	}
	q, _, _ := fileDiff("tab\there", "tab\there", []byte("a\n"), []byte("b\n"), 0o644, 0o644)
	if !strings.Contains(q, `--- "a/tab\there"`) {
		t.Fatalf("special names must be quoted:\n%s", q)
	}
	p, err := Parse(q)
	if err != nil || p.Files[0].Path != "tab\there" {
		t.Fatalf("quoted diff does not parse back: %v %+v", err, p)
	}
}

// roundTrip checks that the diff from old to nw parses and re-applies to nw.
func roundTrip(t *testing.T, old, nw string) {
	t.Helper()
	d, added, removed := fileDiff("f", "f", []byte(old), []byte(nw), 0o644, 0o644)
	if old == nw {
		if d != "" {
			t.Fatalf("diff for identical input: %q", d)
		}
		return
	}
	p, err := Parse(d)
	if err != nil {
		t.Fatalf("Parse(diff): %v\nold=%q\nnew=%q\ndiff:\n%s", err, old, nw, d)
	}
	if len(p.Files) != 1 || p.Files[0].Op != OpUpdate {
		t.Fatalf("unexpected parse %+v", p)
	}
	got, errs := applyHunks([]byte(old), p.Files[0].Hunks, true)
	if len(errs) > 0 {
		t.Fatalf("apply: %+v\nold=%q\nnew=%q\ndiff:\n%s", errs, old, nw, d)
	}
	if string(got) != nw {
		t.Fatalf("round trip mismatch\nold=%q\nnew=%q\ngot=%q\ndiff:\n%s", old, nw, got, d)
	}
	pa, pr := 0, 0
	for _, h := range p.Files[0].Hunks {
		for _, l := range h.Lines {
			switch l.Kind {
			case '+':
				pa++
			case '-':
				pr++
			}
		}
	}
	if pa != added || pr != removed {
		t.Fatalf("counts %d/%d, diff has %d/%d", added, removed, pa, pr)
	}
}

func randomText(r *rand.Rand, n int) string {
	alphabet := []string{"a", "b", "c", "}", "", "  a", "func x() {", "return nil"}
	var b strings.Builder
	for range n {
		b.WriteString(alphabet[r.IntN(len(alphabet))])
		b.WriteByte('\n')
	}
	s := b.String()
	if r.IntN(4) == 0 {
		s = strings.TrimSuffix(s, "\n")
	}
	return s
}

func mutate(r *rand.Rand, s string) string {
	lines := strings.SplitAfter(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for range 1 + r.IntN(6) {
		switch op := r.IntN(3); {
		case op == 0 && len(lines) > 0:
			i := r.IntN(len(lines))
			lines = append(lines[:i], lines[i+1:]...)
		case op == 1:
			i := r.IntN(len(lines) + 1)
			lines = append(lines[:i], append([]string{randomText(r, 1+r.IntN(3))}, lines[i:]...)...)
		case len(lines) > 0:
			lines[r.IntN(len(lines))] = randomText(r, 1)
		}
	}
	out := strings.Join(lines, "")
	switch r.IntN(5) {
	case 0:
		out = strings.TrimSuffix(out, "\n")
	case 1:
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
	}
	return out
}

func TestDiffRoundTripRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 3000 {
		old := randomText(r, r.IntN(40))
		nw := mutate(r, old)
		if i%10 == 0 {
			nw = randomText(r, r.IntN(40)) // unrelated content
		}
		roundTrip(t, old, nw)
	}
}

func TestDiffRoundTripLarge(t *testing.T) {
	// Large inputs exercise the anchored (patience) path and the
	// no-anchor fallback.
	r := rand.New(rand.NewPCG(3, 4))
	var b strings.Builder
	for i := range 5000 {
		if i%7 == 0 {
			b.WriteString("}\n")
			continue
		}
		b.WriteString("line ")
		b.WriteString(strings.Repeat("x", i%13))
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(" ")
		b.WriteString(strings.Repeat("y", i%17))
		b.WriteString("\n")
	}
	old := b.String()
	nw := old
	for range 20 {
		nw = mutate(r, nw)
	}
	roundTrip(t, old, nw)
	roundTrip(t, strings.Repeat("same\n", 3000), strings.Repeat("diff\n", 2000))
}

func TestDiffAppliesWithGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	old := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	nw := "a\nB\nc\nd\ne\nf\ng\nh\ni\nJ\nk"
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	d1, _, _ := fileDiff("f.txt", "f.txt", []byte(old), []byte(nw), 0o644, 0o644)
	d2, _, _ := fileDiff("", "new dir/n.txt", nil, []byte("x\ny\n"), 0, 0o644)
	if err := os.WriteFile(filepath.Join(dir, "p.diff"), []byte(d1+d2), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(git, "apply", "--unsafe-paths", "--directory=.", "p.diff")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply: %v\n%s\n%s", err, out, d1+d2)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(got) != nw {
		t.Fatalf("git applied %q, want %q", got, nw)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "new dir", "n.txt")); string(got) != "x\ny\n" {
		t.Fatalf("git created %q", got)
	}
}
