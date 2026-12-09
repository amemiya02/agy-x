package codeintel

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestSanitizedEnv(t *testing.T) {
	environ := []string{
		"HOME=/home/u", "LANG=C.UTF-8", "GOPATH=/go", "GOFLAGS=-mod=mod",
		"GITHUB_TOKEN=secret", "AWS_SECRET_ACCESS_KEY=secret", "ANTHROPIC_API_KEY=secret",
		"AGYX_SOCKET=/run/agyx.sock", "LD_PRELOAD=/evil.so", "DYLD_INSERT_LIBRARIES=/evil.dylib",
		"NODE_OPTIONS=--require /ws/evil.js", "PYTHONSTARTUP=/ws/x.py", "malformed", "=nokey", "GOTELEMETRY=on",
		"PATH=/usr/bin:relative/bin::/ws/node_modules/.bin:/ws:/usr/local/bin:/usr/bin:/opt/tools/bin",
	}
	got := sanitizedEnv(environ, false, "/ws", "")
	want := []string{"GOFLAGS=-mod=mod", "GOPATH=/go", "GOTELEMETRY=off", "HOME=/home/u", "LANG=C.UTF-8", "PATH=/usr/bin:/usr/local/bin:/opt/tools/bin"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sanitizedEnv =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Windows: case-insensitive names, ';' separator, drive/UNC paths only,
	// quotes stripped, case-insensitive de-duplication.
	winEnv := []string{
		`Path=C:\Windows\system32;.\bin;C:\ws\node_modules\.bin;"C:\Program Files\nodejs";\\srv\tools;C:\WINDOWS\System32`,
		`SystemRoot=C:\Windows`, `userprofile=C:\Users\me`, `GH_TOKEN=x`, `PATHEXT=.COM;.EXE`,
	}
	wantPath := `PATH=C:\Windows\system32;C:\ws\node_modules\.bin;C:\Program Files\nodejs;\\srv\tools`
	var exclude []string
	if runtime.GOOS == "windows" {
		// Workspace exclusion relies on the host's path semantics.
		exclude = []string{`C:\ws`}
		wantPath = `PATH=C:\Windows\system32;C:\Program Files\nodejs;\\srv\tools`
	}
	got = sanitizedEnv(winEnv, true, exclude...)
	want = []string{"GOTELEMETRY=off", wantPath, `PATHEXT=.COM;.EXE`, `SystemRoot=C:\Windows`, `userprofile=C:\Users\me`}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("windows sanitizedEnv =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestResolveCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable bits")
	}
	base := canonTempDir(t)
	ws := filepath.Join(base, "ws")
	bin := filepath.Join(base, "bin")
	wsBin := filepath.Join(ws, "node_modules", ".bin")
	for _, d := range []string{bin, wsBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk := func(p string, mode os.FileMode) {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(wsBin, "srv"), 0o755)
	mk(filepath.Join(bin, "srv"), 0o755)
	mk(filepath.Join(bin, "noexec"), 0o644)
	mk(filepath.Join(ws, "local-srv"), 0o755)
	// A PATH entry outside the workspace that symlinks into it.
	link := filepath.Join(base, "sneaky")
	if err := os.Symlink(wsBin, link); err != nil {
		t.Fatal(err)
	}
	mk(filepath.Join(wsBin, "only-in-ws"), 0o755)

	pathEnv := []string{link, wsBin, bin}
	got, err := resolveCommand("srv", pathEnv, false, ws)
	if err != nil || got != filepath.Join(bin, "srv") {
		t.Fatalf("resolveCommand(srv) = %q, %v; want the copy outside the workspace", got, err)
	}
	if _, err := resolveCommand("only-in-ws", pathEnv, false, ws); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("binary only inside the workspace resolved: %v", err)
	}
	if _, err := resolveCommand("noexec", pathEnv, false, ws); err == nil {
		t.Fatal("non-executable file resolved")
	}
	for _, rel := range []string{"./local-srv", "node_modules/.bin/srv", "../x"} {
		if _, err := resolveCommand(rel, pathEnv, false, ws); err == nil || !strings.Contains(err.Error(), "bare name or an absolute path") {
			t.Fatalf("relative command %q: %v", rel, err)
		}
	}
	// Absolute paths are taken as configured (the configuration is trusted).
	abs := filepath.Join(bin, "srv")
	if got, err := resolveCommand(abs, nil, false, ws); err != nil || got != abs {
		t.Fatalf("absolute command = %q, %v", got, err)
	}
	if _, err := resolveCommand(filepath.Join(bin, "missing"), nil, false, ws); err == nil {
		t.Fatal("missing absolute command resolved")
	}
	if _, err := resolveCommand(bin, nil, false, ws); err == nil {
		t.Fatal("directory resolved as command")
	}
	if _, err := resolveCommand("  ", nil, false); err == nil {
		t.Fatal("empty command resolved")
	}
}

