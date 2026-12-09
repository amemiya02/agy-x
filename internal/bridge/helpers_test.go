package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

// tree is a temporary layout: base/home is the user's home, base/home/repo
// the workspace, base/outside a directory outside both, base/data the agy-x
// data directory.
type tree struct {
	t       *testing.T
	base    string
	home    string
	ws      string
	outside string
	data    string
}

func newTree(t *testing.T) *tree {
	t.Helper()
	base := canonical(t.TempDir())
	tr := &tree{
		t:       t,
		base:    base,
		home:    filepath.Join(base, "home"),
		outside: filepath.Join(base, "outside"),
		data:    filepath.Join(base, "data"),
	}
	tr.ws = filepath.Join(tr.home, "repo")
	for _, d := range []string{tr.home, tr.ws, tr.outside, tr.data} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return tr
}

func (tr *tree) env() environment {
	return environment{
		home:       tr.home,
		claudeHome: filepath.Join(tr.home, ".claude"),
		codexHome:  filepath.Join(tr.home, ".codex"),
		denied:     []string{tr.data},
	}
}

// write creates base-relative-or-absolute path p with content s.
func (tr *tree) write(p, s string) string {
	tr.t.Helper()
	if !filepath.IsAbs(p) {
		p = filepath.Join(tr.ws, filepath.FromSlash(p))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		tr.t.Fatal(err)
	}
	return p
}

// symlink creates link → target or skips the test when the OS refuses.
func (tr *tree) symlink(target, link string) {
	tr.t.Helper()
	if !filepath.IsAbs(link) {
		link = filepath.Join(tr.ws, filepath.FromSlash(link))
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		tr.t.Skipf("symlinks unavailable: %v", err)
	}
}

func allSources() config.BridgeConfig {
	return config.BridgeConfig{Enabled: true, IncludeGlobal: true, MaxBytes: 12000, Sources: append([]string(nil), DefaultSources...)}
}

func (tr *tree) discover(cfg config.BridgeConfig, cwd string, files ...string) Bundle {
	tr.t.Helper()
	if cwd != "" && !filepath.IsAbs(cwd) {
		cwd = filepath.Join(tr.ws, filepath.FromSlash(cwd))
	}
	b, err := discover(cfg, tr.ws, cwd, files, tr.env())
	if err != nil {
		tr.t.Fatalf("discover: %v", err)
	}
	if len(b.Text) > EffectiveMaxBytes(cfg.MaxBytes) {
		tr.t.Fatalf("text is %d bytes, over the %d budget", len(b.Text), EffectiveMaxBytes(cfg.MaxBytes))
	}
	return b
}

// source returns the source whose display path is disp.
func source(t *testing.T, b Bundle, disp string) Source {
	t.Helper()
	for i, s := range b.Sources {
		if b.displayOf(i) == disp {
			return s
		}
	}
	var have []string
	for i := range b.Sources {
		have = append(have, b.displayOf(i)+"("+b.Sources[i].Skipped+")")
	}
	t.Fatalf("no source %q; have %s", disp, strings.Join(have, ", "))
	return Source{}
}

func hasSource(b Bundle, disp string) bool {
	for i := range b.Sources {
		if b.displayOf(i) == disp {
			return true
		}
	}
	return false
}

func wantSkipped(t *testing.T, b Bundle, disp, reason string) {
	t.Helper()
	if got := source(t, b, disp).Skipped; got != reason {
		t.Errorf("%s: Skipped = %q, want %q", disp, got, reason)
	}
}

func wantContains(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Errorf("missing %q in:\n%s", sub, s)
		}
	}
}

func wantNotContains(t *testing.T, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			t.Errorf("unexpected %q in:\n%s", sub, s)
		}
	}
}

// block returns the body of the block whose source attribute is disp.
func block(t *testing.T, text, disp string) string {
	t.Helper()
	open := `<repo-instructions source="` + disp + `"`
	i := strings.Index(text, open)
	if i < 0 {
		t.Fatalf("no block for %s in:\n%s", disp, text)
	}
	rest := text[i:]
	j := strings.Index(rest, "\n</repo-instructions>")
	if j < 0 {
		t.Fatalf("unterminated block for %s", disp)
	}
	return rest[:j]
}

func writeFileAll(p, s string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s), 0o644)
}
