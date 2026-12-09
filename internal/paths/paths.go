// Package paths resolves every filesystem location agy-x uses. The hook
// client, the MCP server and the daemon must agree on these paths, so they are
// derived only from the environment and the OS, never from process state.
package paths

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	// EnvDataDir overrides every other data-dir source (tests, CI, power users).
	EnvDataDir = "AGYX_DATA_DIR"
	// EnvPluginData is set by Antigravity for hooks and (via mcp_config env) MCP servers.
	EnvPluginData = "PLUGIN_DATA"
	// EnvPluginRoot is set by Antigravity to the plugin directory.
	EnvPluginRoot = "PLUGIN_ROOT"
	// WorkspaceDirName is the per-workspace state directory.
	WorkspaceDirName = ".agy-x"
	// ConfigFileName is the workspace policy file.
	ConfigFileName = "agy-x.toml"

	// maxUnixSocketPath is the conservative sun_path limit (macOS: 104 incl. NUL).
	maxUnixSocketPath = 100
)

// DataDir returns (and creates with 0700) the daemon state directory.
func DataDir() (string, error) {
	dir, err := DataDirPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("paths: create data dir %s: %w", dir, err)
	}
	return dir, nil
}

// DataDirPath resolves the data directory like DataDir without creating it
// (doctor inspects an installation without changing it).
func DataDirPath() (string, error) {
	dir := firstNonEmpty(os.Getenv(EnvDataDir), os.Getenv(EnvPluginData))
	if dir == "" {
		def, err := defaultDataDir()
		if err != nil {
			return "", err
		}
		dir = def
	}
	dir, err := filepath.Abs(expandHome(dir))
	if err != nil {
		return "", fmt.Errorf("paths: data dir: %w", err)
	}
	return dir, nil
}

func defaultDataDir() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "agy-x"), nil
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "agy-x"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "AppData", "Local", "agy-x"), nil
	default:
		if d := os.Getenv("XDG_STATE_HOME"); d != "" {
			return filepath.Join(d, "agy-x"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "state", "agy-x"), nil
	}
}

// Layout is the resolved set of daemon paths for one data directory.
type Layout struct {
	Data      string // root data dir
	Run       string // runtime dir (socket, pid)
	Logs      string // log files
	State     string // small atomic state files readable without the daemon
	DB        string // SQLite database
	Lock      string // single-instance lock
	Socket    string // unix socket path (unix only)
	Pipe      string // named pipe (windows only)
	PIDFile   string
	DaemonLog string
}

// Resolve computes and creates the layout for the current environment.
func Resolve() (*Layout, error) {
	data, err := DataDir()
	if err != nil {
		return nil, err
	}
	return ResolveIn(data)
}

// ResolveIn computes and creates the layout rooted at data.
func ResolveIn(data string) (*Layout, error) {
	l := Plan(data)
	for _, d := range []string{l.Run, l.Logs, l.State} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("paths: create %s: %w", d, err)
		}
	}
	if runtime.GOOS != "windows" && filepath.Dir(l.Socket) != l.Run {
		dir := filepath.Dir(l.Socket)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("paths: create socket dir: %w", err)
		}
		if err := ensurePrivateDir(dir); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// Planned resolves the data directory and plans its layout without creating
// anything (for code that only needs the path names).
func Planned() (*Layout, error) {
	data, err := DataDirPath()
	if err != nil {
		return nil, err
	}
	return Plan(data), nil
}

// Plan computes the layout under data exactly as ResolveIn does, without
// creating anything.
func Plan(data string) *Layout {
	l := &Layout{
		Data:  data,
		Run:   filepath.Join(data, "run"),
		Logs:  filepath.Join(data, "logs"),
		State: filepath.Join(data, "state"),
		DB:    filepath.Join(data, "agy-x.db"),
	}
	l.Lock = filepath.Join(l.Run, "daemon.lock")
	l.PIDFile = filepath.Join(l.Run, "daemon.pid")
	l.DaemonLog = filepath.Join(l.Logs, "daemon.log")
	tag := shortHash(data + "|" + currentUser())
	if runtime.GOOS == "windows" {
		l.Pipe = `\\.\pipe\agy-x-` + tag
	} else {
		sock := filepath.Join(l.Run, "agy-x.sock")
		if len(sock) > maxUnixSocketPath {
			sock = filepath.Join(os.TempDir(), "agy-x-"+shortHash(currentUser())[:8], tag+".sock")
		}
		l.Socket = sock
	}
	return l
}

func (l *Layout) Endpoint() string {
	if runtime.GOOS == "windows" {
		return l.Pipe
	}
	return l.Socket
}

