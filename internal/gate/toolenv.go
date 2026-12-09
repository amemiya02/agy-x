package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// gateDirName is the gate-owned directory under the agy-x data dir.
const gateDirName = "gate"

// Toolchains inside the sandbox
//
// Checks run agent-written code, so they run inside the OS sandbox with the
// caller's Spec. Toolchains need somewhere to write: the Go build cache
// (GOCACHE), the go command's work directory (GOTMPDIR, else TMPDIR), npm's
// cache, Cargo's target directory, Ruff's cache. In the default configuration
// these locations are writable (sandbox.extra_writable lists $TMPDIR,
// $GOCACHE and the user cache directories), but a stricter configuration, a
// read-only profile, or a cache that lives somewhere else leaves them
// read-only and every check fails with a sandbox denial.
//
// The gate applies one rule, "writable or redirect": for each tool location
// it computes where the tool would write in the command's environment and
// keeps it when the Spec already allows writing there (warm caches, short
// temp paths). Otherwise it points the tool's variable at a subdirectory of
// one gate-owned directory, <data dir>/gate, and adds that directory, and only
// that directory, to the Spec's writable roots for this run. Nothing outside
// it becomes writable, so the gate never widens what agent code can modify;
// in a read-only profile the command runs in workspace-write mode whose only
// writable root is the gate directory (the workspace stays read-only). A
// redirected temp directory is created per run and removed afterwards.
//
// Redirected variables: TMPDIR (TMP and TEMP on Windows) and GOTMPDIR to a
// per-run directory; GOCACHE; XDG_CACHE_HOME (on Linux and other XDG systems,
// or wherever it is set); npm_config_cache; CARGO_TARGET_DIR and
// RUFF_CACHE_DIR when the project-local target/ or .ruff_cache/ is not
// writable (per-root subdirectories, so two projects never share them).
//
// GOMODCACHE and CARGO_HOME are never redirected: they hold the downloaded
// dependencies a build needs, and an empty replacement would turn every
// build into a download. They stay where they are (normally read-only inside
// the sandbox); a check that needs a dependency that is not cached either
// downloads it, when Spec.Network allows and the cache is writable, or fails
// with a network or write denial that sandbox.Classify reports as a sandbox
// error rather than a check failure. For the same reason GOFLAGS=-modcacherw
// is not set: it only affects modules being extracted into a writable module
// cache, which the gate does not create. When the gate directory itself is
// protected (an unusual configuration that makes the agy-x data dir part of a
// writable root, so the sandbox marks it read-only), nothing is redirected
// and the tools' own denials surface as sandbox errors.

const (
	// staleRunDir is the age after which a per-run temp directory is a
	// leftover of a run that did not clean up (daemon killed mid-run).
	staleRunDir = 6 * time.Hour
	// staleRootCache is how long a per-root cache (Cargo target, Ruff) is
	// kept without being used.
	staleRootCache = 14 * 24 * time.Hour
)

// pruneGateDir removes stale per-run temp directories and per-root caches
// that no gate run has used for staleRootCache, so the gate directory does
// not grow without bound. The shared Go build cache trims itself.
func pruneGateDir(gateDir string, now time.Time) {
	prune := func(parent string, maxAge time.Duration) {
		ents, err := os.ReadDir(filepath.Join(gateDir, parent))
		if err != nil {
			return
		}
		for _, e := range ents {
			info, err := e.Info()
			if err != nil || !e.IsDir() {
				continue
			}
			if now.Sub(info.ModTime()) > maxAge {
				_ = os.RemoveAll(filepath.Join(gateDir, parent, e.Name()))
			}
		}
	}
	prune("tmp", staleRunDir)
	prune("cargo-target", staleRootCache)
	prune("ruff", staleRootCache)
}