func TestServerFlavor(t *testing.T) {
	cases := map[string]string{
		"/usr/bin/gopls":                               "gopls",
		`C:\go\bin\gopls.exe`:                          "gopls",
		"/x/rust-analyzer":                             "rust-analyzer",
		"/x/pyright-langserver":                        "pyright",
		"/x/basedpyright-langserver":                   "pyright",
		"/opt/homebrew/bin/typescript-language-server": "typescript-language-server",
		"/opt/homebrew/lib/node_modules/typescript-language-server/lib/cli.mjs": "typescript-language-server",
		`C:\npm\typescript-language-server.cmd`:                                 "typescript-language-server",
		"/x/cli.mjs":                                                            "",
		"/x/clangd":                                                             "",
		"/x/my-gopls-2":                                                         "",
	}
	for exe, want := range cases {
		if got := serverFlavor(exe); got != want {
			t.Errorf("serverFlavor(%q) = %q, want %q", exe, got, want)
		}
	}
}

func TestHardenedInitOptions(t *testing.T) {
	opts, section, err := hardenedInitOptions("rust-analyzer", "/x/rust-analyzer", map[string]any{
		"cargo":     map[string]any{"features": "all"},
		"procMacro": map[string]any{"enable": true}, // explicit opt-in wins
	})
	if err != nil || section != "rust-analyzer" {
		t.Fatal(section, err)
	}
	cargo := opts["cargo"].(map[string]any)
	if cargo["features"] != "all" || cargo["buildScripts"].(map[string]any)["enable"] != false {
		t.Errorf("cargo = %v", cargo)
	}
	if opts["procMacro"].(map[string]any)["enable"] != true || opts["checkOnSave"] != false {
		t.Errorf("opts = %v", opts)
	}

	// typescript-language-server: tsserver pinned next to the server, never
	// the workspace copy.
	base := canonTempDir(t)
	writeFiles(t, base, map[string]string{
		"lib/node_modules/typescript-language-server/lib/cli.mjs": "",
		"lib/node_modules/typescript/lib/tsserver.js":             "",
		"ws/node_modules/typescript/lib/tsserver.js":              "",
		"ws/node_modules/typescript-language-server/lib/cli.mjs":  "",
	})
	cli := filepath.Join(base, "lib", "node_modules", "typescript-language-server", "lib", "cli.mjs")
	globalTS := filepath.Join(base, "lib", "node_modules", "typescript", "lib", "tsserver.js")
	ws := filepath.Join(base, "ws")
	opts, _, err = hardenedInitOptions("typescript-language-server", cli, nil, ws)
	if err != nil {
		t.Fatal(err)
	}
	if got := opts["tsserver"].(map[string]any)["path"]; got != globalTS {
		t.Errorf("tsserver.path = %v, want %s", got, globalTS)
	}
	// A server installed inside the workspace finds only the workspace
	// typescript, which is refused.
	wsCLI := filepath.Join(ws, "node_modules", "typescript-language-server", "lib", "cli.mjs")
	if err := os.Remove(globalTS); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hardenedInitOptions("typescript-language-server", wsCLI, nil, ws); err == nil || !strings.Contains(err.Error(), "tsserver.path") {
		t.Errorf("workspace tsserver accepted: %v", err)
	}
	// An explicitly configured path is kept.
	opts, _, err = hardenedInitOptions("typescript-language-server", wsCLI, map[string]any{"tsserver": map[string]any{"path": "/trusted/tsserver.js"}}, ws)
	if err != nil || opts["tsserver"].(map[string]any)["path"] != "/trusted/tsserver.js" {
		t.Errorf("configured tsserver.path: %v %v", opts, err)
	}
}

func TestMergeOptionsDoesNotAlias(t *testing.T) {
	base := map[string]any{"a": map[string]any{"b": 1}, "l": []any{map[string]any{"x": 1}}}
	over := map[string]any{"a": map[string]any{"c": 2}}
	m := mergeOptions(base, over)
	m["a"].(map[string]any)["b"] = 99
	m["l"].([]any)[0].(map[string]any)["x"] = 99
	if base["a"].(map[string]any)["b"] != 1 || base["l"].([]any)[0].(map[string]any)["x"] != 1 {
		t.Fatal("mergeOptions aliased its input")
	}
	if m["a"].(map[string]any)["c"] != 2 {
		t.Fatal("override lost")
	}
}

