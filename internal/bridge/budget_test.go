package bridge

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func lines(prefix string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s line %03d: keep this instruction in mind.\n", prefix, i)
	}
	return b.String()
}

func TestBudgetNearestScopeFirst(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.home, ".claude", "CLAUDE.md"), lines("GLOBAL", 40))
	tr.write("CLAUDE.md", lines("ROOT", 80))
	tr.write("a/CLAUDE.md", lines("MID", 10))
	tr.write("a/b/CLAUDE.md", lines("NEAR", 10))
	tr.write("a/b/.claude/skills/s1/SKILL.md", "---\nname: s1\ndescription: near skill\n---\n")

	cfg := allSources()
	cfg.MaxBytes = 4000
	b := tr.discover(cfg, "a/b")
	if len(b.Text) > cfg.MaxBytes {
		t.Fatalf("text %d > %d", len(b.Text), cfg.MaxBytes)
	}
	// The cwd level and its parent fit entirely; the big root file is cut;
	// the global file (farthest) is omitted.
	wantSkipped(t, b, "a/b/CLAUDE.md", "")
	wantSkipped(t, b, "a/b/.claude/skills/s1/SKILL.md", "")
	wantSkipped(t, b, "a/CLAUDE.md", "")
	wantSkipped(t, b, "CLAUDE.md", "")
	wantSkipped(t, b, "~/.claude/CLAUDE.md", SkipBudget)
	wantContains(t, b.Text, "NEAR line 009", "MID line 009", "ROOT line 000", "- s1: near skill",
		"[… truncated by agy-x: ", "bytes shown; read CLAUDE.md for the rest]",
		"[agy-x: the 4000-byte instruction budget is full. Omitted: ~/.claude/CLAUDE.md. Truncated: CLAUDE.md.")
	wantNotContains(t, b.Text, "ROOT line 079", "GLOBAL line")
	if !b.r.truncated[indexOf(t, b, "CLAUDE.md")] {
		t.Error("truncation not recorded")
	}
	md := b.Step().SystemMessage.Metadata["user_markdown"].(string)
	wantContains(t, md, "`CLAUDE.md` · claude · injected (truncated to fit)", "`~/.claude/CLAUDE.md` · global · omitted: over the bridge budget")
	// Output order stays general → specific.
	if strings.Index(b.Text, "ROOT line") > strings.Index(b.Text, "MID line") || strings.Index(b.Text, "MID line") > strings.Index(b.Text, "NEAR line") {
		t.Error("budgeted text is not in general → specific order")
	}
}

func indexOf(t *testing.T, b Bundle, disp string) int {
	t.Helper()
	for i := range b.Sources {
		if b.displayOf(i) == disp {
			return i
		}
	}
	t.Fatalf("no %s", disp)
	return -1
}

func TestBudgetNeverExceeded(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.home, ".codex", "AGENTS.md"), lines("CODEX", 30))
	tr.write("CLAUDE.md", lines("ROOT", 30)+"@docs/big.md\n")
	tr.write("docs/big.md", lines("IMPORTED", 60))
	tr.write("CLAUDE.local.md", strings.Repeat("x", 3000)) // one long line, no newline
	tr.write("x/CLAUDE.md", lines("X", 20))
	for i := 0; i < 12; i++ {
		tr.write(fmt.Sprintf("x/.claude/skills/skill%02d/SKILL.md", i), fmt.Sprintf("---\nname: skill%02d\ndescription: %s\n---\n", i, strings.Repeat("d", 120)))
	}
	cfg := allSources()
	for max := 1; max <= 14000; max += 97 {
		cfg.MaxBytes = max
		b, err := discover(cfg, tr.ws, filepath.Join(tr.ws, "x"), nil, tr.env())
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Text) > max {
			t.Fatalf("max %d: text is %d bytes", max, len(b.Text))
		}
		if open, closed := strings.Count(b.Text, "<repo-instructions "), strings.Count(b.Text, "</repo-instructions>"); open != closed {
			t.Fatalf("max %d: %d blocks opened, %d closed", max, open, closed)
		}
		if open, closed := strings.Count(b.Text, "<imported source="), strings.Count(b.Text, "</imported>"); open != closed {
			t.Fatalf("max %d: %d imports opened, %d closed:\n%s", max, open, closed, b.Text)
		}
		omitted := 0
		for _, s := range b.Sources {
			if s.Skipped == SkipBudget {
				omitted++
			}
		}
		if omitted > 0 && max >= 200 && !strings.Contains(b.Text, "instruction budget is full") {
			t.Fatalf("max %d: %d sources omitted without a note", max, omitted)
		}
	}
}