// toolEnv is the sandbox spec and environment prepared for one gate run.
type toolEnv struct {
	spec       sandbox.Spec
	gateDir    string   // canonical gate directory ("" when none was needed)
	tmpDir     string   // per-run temp directory ("" when TMPDIR was writable)
	redirected []string // variables that were redirected, sorted
}

// cleanup removes the per-run temp directory.
func (t *toolEnv) cleanup() {
	if t.tmpDir != "" {
		_ = os.RemoveAll(t.tmpDir)
	}
}

// envList is an environment with case-insensitive keys on Windows.
type envList struct{ kv []string }

func (e *envList) index(key string) int {
	for i, kv := range e.kv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if k == key || (runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			return i
		}
	}
	return -1
}

func (e *envList) get(key string) string {
	if i := e.index(key); i >= 0 {
		_, v, _ := strings.Cut(e.kv[i], "=")
		return v
	}
	return ""
}

func (e *envList) set(key, value string) {
	if i := e.index(key); i >= 0 {
		e.kv[i] = key + "=" + value
		return
	}
	e.kv = append(e.kv, key+"="+value)
}

// writableIn reports whether spec lets a sandboxed command write p.
func writableIn(spec sandbox.Spec, p string) bool {
	switch spec.Mode {
	case config.SandboxFullAccess:
		return true
	case config.SandboxReadOnly:
		return false
	}
	if p == "" {
		return false
	}
	c := canonicalLoose(p)
	return withinAny(spec.WritableRoots, c) && !withinAny(spec.ReadOnly, c)
}

// redirect is one tool location the gate checks.
type redirect struct {
	vars    []string // variables to set (the first one is reported)
	current string   // where the tool writes now ("" = unknown, never redirected)
	target  string   // gate subdirectory used when current is not writable
	perRun  bool     // target is the per-run temp directory
}

