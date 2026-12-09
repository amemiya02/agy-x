package bridge

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// perfTree builds a 2,000-directory repository: 39 top-level packages with
// 50 subdirectories each, plus an 11-level chain the agent works in. Every
// package and every chain level has instruction files, and the root has 20
// rules (half conditional) and 20 skills.
func perfTree(t testing.TB) (*tree, string, []string) {
	t.Helper()
	base := canonical(t.TempDir())
	tr := &tree{base: base, home: filepath.Join(base, "home"), outside: filepath.Join(base, "outside"), data: filepath.Join(base, "data")}
	tr.ws = filepath.Join(tr.home, "repo")
	write := func(rel, s string) {
		if err := writeFileAll(filepath.Join(tr.ws, filepath.FromSlash(rel)), s); err != nil {
			t.Fatal(err)
		}
	}
	dirs := 0
	for p := 0; p < 39; p++ {
		pkg := fmt.Sprintf("pkg%02d", p)
		write(pkg+"/CLAUDE.md", "package "+pkg+" rules\n")
		dirs++
		for c := 0; c < 50; c++ {
			write(fmt.Sprintf("%s/sub%02d/file.go", pkg, c), "package x\n")
			dirs++
		}
	}
	chain := ""
	for i := 0; i < 11; i++ {
		chain = filepath.ToSlash(filepath.Join(chain, fmt.Sprintf("level%02d", i)))
		write(chain+"/CLAUDE.md", fmt.Sprintf("chain level %d rules @../shared.md\n", i))
		write(chain+"/AGENTS.md", fmt.Sprintf("native level %d\n", i))
		dirs++
	}
	write("level00/shared.md", "shared notes\n")
	for i := 0; i < 20; i++ {
		fm := ""
		if i%2 == 0 {
			fm = fmt.Sprintf("---\npaths:\n  - \"pkg%02d/**/*.go\"\n---\n", i)
		}
		write(fmt.Sprintf(".claude/rules/r%02d.md", i), fm+fmt.Sprintf("rule %d body\n", i))
		write(fmt.Sprintf(".claude/skills/s%02d/SKILL.md", i), fmt.Sprintf("---\nname: s%02d\ndescription: skill %d\n---\nbody\n", i, i))
	}
	write("CLAUDE.md", "root rules @docs/guide.md\n")
	write("docs/guide.md", "guide\n")
	write("AGENTS.md", "native root\n")
	if dirs != 2000 {
		t.Fatalf("built %d directories, want 2000", dirs)
	}
	var files []string
	for i := 0; i < 20; i++ {
		files = append(files, filepath.Join(tr.ws, fmt.Sprintf("pkg%02d", i), "sub01", "file.go"))
	}
	return tr, filepath.Join(tr.ws, filepath.FromSlash(chain)), files
}

func TestPerformance2000Directories(t *testing.T) {
	tr, deep, files := perfTree(t)
	env := tr.env()
	cfg := allSources()
	measure := func(name, cwd string, files []string) time.Duration {
		var samples []time.Duration
		var last Bundle
		for i := 0; i < 25; i++ {
			start := time.Now()
			b, err := discover(cfg, tr.ws, cwd, files, env)
			samples = append(samples, time.Since(start))
			if err != nil {
				t.Fatal(err)
			}
			last = b
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		med, worst := samples[len(samples)/2], samples[len(samples)-1]
		injected := 0
		for _, s := range last.Sources {
			if s.Injected() {
				injected++
			}
		}
		t.Logf("%s: median %v, max %v over %d runs (%d sources, %d injected, %d bytes)",
			name, med, worst, len(samples), len(last.Sources), injected, len(last.Text))
		return med
	}
	for _, c := range []struct {
		name  string
		cwd   string
		files []string
	}{
		{"root cwd, no files", tr.ws, nil},
		{"11-deep cwd, 20 files", deep, files},
	} {
		if med := measure(c.name, c.cwd, c.files); med >= 50*time.Millisecond && !raceEnabled {
			t.Errorf("%s: median %v, want well under 50ms", c.name, med)
		}
	}
	b, _ := discover(cfg, tr.ws, deep, files, env)
	if !strings.Contains(b.Text, "chain level 10 rules") || !strings.Contains(b.Text, "rule 0 body") {
		t.Errorf("perf tree bundle incomplete:\n%s", b.Text)
	}
}

func BenchmarkDiscover2000Dirs(b *testing.B) {
	tr, deep, files := perfTree(b)
	env := tr.env()
	cfg := allSources()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := discover(cfg, tr.ws, deep, files, env); err != nil {
			b.Fatal(err)
		}
	}
}