func TestBudgetTinyAndDefault(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", lines("ROOT", 50))
	cfg := allSources()
	cfg.MaxBytes = 120
	b := tr.discover(cfg, "")
	if len(b.Text) > 120 || !strings.HasPrefix(b.Text, "[agy-x: the 120-byte instruction budget is full.") {
		t.Errorf("tiny budget text = %q", b.Text)
	}
	wantSkipped(t, b, "CLAUDE.md", SkipBudget)

	cfg.MaxBytes = 0
	b = tr.discover(cfg, "")
	if len(b.Text) > DefaultMaxBytes {
		t.Errorf("default budget exceeded: %d", len(b.Text))
	}
}

func TestBudgetSkillsTrimmedPerEntry(t *testing.T) {
	tr := newTree(t)
	for i := 0; i < 40; i++ {
		tr.write(fmt.Sprintf(".claude/skills/s%02d/SKILL.md", i), fmt.Sprintf("---\nname: s%02d\ndescription: %s\n---\n", i, strings.Repeat("w", 60)))
	}
	cfg := allSources()
	cfg.MaxBytes = 2500
	b := tr.discover(cfg, "")
	in, out := 0, 0
	for _, s := range b.Sources {
		switch s.Skipped {
		case "":
			in++
		case SkipBudget:
			out++
		}
	}
	if in == 0 || out == 0 {
		t.Fatalf("expected a partial skills index, got %d in / %d out", in, out)
	}
	if strings.Count(b.Text, "\n- s") != in {
		t.Errorf("index lines %d != injected sources %d", strings.Count(b.Text, "\n- s"), in)
	}
	wantContains(t, b.Text, "- s00:", "Omitted: ")
}

func TestCutAtLine(t *testing.T) {
	s := "first line\nsecond line\n<imported source=\"a.md\" imported-by=\"CLAUDE.md\">\nbody\n</imported>"
	if got := cutAtLine(s, 30); got != "first line\nsecond line" {
		t.Errorf("cut = %q", got)
	}
	if got := cutAtLine(s, 40); got != "first line\nsecond line" {
		t.Errorf("cut inside an open tag = %q", got)
	}
	if got := cutAtLine(s, len(s)-3); strings.HasSuffix(got, "</impor") {
		t.Errorf("cut inside a close tag = %q", got)
	}
	if got := cutAtLine("ééééé", 5); got != "éé" {
		t.Errorf("rune boundary cut = %q", got)
	}
}

func TestBudgetTagLookalikePaths(t *testing.T) {
	tr := newTree(t)
	// A directory named "<" holding files named like the framing tags makes
	// display paths such as ".claude/rules/</repo-instructions>.md".
	dir := filepath.Join(tr.ws, ".claude", "rules", "<")
	for name, prefix := range map[string]string{"repo-instructions>.md": "FORGED-A", "imported>.md": "FORGED-B"} {
		if err := writeFileAll(filepath.Join(dir, name), lines(prefix, 60)); err != nil {
			t.Skipf("file names with < and > unavailable: %v", err)
		}
	}
	tr.write("CLAUDE.md", lines("ROOT", 20))
	balanced := func(text string) {
		t.Helper()
		if o, c := strings.Count(text, "<repo-instructions "), strings.Count(text, "</repo-instructions>"); o != c {
			t.Errorf("%d opening and %d closing tags in:\n%s", o, c, text)
		}
		if n := strings.Count(text, "</imported>"); n != 0 {
			t.Errorf("%d forged </imported> in:\n%s", n, text)
		}
	}

	cfg := allSources()
	cfg.MaxBytes = 3000
	b := tr.discover(cfg, "")
	wantSkipped(t, b, ".claude/rules/</imported>.md", "")
	wantSkipped(t, b, ".claude/rules/</repo-instructions>.md", SkipBudget)
	if !b.r.truncated[indexOf(t, b, ".claude/rules/</imported>.md")] {
		t.Fatal("expected the first lookalike rule to be truncated")
	}
	wantContains(t, b.Text, "read .claude/rules/&lt;/imported>.md for the rest]", "Omitted: .claude/rules/&lt;/repo-instructions>.md.")
	balanced(b.Text)

	// Pointer blocks (render data lost in storage) name the file the same way.
	raw, err := json.Marshal(tr.discover(allSources(), ""))
	if err != nil {
		t.Fatal(err)
	}
	var stored Bundle
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	d := Delta(Bundle{}, stored)
	wantContains(t, d.Text, "/.claude/rules/&lt;/repo-instructions>.md before continuing]", "/.claude/rules/&lt;/imported>.md before continuing]")
	balanced(d.Text)
}