// prepareToolEnv derives the spec and environment for one gate run: Cwd is
// root, Env is the caller's environment (Spec.Env, or os.Environ() when it is
// nil, which is what sandbox.Command would use) with tool locations redirected
// as described above.
func prepareToolEnv(spec sandbox.Spec, root string) (*toolEnv, error) {
	spec.Cwd = root
	spec.WritableRoots = append([]string(nil), spec.WritableRoots...)
	spec.ReadOnly = append([]string(nil), spec.ReadOnly...)
	base := spec.Env
	if base == nil {
		base = os.Environ()
	}
	env := &envList{kv: append([]string(nil), base...)}
	te := &toolEnv{}
	if spec.Mode == config.SandboxFullAccess {
		spec.Env = env.kv
		te.spec = spec
		return te, nil
	}
	l, err := paths.Resolve()
	if err != nil {
		return nil, fmt.Errorf("gate: data dir: %w", err)
	}
	gateDir := canonicalLoose(filepath.Join(l.Data, gateDirName))
	rootTag := textutil.ShortHash(root)

	var reds []redirect
	if runtime.GOOS == "windows" {
		cur := env.get("TMP")
		if cur == "" {
			cur = env.get("TEMP")
		}
		if cur == "" {
			cur = os.TempDir()
		}
		reds = append(reds, redirect{vars: []string{"TMP", "TEMP", "GOTMPDIR"}, current: cur, perRun: true})
	} else {
		cur := env.get("TMPDIR")
		if cur == "" {
			cur = "/tmp"
		}
		reds = append(reds, redirect{vars: []string{"TMPDIR", "GOTMPDIR"}, current: cur, perRun: true})
	}
	if g := env.get("GOTMPDIR"); g != "" {
		reds = append(reds, redirect{vars: []string{"GOTMPDIR"}, current: g, perRun: true})
	}
	if gc := env.get("GOCACHE"); gc != "off" {
		if gc == "" {
			if d, err := os.UserCacheDir(); err == nil {
				gc = filepath.Join(d, "go-build")
			}
		}
		reds = append(reds, redirect{vars: []string{"GOCACHE"}, current: gc, target: "go-build"})
	}
	xdg := env.get("XDG_CACHE_HOME")
	if xdg == "" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if h, err := os.UserHomeDir(); err == nil {
			xdg = filepath.Join(h, ".cache")
		}
	}
	if xdg != "" {
		reds = append(reds, redirect{vars: []string{"XDG_CACHE_HOME"}, current: xdg, target: "xdg-cache"})
	}
	npm := env.get("npm_config_cache")
	if npm == "" {
		npm = env.get("NPM_CONFIG_CACHE")
	}
	if npm == "" {
		if runtime.GOOS == "windows" {
			if d := env.get("LOCALAPPDATA"); d != "" {
				npm = filepath.Join(d, "npm-cache")
			}
		} else if h, err := os.UserHomeDir(); err == nil {
			npm = filepath.Join(h, ".npm")
		}
	}
	if npm != "" {
		reds = append(reds, redirect{vars: []string{"npm_config_cache"}, current: npm, target: "npm"})
	}
	cargo := env.get("CARGO_TARGET_DIR")
	if cargo == "" {
		cargo = filepath.Join(root, "target")
	}
	reds = append(reds, redirect{vars: []string{"CARGO_TARGET_DIR"}, current: cargo, target: filepath.Join("cargo-target", rootTag)})
	ruff := env.get("RUFF_CACHE_DIR")
	if ruff == "" {
		ruff = filepath.Join(root, ".ruff_cache")
	}
	reds = append(reds, redirect{vars: []string{"RUFF_CACHE_DIR"}, current: ruff, target: filepath.Join("ruff", rootTag)})

	var needed []redirect
	for _, r := range reds {
		if r.current != "" && !writableIn(spec, r.current) {
			needed = append(needed, r)
		}
	}
	if len(needed) == 0 {
		spec.Env = env.kv
		te.spec = spec
		return te, nil
	}
	// The gate directory only helps if the sandbox will let commands write it.
	if withinAny(spec.ReadOnly, gateDir) {
		spec.Env = env.kv
		te.spec = spec
		return te, nil
	}
	if err := os.MkdirAll(gateDir, 0o700); err != nil {
		return nil, fmt.Errorf("gate: create %s: %w", gateDir, err)
	}
	pruneGateDir(gateDir, time.Now())
	if spec.Mode == config.SandboxReadOnly {
		// Keep the workspace read-only: the gate directory is the only
		// writable root, and nothing under it is agy-x policy or state.
		spec.Mode = config.SandboxWorkspaceWrite
		spec.WritableRoots = nil
		spec.ReadOnly = nil
	}
	spec.WritableRoots = append(spec.WritableRoots, gateDir)
	te.gateDir = gateDir
	seen := map[string]bool{}
	for _, r := range needed {
		target := filepath.Join(gateDir, r.target)
		if r.perRun {
			if te.tmpDir == "" {
				tmpParent := filepath.Join(gateDir, "tmp")
				if err := os.MkdirAll(tmpParent, 0o700); err != nil {
					return nil, fmt.Errorf("gate: create %s: %w", tmpParent, err)
				}
				d, err := os.MkdirTemp(tmpParent, "run-")
				if err != nil {
					return nil, fmt.Errorf("gate: create temp dir: %w", err)
				}
				te.tmpDir = d
			}
			target = te.tmpDir
		} else {
			if err := os.MkdirAll(target, 0o700); err != nil {
				te.cleanup()
				return nil, fmt.Errorf("gate: create %s: %w", target, err)
			}
			// Mark the cache as used so pruneGateDir keeps it.
			now := time.Now()
			_ = os.Chtimes(target, now, now)
		}
		for _, v := range r.vars {
			env.set(v, target)
		}
		if !seen[r.vars[0]] {
			seen[r.vars[0]] = true
			te.redirected = append(te.redirected, r.vars[0])
		}
	}
	sort.Strings(te.redirected)
	spec.Env = env.kv
	te.spec = spec
	return te, nil
}