func TestConfigValue(t *testing.T) {
	s := &serverSpec{configSection: "gopls", initOptions: map[string]any{
		"ui": map[string]any{"completion": map[string]any{"usePlaceholders": true}}, "flag": 1,
	}}
	if v := s.configValue("gopls"); v.(map[string]any)["flag"] != 1 {
		t.Errorf("own section = %v", v)
	}
	if v := s.configValue(""); v.(map[string]any)["flag"] != 1 {
		t.Errorf("empty section = %v", v)
	}
	if v := s.configValue("ui.completion.usePlaceholders"); v != true {
		t.Errorf("dotted = %v", v)
	}
	if v := s.configValue("ui.missing"); v != nil {
		t.Errorf("missing = %v", v)
	}
	if v := s.configValue("flag.deeper"); v != nil {
		t.Errorf("through scalar = %v", v)
	}
	if v := (&serverSpec{configSection: "x"}).configValue("x"); v != nil {
		t.Errorf("no options = %v", v)
	}
}

func TestBuildSpecUsesSanitizedEnvironment(t *testing.T) {
	t.Setenv("AGYX_TEST_SECRET", "leak")
	t.Setenv("GITHUB_TOKEN", "leak")
	ws := canonTempDir(t)
	spec, err := buildSpec("fake", config.LSPServer{Command: []string{testExe(t), "a", "b"}}, ws, ws)
	if err != nil {
		t.Fatal(err)
	}
	if spec.exe != testExe(t) || strings.Join(spec.args, " ") != "a b" || spec.root != ws {
		t.Fatalf("spec = %+v", spec)
	}
	for _, kv := range spec.env {
		if strings.Contains(kv, "leak") {
			t.Fatalf("secret leaked into server environment: %s", kv)
		}
	}
	if _, err := buildSpec("fake", config.LSPServer{}, ws, ws); err == nil {
		t.Fatal("empty command accepted")
	}
	if _, err := buildSpec("fake", config.LSPServer{Command: []string{"definitely-not-a-real-server-xyz"}}, ws, ws); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing server: %v", err)
	}
}

func TestFindRoot(t *testing.T) {
	ws := canonTempDir(t)
	writeFiles(t, ws, map[string]string{
		"go.mod":                "module root\n",
		"svc/api/go.mod":        "module api\n",
		"svc/api/internal/x.go": "",
		"web/package.json":      "{}",
		"web/src/deep/a.ts":     "",
		"plain/b.go":            "",
	})
	cases := []struct {
		dir     string
		markers []string
		want    string
	}{
		{"svc/api/internal", []string{"go.mod"}, "svc/api"},
		{"plain", []string{"go.mod"}, "."},
		{"web/src/deep", []string{"package.json", "tsconfig.json"}, "web"},
		{"web/src/deep", nil, "."},
		{"web/src/deep", []string{"../escape", ""}, "."},
	}
	for _, tc := range cases {
		got := findRoot(filepath.Join(ws, tc.dir), ws, tc.markers)
		if want := filepath.Join(ws, tc.want); got != want {
			t.Errorf("findRoot(%s, %v) = %s, want %s", tc.dir, tc.markers, got, want)
		}
	}
	// Markers above the workspace are never used.
	inner := filepath.Join(ws, "plain")
	if got := findRoot(inner, inner, []string{"go.mod"}); got != inner {
		t.Errorf("root escaped the workspace: %s", got)
	}
}

func TestLanguageIDFor(t *testing.T) {
	cases := []struct{ cfg, lang, path, want string }{
		{"typescript", "ts", "a.tsx", "typescriptreact"},
		{"typescript", "ts", "a.jsx", "javascriptreact"},
		{"typescript", "ts", "a.mjs", "javascript"},
		{"typescript", "ts", "a.cts", "typescript"},
		{"javascript", "js", "a.ts", "typescript"},
		{"go", "golang", "a.go", "go"},
		{"", "python", "a.py", "python"},
	}
	for _, tc := range cases {
		if got := languageIDFor(tc.cfg, tc.lang, tc.path); got != tc.want {
			t.Errorf("languageIDFor(%q, %q, %q) = %q, want %q", tc.cfg, tc.lang, tc.path, got, tc.want)
		}
	}
}
