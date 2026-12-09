package codeintel

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
)

// serverSpec is everything needed to launch one language server for one
// (language, root) pair. It is derived only from configuration and the
// daemon's own environment, never from repository content.
type serverSpec struct {
	language      string // config key, e.g. "go"
	cfg           config.LSPServer
	exe           string // absolute executable path
	args          []string
	env           []string
	root          string // absolute server root (cwd, rootUri)
	initOptions   map[string]any
	configSection string // workspace/configuration section answered with initOptions
	expectStatus  bool   // the server reports experimental/serverStatus (rust-analyzer)
}

// ErrNoServer is returned when no language server is configured for a file.
var ErrNoServer = errors.New("codeintel: no language server configured for this file type")

// envAllow lists the variables a language server inherits from the daemon.
// Everything else (tokens, cloud credentials, agy-x internals) is dropped.
var envAllow = []string{
	// POSIX basics
	"HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ",
	"TMPDIR", "TMP", "TEMP", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
	"XDG_STATE_HOME", "XDG_RUNTIME_DIR", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	// Go toolchain (gopls runs `go list`)
	"GOROOT", "GOPATH", "GOBIN", "GOCACHE", "GOMODCACHE", "GOENV", "GOFLAGS", "GOPROXY",
	"GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GONOSUMCHECK", "GOSUMDB", "GOINSECURE",
	"GOTOOLCHAIN", "GOWORK", "GOOS", "GOARCH", "CGO_ENABLED", "GOEXPERIMENT",
	"GOPACKAGESDRIVER", "CC", "CXX",
	// Rust toolchain
	"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN", "RUST_SRC_PATH", "CARGO_TARGET_DIR",
	// Node / Python
	"NODE_EXTRA_CA_CERTS", "VIRTUAL_ENV", "CONDA_PREFIX", "PYTHONPATH", "PYENV_ROOT", "PYENV_VERSION",
	// Windows system
	"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "USERPROFILE", "APPDATA",
	"LOCALAPPDATA", "ProgramData", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432",
	"CommonProgramFiles", "CommonProgramFiles(x86)", "HOMEDRIVE", "HOMEPATH", "USERNAME",
	"USERDOMAIN", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS", "PUBLIC", "ALLUSERSPROFILE",
}

// sanitizedEnv builds the minimal environment for a server: the allowlist
// above plus a PATH reduced to absolute directories outside every excluded
// tree (the workspace and the server root), so neither the server nor the
// tools it runs (go, node, cargo) can be picked up from repository content.
func sanitizedEnv(environ []string, windows bool, exclude ...string) []string {
	allow := make(map[string]bool, len(envAllow))
	for _, k := range envAllow {
		allow[envKey(k, windows)] = true
	}
	var out []string
	var pathVal string
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		nk := envKey(k, windows)
		if nk == envKey("PATH", windows) {
			pathVal = v
			continue
		}
		if allow[nk] {
			out = append(out, k+"="+v)
		}
	}
	out = append(out, "PATH="+strings.Join(sanitizePath(pathVal, windows, exclude...), pathListSep(windows)))
	// gopls (and the go command it runs) would otherwise spawn a detached
	// telemetry uploader that outlives the server's process group.
	out = append(out, "GOTELEMETRY=off")
	sort.Strings(out)
	return out
}

func envKey(k string, windows bool) string {
	if windows {
		return strings.ToUpper(k)
	}
	return k
}

func pathListSep(windows bool) string {
	if windows {
		return ";"
	}
	return ":"
}

// sanitizePath keeps absolute, de-duplicated PATH entries that are not inside
// any excluded directory.
func sanitizePath(val string, windows bool, exclude ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range strings.Split(val, pathListSep(windows)) {
		d = strings.Trim(strings.TrimSpace(d), `"`)
		if d == "" || !isAbsFor(d, windows) {
			continue
		}
		key := d
		if windows {
			key = strings.ToLower(d)
		}
		if seen[key] {
			continue
		}
		inside := false
		for _, ex := range exclude {
			if ex != "" && withinAny(ex, d) {
				inside = true
				break
			}
		}
		if inside {
			continue
		}
		seen[key] = true
		out = append(out, d)
	}
	return out
}

