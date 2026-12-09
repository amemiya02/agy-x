package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestResolvePath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "ws")
	out := filepath.Join(base, "out")
	for _, d := range []string{ws, out, filepath.Join(out, "deep")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustLink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	mustLink(out, filepath.Join(ws, "abs"))                                // absolute link out
	mustLink(filepath.Join("..", "out", "deep"), filepath.Join(ws, "rel")) // relative link out
	mustLink(filepath.Join(out, "missing", "f"), filepath.Join(ws, "dangling"))
	mustLink(filepath.Join(ws, "l2"), filepath.Join(ws, "l1"))
	mustLink(filepath.Join(ws, "l1"), filepath.Join(ws, "l2"))
	sep := string(filepath.Separator)
	cases := []struct {
		in, want string
		ok       bool
	}{
		{filepath.Join(ws, "new", "file"), filepath.Join(ws, "new", "file"), true},
		{filepath.Join(ws, "abs", "x"), filepath.Join(out, "x"), true},
		{filepath.Join(ws, "abs", "new", "y"), filepath.Join(out, "new", "y"), true},
		{filepath.Join(ws, "rel", "z"), filepath.Join(out, "deep", "z"), true},
		{ws + sep + "rel" + sep + ".." + sep + "z", filepath.Join(out, "z"), true},
		{ws + sep + "abs" + sep + ".." + sep + "q", filepath.Join(base, "q"), true},
		{filepath.Join(ws, "dangling"), filepath.Join(out, "missing", "f"), true},
		// ".." below a missing directory climbs back and still follows links.
		{ws + sep + "nothere" + sep + ".." + sep + "abs" + sep + "x", filepath.Join(out, "x"), true},
		{ws + sep + "a" + sep + "b" + sep + ".." + sep + ".." + sep + "rel" + sep + "z", filepath.Join(out, "deep", "z"), true},
		{ws + sep + "a" + sep + "b" + sep + ".." + sep + "c", filepath.Join(ws, "a", "c"), true},
		{filepath.Join(ws, "l1", "x"), "", false},
		{"relative/path", "", false},
	}
	shared := &pathCtx{}
	for _, c := range cases {
		got, ok := resolvePath(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("resolvePath(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
		// The per-evaluation memo must agree, fresh and warm.
		for _, pc := range []*pathCtx{{}, shared} {
			if mg, mok := pc.resolve(c.in); mok != ok || mg != got {
				t.Errorf("memoised resolve(%q) = %q, %v; want %q, %v", c.in, mg, mok, got, ok)
			}
		}
		if ok {
			if again, aok := resolvePath(got); !aok || again != got {
				t.Errorf("resolution not idempotent: %q -> %q", got, again)
			}
		}
	}
	// Warm the shared memo through a parent first, then children.
	for _, p := range []string{filepath.Join(ws, "abs"), filepath.Join(ws, "abs", "deep", "n"), filepath.Join(ws, "rel", "new"),
		filepath.Join(ws, "missing"), filepath.Join(ws, "missing", "child"), filepath.Join(ws, "dangling", "x")} {
		want, wok := resolvePath(p)
		if got, ok := shared.resolve(p); got != want || ok != wok {
			t.Errorf("warm resolve(%q) = %q, %v; want %q, %v", p, got, ok, want, wok)
		}
	}
}

func TestIsCriticalPath(t *testing.T) {
	home := filepath.FromSlash("/Users/me")
	for p, want := range map[string]bool{
		"/": true, "/usr": true, "/etc": true, "/usr/bin": true, "/usr/local/bin": true, "/var/log": true,
		"/Users": true, "/Users/me": true, "/Users/me/Documents": true, "/Users/me/.ssh": true,
		"/Users/me/code/project": false, "/Users/me/code/project/build": false, "/tmp/x/y": false,
		"/private/var/folders/ab/cd/T/x": false,
	} {
		if got := isCriticalPath(filepath.FromSlash(p), home); got != want {
			t.Errorf("isCriticalPath(%q) = %v", p, got)
		}
	}
	for p, want := range map[string]bool{`C:`: true, `C:\`: true, `c:/Windows`: true, `D:\data`: true, `C:\Users\me\proj`: false} {
		if got := winCritical(p); got != want {
			t.Errorf("winCritical(%q) = %v", p, got)
		}
	}
}

func TestExpandRootVars(t *testing.T) {
	t.Setenv("AGYX_TEST_ROOT", "/opt/x")
	if got := expandRootVars("$AGYX_TEST_ROOT/cache"); got != "/opt/x/cache" {
		t.Errorf("expand = %q", got)
	}
	if got := expandRootVars("$AGYX_TEST_DEFINITELY_UNSET/cache"); got != "" {
		t.Errorf("unset variable expanded to %q", got)
	}
	if got := expandRootVars("$TMPDIR"); got == "" {
		t.Error("TMPDIR must fall back to os.TempDir")
	}
}

// A rooted path without a drive is on the base's drive on Windows (and
// absolute elsewhere), never below the base.
func TestCleanAbsRootedPath(t *testing.T) {
	vol := ""
	if runtime.GOOS == "windows" {
		vol = "C:"
	}
	base := vol + filepath.FromSlash("/work/ws")
	want := vol + filepath.FromSlash("/x/file")
	if got := cleanAbs(base, "/x/file", ""); got != want {
		t.Errorf("cleanAbs = %q, want %q", got, want)
	}
	if got := rawAbs(base, "/x/file", ""); got != want {
		t.Errorf("rawAbs = %q, want %q", got, want)
	}
	if runtime.GOOS == "windows" {
		if got := cleanAbs(`\\srv\share\ws`, `\x`, ""); got != `\\srv\share\x` {
			t.Errorf("UNC base: cleanAbs = %q", got)
		}
		if got := cleanAbs("", `\x`, ""); got != "" {
			t.Errorf("no base: cleanAbs = %q", got)
		}
	}
}

func TestPathCtxDenyCandsMemoMatchesResolvePath(t *testing.T) {
	e, err := New(config.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	pc := &pathCtx{e: e, ws: ws, cwd: ws, home: home}
	cands := pc.denyCands()
	if len(cands) == 0 {
		t.Fatal("expected non-empty denyCands")
	}
	if len(pc.rcache) == 0 {
		t.Fatal("expected denyCands to populate pathCtx rcache")
	}
	for _, c := range cands {
		want, wok := resolvePath(c.lex)
		if c.resOK != wok || (wok && c.res != want) {
			t.Errorf("denyCand %q (%q): got %q, %v; want %q, %v", c.entry, c.lex, c.res, c.resOK, want, wok)
		}
	}
}