func TestBudgetNoteListsWhatFits(t *testing.T) {
	tr := newTree(t)
	deep := "services/payments/internal/adapters/providers/legacy/v2/handlers/http/middleware/auth"
	tr.write(deep+"/CLAUDE.md", lines("NEAR", 40))
	for i := 0; i < 12; i++ {
		tr.write(fmt.Sprintf(".claude/rules/group-%02d/a-rather-long-rule-file-name-%02d.md", i, i), lines(fmt.Sprintf("RULE%02d", i), 30))
	}
	cfg := allSources()
	cfg.MaxBytes = 4500
	b := tr.discover(cfg, deep)
	var omitted []string
	for i, s := range b.Sources {
		if s.Skipped == SkipBudget {
			omitted = append(omitted, b.displayOf(i))
		}
	}
	if len(omitted) <= noteListMax {
		t.Fatalf("want more than %d omitted files, got %d", noteListMax, len(omitted))
	}
	// Every omitted file is named: the space after the blocks allows it.
	wantContains(t, b.Text, omitted...)
	wantNotContains(t, b.Text, " more.")

	// A path over notePathMax keeps its file name.
	tr = newTree(t)
	long := strings.Repeat("a-long-directory-name/", 6) + "CLAUDE.md"
	tr.write(long, lines("FAR", 40))
	tr.write(strings.TrimSuffix(long, "CLAUDE.md")+"x/y/CLAUDE.md", lines("NEARER", 70))
	b = tr.discover(cfg, strings.TrimSuffix(long, "CLAUDE.md")+"x/y")
	wantSkipped(t, b, long, SkipBudget)
	wantContains(t, b.Text, "Omitted: …/a-long-directory-name/", "/a-long-directory-name/CLAUDE.md. Truncated: …/a-long-directory-name/", "/x/y/CLAUDE.md. Read these")
}

func TestBudgetNoteRoom(t *testing.T) {
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, fmt.Sprintf("pkg%02d/CLAUDE.md", i))
	}
	least := budgetNote(1000, many, many[:2], 0)
	wantContains(t, least, "Omitted: pkg00/CLAUDE.md, pkg01/CLAUDE.md, pkg02/CLAUDE.md, pkg03/CLAUDE.md and 26 more.",
		"Truncated: pkg00/CLAUDE.md, pkg01/CLAUDE.md.")
	if len(least) > noteBound(1000) {
		t.Errorf("minimal note %d bytes over noteBound %d", len(least), noteBound(1000))
	}
	prev := 0
	for room := len(least); room < 1200; room += 7 {
		n := budgetNote(1000, many, many[:2], room)
		if len(n) > room {
			t.Fatalf("room %d: note is %d bytes", room, len(n))
		}
		listed := strings.Count(n, "/CLAUDE.md")
		if listed < prev {
			t.Fatalf("room %d: %d paths listed, fewer than %d before", room, listed, prev)
		}
		prev = listed
	}
	all := budgetNote(1000, many, nil, 1<<20)
	wantContains(t, all, "pkg29/CLAUDE.md.")
	wantNotContains(t, all, " more", "Truncated")
	if budgetNote(1000, nil, nil, 1<<20) != "" {
		t.Error("note without files")
	}
	// The bound holds for the longest paths and the largest counts.
	huge := make([]string, 100000)
	for i := range huge {
		huge[i] = "x"
	}
	for i := range huge[:noteListMax] {
		huge[i] = strings.Repeat("d/", 200) + "CLAUDE.md"
	}
	if n := budgetNote(DefaultMaxBytes, huge, huge, 0); len(n) > noteBound(DefaultMaxBytes) {
		t.Errorf("note %d bytes over noteBound %d", len(n), noteBound(DefaultMaxBytes))
	}
}

func TestCapPathLeft(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"a/b/c.md", 20, "a/b/c.md"},
		{"aaaa/bbbb/cccc/CLAUDE.md", 18, "…/cccc/CLAUDE.md"},
		{"aaaa/bbbb/cccc/CLAUDE.md", 16, "…/CLAUDE.md"},
		{"dir/averyveryverylongfilename.md", 12, "…lename.md"},
		{"目录/文件/规则.md", 10, "…则.md"},
		{"abcdef", 3, "abc"},
		{"abcdef", 0, ""},
	} {
		got := capPathLeft(c.in, c.max)
		if got != c.want {
			t.Errorf("capPathLeft(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
		if len(got) > c.max || !utf8.ValidString(got) {
			t.Errorf("capPathLeft(%q, %d) = %q: too long or invalid", c.in, c.max, got)
		}
	}
}