func isAbsFor(p string, windows bool) bool {
	if windows {
		return (len(p) >= 3 && isASCIILetter(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')) ||
			strings.HasPrefix(p, `\\`)
	}
	return strings.HasPrefix(p, "/")
}

// withinAny reports whether target is inside root, comparing both the
// lexical and the symlink-resolved spellings.
func withinAny(root, target string) bool {
	if paths.IsWithin(root, target) {
		return true
	}
	rr, err1 := filepath.EvalSymlinks(root)
	rt, err2 := filepath.EvalSymlinks(target)
	if err1 != nil {
		rr = root
	}
	if err2 != nil {
		rt = target
	}
	return paths.IsWithin(rr, rt)
}

// resolveCommand turns the configured command name into an absolute
// executable path. Absolute paths (after ~ expansion) are used as configured;
// bare names are looked up in the sanitized PATH; relative paths with a
// directory component are refused because they would resolve inside the
// repository.
func resolveCommand(name string, pathEnv []string, windows bool, exclude ...string) (string, error) {
	name = paths.ExpandHome(strings.TrimSpace(name))
	if name == "" {
		return "", errors.New("codeintel: empty language server command")
	}
	if isAbsFor(name, windows) {
		if err := checkExecutable(name, windows); err != nil {
			return "", err
		}
		return filepath.Clean(name), nil
	}
	if strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("codeintel: language server command %q must be a bare name or an absolute path", name)
	}
	exts := []string{""}
	if windows {
		exts = windowsExts(name)
	}
	for _, dir := range pathEnv {
		for _, ext := range exts {
			cand := filepath.Join(dir, name+ext)
			if checkExecutable(cand, windows) != nil {
				continue
			}
			resolved := cand
			if r, err := filepath.EvalSymlinks(cand); err == nil {
				resolved = r
			}
			skip := false
			for _, ex := range exclude {
				if ex != "" && withinAny(ex, resolved) {
					skip = true
					break
				}
			}
			if !skip {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("codeintel: language server %q not found in PATH: %w", name, fs.ErrNotExist)
}

func windowsExts(name string) []string {
	pathext := os.Getenv("PATHEXT")
	if pathext == "" {
		pathext = ".COM;.EXE;.BAT;.CMD"
	}
	var exts []string
	for _, e := range strings.Split(strings.ToLower(pathext), ";") {
		if e = strings.TrimSpace(e); e != "" {
			exts = append(exts, e)
		}
	}
	lower := strings.ToLower(name)
	for _, e := range exts {
		if strings.HasSuffix(lower, e) {
			return []string{""}
		}
	}
	return exts
}

func checkExecutable(p string, windows bool) error {
	fi, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("codeintel: language server %q: %w", p, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("codeintel: language server %q is a directory", p)
	}
	if !windows && fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("codeintel: language server %q is not executable", p)
	}
	return nil
}

// serverFlavor identifies well-known servers by executable name so that
// safety defaults can be applied.
func serverFlavor(exe string) string {
	b := exe
	if i := strings.LastIndexAny(b, `/\`); i >= 0 {
		b = b[i+1:]
	}
	b = strings.ToLower(b)
	for _, ext := range []string{".exe", ".cmd", ".bat", ".mjs", ".js"} {
		b = strings.TrimSuffix(b, ext)
	}
	switch {
	case b == "rust-analyzer":
		return "rust-analyzer"
	case b == "typescript-language-server" || b == "cli" && strings.Contains(strings.ReplaceAll(exe, `\`, "/"), "typescript-language-server/"):
		return "typescript-language-server"
	case b == "gopls":
		return "gopls"
	case strings.HasSuffix(b, "pyright-langserver"):
		return "pyright"
	}
	return ""
}

// hardenedInitOptions returns the safety defaults for a server flavor, merged
// under the configured init options (configured keys win). The defaults stop
// servers from executing repository code outside the sandbox:
//
//   - rust-analyzer: no build scripts (build.rs), no proc-macro expansion and
//     no `cargo check` on save (which runs build scripts).
//   - typescript-language-server: tsserver is pinned to the installation
//     next to the server instead of the workspace's node_modules/typescript
//     (and runs without the separate syntax server, see below).
func hardenedInitOptions(flavor, exe string, configured map[string]any, exclude ...string) (map[string]any, string, error) {
	var defaults map[string]any
	section := ""
	switch flavor {
	case "rust-analyzer":
		section = "rust-analyzer"
		defaults = map[string]any{
			"cargo":       map[string]any{"buildScripts": map[string]any{"enable": false}},
			"procMacro":   map[string]any{"enable": false},
			"checkOnSave": false,
		}
	case "gopls":
		section = "gopls"
	case "pyright":
		section = ""
	case "typescript-language-server":
		// One semantic tsserver answers everything: with the default
		// syntax server, requests made while the project loads get
		// syntax-only answers (an imported name "defined" at its import).
		tsserver := map[string]any{"useSyntaxServer": "never"}
		if !hasPath(configured, "tsserver", "path") {
			ts, err := bundledTSServer(exe, exclude...)
			if err != nil {
				return nil, "", err
			}
			tsserver["path"] = ts
		}
		defaults = map[string]any{"tsserver": tsserver}
	}
	return mergeOptions(defaults, configured), section, nil
}

func hasPath(m map[string]any, keys ...string) bool {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		if cur, ok = mm[k]; !ok {
			return false
		}
	}
	return cur != nil
}

// mergeOptions deep-merges over onto base (over wins) into a fresh map.
func mergeOptions(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	for k, v := range base {
		out[k] = cloneValue(v)
	}
	for k, v := range over {
		if bm, ok := out[k].(map[string]any); ok {
			if om, ok := v.(map[string]any); ok {
				out[k] = mergeOptions(bm, om)
				continue
			}
		}
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return mergeOptions(nil, t)
	case []any:
		c := make([]any, len(t))
		for i, e := range t {
			c[i] = cloneValue(e)
		}
		return c
	default:
		return v
	}
}

// bundledTSServer finds the tsserver.js that ships with (or next to) a
// typescript-language-server installation by Node's module resolution from
// the server's real location, outside the excluded trees.
func bundledTSServer(exe string, exclude ...string) (string, error) {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		real = exe
	}
	for dir := filepath.Dir(real); ; {
		cands := []string{
			filepath.Join(dir, "node_modules", "typescript", "lib", "tsserver.js"),
			filepath.Join(dir, "node_modules", "typescript-language-server", "node_modules", "typescript", "lib", "tsserver.js"),
		}
		if filepath.Base(dir) == "node_modules" {
			cands = append(cands, filepath.Join(dir, "typescript", "lib", "tsserver.js"))
		}
		for _, c := range cands {
			if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() {
				ok := true
				for _, ex := range exclude {
					if ex != "" && withinAny(ex, c) {
						ok = false
					}
				}
				if ok {
					return c, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("codeintel: cannot locate the TypeScript installation bundled with %s; "+
		"set codeintel.servers.<name>.init_options.tsserver.path to a trusted tsserver.js "+
		"(the workspace copy is never used because it would run repository code outside the sandbox)", exe)
}

// buildSpec resolves the launch specification for one server.
func buildSpec(language string, cfg config.LSPServer, root, ws string) (*serverSpec, error) {
	if len(cfg.Command) == 0 {
		return nil, fmt.Errorf("codeintel: language server %q has no command", language)
	}
	windows := runtime.GOOS == "windows"
	env := sanitizedEnv(os.Environ(), windows, ws, root)
	var pathList []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && envKey(k, windows) == envKey("PATH", windows) {
			if v != "" {
				pathList = strings.Split(v, pathListSep(windows))
			}
		}
	}
	exe, err := resolveCommand(cfg.Command[0], pathList, windows, ws, root)
	if err != nil {
		return nil, err
	}
	flavor := serverFlavor(exe)
	opts, section, err := hardenedInitOptions(flavor, exe, cfg.InitOptions, ws, root)
	if err != nil {
		return nil, err
	}
	return &serverSpec{
		language:      language,
		cfg:           cfg,
		exe:           exe,
		args:          append([]string(nil), cfg.Command[1:]...),
		env:           env,
		root:          root,
		initOptions:   opts,
		configSection: section,
		expectStatus:  flavor == "rust-analyzer",
	}, nil
}

// configValue answers one workspace/configuration item from the init
// options: the dotted section is looked up in the options; the server's own
// section (e.g. "gopls", "rust-analyzer") maps to the whole options object.
func (s *serverSpec) configValue(section string) any {
	if section == "" {
		if len(s.initOptions) == 0 {
			return nil
		}
		return s.initOptions
	}
	if s.configSection != "" && section == s.configSection {
		if len(s.initOptions) == 0 {
			return nil
		}
		return s.initOptions
	}
	var cur any = s.initOptions
	for _, k := range strings.Split(section, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		if cur, ok = m[k]; !ok {
			return nil
		}
	}
	return cur
}
