package gate

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func TestPrepareToolEnvWritableOrRedirect(t *testing.T) {
	root := tempRoot(t)
	cache := tempRoot(t)
	tmp := tempRoot(t)
	base := []string{"PATH=/usr/bin:/bin", "TMPDIR=" + tmp, "GOCACHE=" + filepath.Join(cache, "go-build"),
		"XDG_CACHE_HOME=" + cache, "npm_config_cache=" + filepath.Join(cache, "npm"), "HOME=" + root}
	// Windows tools take their temp dir from TMP and TEMP, not TMPDIR.
	tmpVars := []string{"TMPDIR", "GOTMPDIR"}
	if runtime.GOOS == "windows" {
		base = append(base, "TMP="+tmp, "TEMP="+tmp)
		tmpVars = []string{"TMP", "TEMP", "GOTMPDIR"}
	}

	// Everything already writable: nothing is redirected, the spec is unchanged.
	spec := sandbox.Spec{Mode: config.SandboxWorkspaceWrite, Workspace: root, WritableRoots: []string{root, cache, tmp}, Env: base}
	te, err := prepareToolEnv(spec, root)
	if err != nil {
		t.Fatal(err)
	}
	if len(te.redirected) != 0 || te.gateDir != "" || len(te.spec.WritableRoots) != 3 || te.spec.Cwd != root {
		t.Fatalf("writable: %+v", te)
	}
	if v, _ := envValue(te.spec.Env, "GOCACHE"); v != filepath.Join(cache, "go-build") {
		t.Fatalf("GOCACHE changed to %s", v)
	}

	// Only the workspace writable: caches and temp move into the gate dir,
	// which becomes the one extra writable root.
	spec.WritableRoots = []string{root}
	te, err = prepareToolEnv(spec, root)
	if err != nil {
		t.Fatal(err)
	}
	defer te.cleanup()
	want := []string{"GOCACHE", tmpVars[0], "XDG_CACHE_HOME", "npm_config_cache"}
	if strings.Join(te.redirected, ",") != strings.Join(want, ",") {
		t.Fatalf("redirected %v want %v", te.redirected, want)
	}
	if len(te.spec.WritableRoots) != 2 || te.spec.WritableRoots[1] != te.gateDir {
		t.Fatalf("roots %v", te.spec.WritableRoots)
	}
	for _, k := range append([]string{"GOCACHE", "XDG_CACHE_HOME", "npm_config_cache"}, tmpVars...) {
		v, ok := envValue(te.spec.Env, k)
		if !ok || !within(te.gateDir, canonicalLoose(v)) {
			t.Fatalf("%s=%q not inside %s", k, v, te.gateDir)
		}
		if fi, err := os.Stat(v); err != nil || !fi.IsDir() {
			t.Fatalf("%s=%s does not exist", k, v)
		}
	}
	if v, _ := envValue(te.spec.Env, tmpVars[0]); v != te.tmpDir {
		t.Fatalf("%s %s vs %s", tmpVars[0], v, te.tmpDir)
	}
	if _, ok := envValue(te.spec.Env, "CARGO_TARGET_DIR"); ok {
		t.Fatal("target/ is writable inside the workspace; CARGO_TARGET_DIR must stay unset")
	}
	if v, _ := envValue(te.spec.Env, "PATH"); v != "/usr/bin:/bin" {
		t.Fatal("unrelated variables must pass through")
	}
	tmpDir := te.tmpDir
	te.cleanup()
	if _, err := os.Stat(tmpDir); err == nil {
		t.Fatal("per-run temp dir not removed")
	}

	// Read-only profile: the workspace stays read-only, the gate dir is the
	// only writable root, and project-local caches are redirected too.
	ro := sandbox.Spec{Mode: config.SandboxReadOnly, Workspace: root, Env: base}
	te, err = prepareToolEnv(ro, root)
	if err != nil {
		t.Fatal(err)
	}
	defer te.cleanup()
	if te.spec.Mode != config.SandboxWorkspaceWrite || len(te.spec.WritableRoots) != 1 || te.spec.WritableRoots[0] != te.gateDir || len(te.spec.ReadOnly) != 0 {
		t.Fatalf("read-only: %+v", te.spec)
	}
	if !contains(te.redirected, "CARGO_TARGET_DIR") || !contains(te.redirected, "RUFF_CACHE_DIR") {
		t.Fatalf("read-only redirected %v", te.redirected)
	}
	if writableIn(te.spec, root) {
		t.Fatal("the workspace became writable")
	}

	// Full access: nothing to do.
	te, err = prepareToolEnv(sandbox.Spec{Mode: config.SandboxFullAccess, Env: base}, root)
	if err != nil || len(te.redirected) != 0 || te.gateDir != "" {
		t.Fatalf("full access: %+v %v", te, err)
	}

	// A gate dir the spec protects cannot help: nothing is redirected.
	l := os.Getenv("AGYX_DATA_DIR")
	prot := sandbox.Spec{Mode: config.SandboxWorkspaceWrite, Workspace: root, WritableRoots: []string{root}, ReadOnly: []string{canonicalLoose(l)}, Env: base}
	te, err = prepareToolEnv(prot, root)
	if err != nil || len(te.redirected) != 0 {
		t.Fatalf("protected gate dir: %+v %v", te, err)
	}
}

func TestPruneGateDir(t *testing.T) {
	dir := tempRoot(t)
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, p := range []string{"tmp/run-old", "tmp/run-new", "cargo-target/aaa", "cargo-target/bbb", "ruff/ccc", "go-build/00"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"tmp/run-old", "cargo-target/aaa", "ruff/ccc", "go-build/00"} {
		if err := os.Chtimes(filepath.Join(dir, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	pruneGateDir(dir, time.Now())
	for p, keep := range map[string]bool{"tmp/run-old": false, "tmp/run-new": true, "cargo-target/aaa": false, "cargo-target/bbb": true, "ruff/ccc": false, "go-build/00": true} {
		_, err := os.Stat(filepath.Join(dir, p))
		if (err == nil) != keep {
			t.Errorf("%s: exists=%v want %v", p, err == nil, keep)
		}
	}
}

func TestClassifySandboxJoinsSplitDenial(t *testing.T) {
	root := tempRoot(t)
	outside := tempRoot(t)
	spec := sandbox.Spec{Mode: config.SandboxWorkspaceWrite, Workspace: root, Cwd: root, WritableRoots: []string{root}}
	split := func(p string) string {
		return "error: failed to write " + p + "\n\nCaused by:\n  failed to open: " + p + "\n\nCaused by:\n  Operation not permitted (os error 1)\n"
	}
	f, ok := classifySandbox(spec, 101, split(filepath.Join(outside, "Cargo.lock")))
	if !ok || f.Kind != sandbox.KindFSWrite || f.Detail != filepath.Join(outside, "Cargo.lock") {
		t.Fatalf("split denial outside the roots: %+v %v", f, ok)
	}
	// The same text about a writable path is not a sandbox denial.
	if f, ok := classifySandbox(spec, 101, split(filepath.Join(root, "Cargo.lock"))); ok {
		t.Fatalf("writable path classified: %+v", f)
	}
	// An ordinary failure is not a sandbox denial.
	if _, ok := classifySandbox(spec, 1, "calc_test.go:13: want 7\nFAIL\n"); ok {
		t.Fatal("test failure classified as sandbox")
	}
}