// VerifyEndpointDir checks that a Unix fallback socket directory outside
// l.Run (when present) is a real directory owned by the current user with
// private permissions, preventing socket hijacking in shared temp directories
// before a client dials it. Missing fallback directories are allowed (Spawn
// creates and checks them via ResolveIn).
func (l *Layout) VerifyEndpointDir() error {
	if l == nil || runtime.GOOS == "windows" || l.Socket == "" {
		return nil
	}
	dir := filepath.Dir(l.Socket)
	if dir == l.Run {
		return nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return ensurePrivateDir(dir)
}

// ensurePrivateDir refuses to use a shared temp directory owned by someone else
// or readable by others (prevents socket hijacking via a pre-created dir).
func ensurePrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("paths: %s is not a real directory", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("paths: %s has unsafe permissions: %w", dir, err)
		}
	}
	return checkOwner(dir, fi)
}

// WorkspaceState returns <root>/.agy-x, creating it.
func WorkspaceState(root string) (string, error) {
	d := filepath.Join(root, WorkspaceDirName)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", fmt.Errorf("paths: workspace state: %w", err)
	}
	return d, nil
}

var (
	exePluginRootOnce sync.Once
	exePluginRoot     string
)

// PluginRoot returns the plugin root directory: $PLUGIN_ROOT, else the
// directory above the running executable's bin/ folder, else "".
func PluginRoot() string {
	if r := os.Getenv(EnvPluginRoot); r != "" {
		return r
	}
	exePluginRootOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		exe, _ = filepath.EvalSymlinks(exe)
		dir := filepath.Dir(exe)
		if filepath.Base(dir) == "bin" {
			root := filepath.Dir(dir)
			if _, err := os.Stat(filepath.Join(root, ".antigravity-plugin", "plugin.json")); err == nil {
				exePluginRoot = root
			}
		}
	})
	return exePluginRoot
}

// Executable returns the absolute, symlink-resolved path of the running binary.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Abs(exe)
}

// ExpandHome expands a leading "~" to the user's home directory.
func ExpandHome(p string) string { return expandHome(p) }

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// ExpandVars expands ~, $VAR and ${VAR} (with a few well-known synthetic vars
// such as $TMPDIR, $GOCACHE and $GOMODCACHE that may be unset in the env).
func ExpandVars(p string) string {
	p = os.Expand(p, func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		switch k {
		case "TMPDIR":
			return os.TempDir()
		case "HOME":
			h, _ := os.UserHomeDir()
			return h
		case "GOCACHE":
			if d, err := os.UserCacheDir(); err == nil {
				return filepath.Join(d, "go-build")
			}
		case "GOMODCACHE", "GOPATH":
			h, _ := os.UserHomeDir()
			if k == "GOPATH" {
				return filepath.Join(h, "go")
			}
			return filepath.Join(h, "go", "pkg", "mod")
		case "XDG_CACHE_HOME":
			if d, err := os.UserCacheDir(); err == nil {
				return d
			}
		}
		return ""
	})
	return expandHome(p)
}

// CanonicalDir returns the absolute, symlink-resolved form of an existing path.
func CanonicalDir(p string) (string, error) {
	abs, err := filepath.Abs(expandHome(p))
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(r), nil
}

// ErrNoWorkspace is returned when no workspace root can be determined.
var ErrNoWorkspace = errors.New("paths: no workspace root")

// WorkspaceRoot picks the workspace that contains cwd from the hook's
// workspacePaths (longest match wins), else the first workspace, else the git
// toplevel of cwd, else cwd itself.
func WorkspaceRoot(workspaces []string, cwd string) (string, error) {
	best := ""
	first := ""
	ccwd := cleanAbs(cwd)
	for _, raw := range workspaces {
		trimmed := strings.TrimPrefix(raw, "file://")
		var w string
		if trimmed == cwd && ccwd != "" {
			w = ccwd
		} else {
			w = cleanAbs(trimmed)
		}
		if w == "" {
			continue
		}
		if first == "" {
			first = w
		}
		if ccwd != "" && IsWithin(w, ccwd) && len(w) > len(best) {
			best = w
		}
	}
	if best != "" {
		return best, nil
	}
	if first != "" {
		return first, nil
	}
	if ccwd != "" {
		if top := findUp(ccwd, ".git"); top != "" {
			return top, nil
		}
		return ccwd, nil
	}
	return "", ErrNoWorkspace
}

func findUp(dir, marker string) string {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, marker)); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

func cleanAbs(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(expandHome(p))
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	return filepath.Clean(abs)
}

// IsWithin reports whether target is root or inside root (both cleaned,
// absolute). Comparison is case-insensitive on Windows and macOS default FS
// is handled by callers that canonicalize via EvalSymlinks.
func IsWithin(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
		target = strings.ToLower(target)
	}
	if root == target {
		return true
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
