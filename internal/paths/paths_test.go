package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveInCreatesLayout(t *testing.T) {
	dir := t.TempDir()
	l, err := ResolveIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{l.Run, l.Logs, l.State} {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() {
			t.Fatalf("missing dir %s: %v", d, err)
		}
	}
	if runtime.GOOS != "windows" {
		if l.Socket == "" || len(l.Socket) > maxUnixSocketPath {
			t.Fatalf("bad socket path %q", l.Socket)
		}
	}
}

func TestLongDataDirFallsBackToShortSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}
	long := filepath.Join(t.TempDir(), strings.Repeat("x", 120))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := ResolveIn(long)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Socket) > maxUnixSocketPath {
		t.Fatalf("socket path too long: %d", len(l.Socket))
	}
	if strings.HasPrefix(l.Socket, long) {
		t.Fatalf("expected fallback outside data dir, got %s", l.Socket)
	}
}

func TestVerifyEndpointDirRejectsSymlinkedFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}
	base := t.TempDir()
	target := filepath.Join(base, "real")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	l := &Layout{
		Run:    filepath.Join(base, "run"),
		Socket: filepath.Join(link, "agy-x.sock"),
	}
	if err := l.VerifyEndpointDir(); err == nil {
		t.Fatal("VerifyEndpointDir accepted a symlinked fallback socket dir")
	}
	// Missing fallback dir is fine (Spawn creates it via ResolveIn).
	l.Socket = filepath.Join(base, "missing", "agy-x.sock")
	if err := l.VerifyEndpointDir(); err != nil {
		t.Fatalf("VerifyEndpointDir rejected missing dir: %v", err)
	}
	// Short socket inside Run needs no fallback dir check.
	l.Socket = filepath.Join(l.Run, "agy-x.sock")
	if err := l.VerifyEndpointDir(); err != nil {
		t.Fatalf("VerifyEndpointDir rejected short socket: %v", err)
	}
}

func TestIsWithin(t *testing.T) {
	root := filepath.FromSlash("/a/b")
	cases := map[string]bool{
		"/a/b":       true,
		"/a/b/c":     true,
		"/a/bc":      false,
		"/a":         false,
		"/a/b/../c":  false,
		"/a/b/./d/e": true,
	}
	for p, want := range cases {
		if got := IsWithin(root, filepath.FromSlash(p)); got != want {
			t.Errorf("IsWithin(%s,%s)=%v want %v", root, p, got, want)
		}
	}
}

func TestWorkspaceRootPrefersLongestContainingWorkspace(t *testing.T) {
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	outer := base
	inner := filepath.Join(base, "inner")
	os.MkdirAll(filepath.Join(inner, "sub"), 0o755)
	got, err := WorkspaceRoot([]string{outer, inner}, filepath.Join(inner, "sub"))
	if err != nil || got != inner {
		t.Fatalf("got %q err %v, want %q", got, err, inner)
	}
	got, _ = WorkspaceRoot([]string{"file://" + outer}, filepath.Join(base, "elsewhere-not-exist"))
	if got != outer {
		t.Fatalf("file:// workspace not honored: %q", got)
	}
}

func TestDataDirEnvPrecedence(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	t.Setenv(EnvDataDir, a)
	t.Setenv(EnvPluginData, b)
	d, err := DataDir()
	if err != nil {
		t.Fatal(err)
	}
	if ra, _ := filepath.EvalSymlinks(a); d != a && d != ra {
		t.Fatalf("AGYX_DATA_DIR should win: %s", d)
	}
	t.Setenv(EnvDataDir, "")
	d, _ = DataDir()
	if rb, _ := filepath.EvalSymlinks(b); d != b && d != rb {
		t.Fatalf("PLUGIN_DATA should be used: %s", d)
	}
}

func TestExpandVars(t *testing.T) {
	t.Setenv("AGYX_TEST_VAR", "/opt/x")
	if got := ExpandVars("$AGYX_TEST_VAR/y"); got != "/opt/x/y" {
		t.Fatalf("got %s", got)
	}
	if got := ExpandVars("$TMPDIR"); got == "" {
		t.Fatal("TMPDIR synthetic var empty")
	}
}
