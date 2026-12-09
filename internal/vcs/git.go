package vcs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EnvGit names an explicit git executable; it takes precedence over $PATH.
const EnvGit = "AGYX_GIT"

// Sentinel errors. Callers match them with errors.Is.
var (
	ErrGitNotFound        = errors.New("vcs: git executable not found")
	ErrGitTooOld          = errors.New("vcs: git version too old")
	ErrNotRepository      = errors.New("vcs: not a git repository")
	ErrNoCommits          = errors.New("vcs: repository has no commits")
	ErrNoMergeBase        = errors.New("vcs: no merge base")
	ErrCheckpointNotFound = errors.New("vcs: checkpoint not found")
	ErrNotCheckpoint      = errors.New("vcs: commit is not an agy-x checkpoint")
	ErrOutsideWorkspace   = errors.New("vcs: path outside the workspace")
	ErrUnsafeLayout       = errors.New("vcs: unsafe shadow layout")
	ErrCaptureLimit       = errors.New("vcs: capture limit exceeded")
)

// Git runs the system git binary with a sanitised environment.
type Git struct {
	Bin string   // resolved git executable
	Env []string // base env; GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE etc. from the parent env are always stripped
}

// GitError describes a failed git invocation.
type GitError struct {
	Args     []string
	Stderr   string
	ExitCode int   // -1 when the process did not exit normally
	Err      error // underlying exec or context error
}

func (e *GitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("git %s: exit %d: %s", summarizeArgs(e.Args), e.ExitCode, firstLines(msg, 6))
}

func (e *GitError) Unwrap() error { return e.Err }

// summarizeArgs drops the leading "-c key=value" pairs for readability.
func summarizeArgs(args []string) string {
	i := 0
	for i+1 < len(args) && args[i] == "-c" {
		i += 2
	}
	s := strings.Join(args[i:], " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = append(lines[:n], "…")
	}
	return strings.Join(lines, "\n")
}

// FindGit resolves the git executable ($AGYX_GIT, then $PATH) and returns a
// Git whose Env is the sanitised current environment.
func FindGit() (*Git, error) {
	bin := os.Getenv(EnvGit)
	if bin == "" {
		p, err := exec.LookPath("git")
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrGitNotFound, err)
		}
		bin = resolveXcodeShim(p)
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitNotFound, err)
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrGitNotFound, abs)
	}
	return &Git{Bin: abs, Env: SanitizeEnv(os.Environ())}, nil
}

// resolveXcodeShim maps macOS's /usr/bin/git, an xcrun trampoline that adds
// tens of milliseconds to every invocation, to the git binary of the selected
// developer directory (the one the trampoline would run). Other paths and
// platforms are returned unchanged.
func resolveXcodeShim(bin string) string {
	if runtime.GOOS != "darwin" || bin != "/usr/bin/git" {
		return bin
	}
	var dirs []string
	if d := os.Getenv("DEVELOPER_DIR"); d != "" {
		dirs = append(dirs, d, filepath.Join(d, "Contents", "Developer"))
	}
	if d, err := os.Readlink("/var/db/xcode_select_link"); err == nil {
		dirs = append(dirs, d)
	}
	dirs = append(dirs, "/Library/Developer/CommandLineTools")
	for _, d := range dirs {
		p := filepath.Join(d, "usr", "bin", "git")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return bin
}

// Variables that redirect git away from the repository or configuration we
// intend to operate on. They are removed from every environment we pass on.
var strippedEnv = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_INDEX_VERSION":                true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_COMMON_DIR":                   true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
	"GIT_DEFAULT_HASH":                 true,
	"GIT_SHALLOW_FILE":                 true,
	"GIT_GRAFT_FILE":                   true,
	"GIT_REPLACE_REF_BASE":             true,
	"GIT_NO_REPLACE_OBJECTS":           true,
	"GIT_ATTR_SOURCE":                  true,
	"GIT_LITERAL_PATHSPECS":            true,
	"GIT_GLOB_PATHSPECS":               true,
	"GIT_NOGLOB_PATHSPECS":             true,
	"GIT_ICASE_PATHSPECS":              true,
	"GIT_QUARANTINE_PATH":              true,
	"GIT_EXEC_PATH":                    true,
	"GIT_OPTIONAL_LOCKS":               true,
	"GIT_TERMINAL_PROMPT":              true,
}

// SanitizeEnv returns env without the variables that would redirect git
// (GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE, GIT_OBJECT_DIRECTORY, GIT_CONFIG*,
// pathspec and replace-object switches, ...).
func SanitizeEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		name := k
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(k)
		}
		if strippedEnv[name] || strings.HasPrefix(name, "GIT_CONFIG") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// fixedEnv is appended after the base environment so it always wins. The
// GIT_CONFIG_* entries (git >= 2.31; older git ignores them) take precedence
// over every config file: a repository's core.fsmonitor names a command
// that git would otherwise run on nearly every status, diff or add agy-x
// performs in the user's repository.
var fixedEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_PAGER=cat",
	"GIT_EDITOR=:",
	"GIT_ADVICE=0",
	"LC_ALL=C",
	"GIT_CONFIG_COUNT=1",
	"GIT_CONFIG_KEY_0=core.fsmonitor",
	"GIT_CONFIG_VALUE_0=false",
}

func (g *Git) environ(extra []string) []string {
	base := g.Env
	if base == nil {
		base = os.Environ()
	}
	out := SanitizeEnv(base)
	out = append(out, fixedEnv...)
	return append(out, extra...)
}

// Run runs git in dir (cwd; "" = current directory) and returns stdout.
// A failure is returned as *GitError.
func (g *Git) Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return g.RunEnv(ctx, dir, nil, nil, args...)
}

// RunEnv is Run with extra environment entries (appended after the
// sanitised base, so they win; they are not stripped) and an optional stdin.
// stdout is returned even when the command fails.
func (g *Git) RunEnv(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	_, err := g.exec(ctx, dir, env, stdin, &stdout, args)
	return stdout.Bytes(), err
}

const maxStderr = 64 << 10

func (g *Git) command(ctx context.Context, dir string, env []string, args []string) (*exec.Cmd, error) {
	if g == nil || g.Bin == "" {
		return nil, ErrGitNotFound
	}
	cmd := exec.CommandContext(ctx, g.Bin, args...)
	cmd.Dir = dir
	cmd.Env = g.environ(env)
	cmd.WaitDelay = 5 * time.Second
	configureCmd(cmd)
	return cmd, nil
}

// exec runs git and returns its (capped) stderr.
func (g *Git) exec(ctx context.Context, dir string, env []string, stdin io.Reader, stdout io.Writer, args []string) (string, error) {
	cmd, err := g.command(ctx, dir, env, args)
	if err != nil {
		return "", err
	}
	stderr := &cappedBuffer{max: maxStderr}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return stderr.String(), g.wrapErr(ctx, args, stderr.String(), err)
	}
	return stderr.String(), nil
}

func (g *Git) wrapErr(ctx context.Context, args []string, stderr string, err error) *GitError {
	ge := &GitError{Args: append([]string(nil), args...), Stderr: stderr, ExitCode: -1, Err: err}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ge.ExitCode = ee.ExitCode()
	}
	if cerr := ctx.Err(); cerr != nil {
		ge.Err = errors.Join(cerr, err)
	}
	return ge
}

// pipeProc is a running git process whose stdout is read incrementally.
type pipeProc struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *cappedBuffer
	args   []string
	ctx    context.Context
	g      *Git
}

func (g *Git) startPipe(ctx context.Context, dir string, env []string, args []string, withStdin bool) (*pipeProc, error) {
	cctx, cancel := context.WithCancel(ctx)
	cmd, err := g.command(cctx, dir, env, args)
	if err != nil {
		cancel()
		return nil, err
	}
	p := &pipeProc{cmd: cmd, cancel: cancel, stderr: &cappedBuffer{max: maxStderr}, args: args, ctx: ctx, g: g}
	cmd.Stderr = p.stderr
	if withStdin {
		if p.stdin, err = cmd.StdinPipe(); err != nil {
			cancel()
			return nil, err
		}
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, g.wrapErr(ctx, args, "", err)
	}
	p.stdout = bufio.NewReaderSize(out, 64<<10)
	return p, nil
}

// finish drains stdout and waits for a clean exit.
func (p *pipeProc) finish() error {
	defer p.cancel()
	if _, err := io.Copy(io.Discard, p.stdout); err != nil {
		_ = p.cmd.Wait()
		return p.g.wrapErr(p.ctx, p.args, p.stderr.String(), err)
	}
	if err := p.cmd.Wait(); err != nil {
		return p.g.wrapErr(p.ctx, p.args, p.stderr.String(), err)
	}
	return nil
}

// abort kills the process and reaps it.
func (p *pipeProc) abort() {
	p.cancel()
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	_ = p.cmd.Wait()
}

// errStopStream lets a stream callback end reading early without an error.
var errStopStream = errors.New("vcs: stop stream")

// stream runs git and hands stdout to fn as it is produced.
func (g *Git) stream(ctx context.Context, dir string, env []string, args []string, fn func(r *bufio.Reader) error) error {
	p, err := g.startPipe(ctx, dir, env, args, false)
	if err != nil {
		return err
	}
	if err := fn(p.stdout); err != nil {
		p.abort()
		if errors.Is(err, errStopStream) {
			return nil
		}
		return err
	}
	return p.finish()
}

// readNulToken reads one NUL-terminated token; io.EOF at a clean end.
func readNulToken(r *bufio.Reader) (string, error) {
	b, err := r.ReadBytes(0)
	if err != nil {
		if err == io.EOF && len(b) == 0 {
			return "", io.EOF
		}
		if err == io.EOF {
			return "", fmt.Errorf("vcs: truncated git output")
		}
		return "", err
	}
	return string(b[:len(b)-1]), nil
}

// splitNul splits NUL-terminated records, ignoring a trailing empty piece.
func splitNul(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	parts := strings.Split(string(b), "\x00")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// Version returns the git version number, e.g. "2.54.0" or "2.45.1.windows.1".
func (g *Git) Version(ctx context.Context) (string, error) {
	out, err := g.Run(ctx, "", "--version")
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(out))
	s = strings.TrimPrefix(s, "git version ")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", fmt.Errorf("vcs: unexpected git --version output %q", string(out))
	}
	return fields[0], nil
}

type gitVersion [3]int

func parseVersion(s string) (gitVersion, error) {
	var v gitVersion
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return v, fmt.Errorf("vcs: unparseable git version %q", s)
	}
	for i := 0; i < 3 && i < len(parts); i++ {
		digits := parts[i]
		for j, r := range digits {
			if r < '0' || r > '9' {
				digits = digits[:j]
				break
			}
		}
		if digits == "" {
			if i < 2 {
				return v, fmt.Errorf("vcs: unparseable git version %q", s)
			}
			break
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			return v, fmt.Errorf("vcs: unparseable git version %q", s)
		}
		v[i] = n
	}
	return v, nil
}

func (v gitVersion) atLeast(major, minor int) bool {
	return v[0] > major || (v[0] == major && v[1] >= minor)
}

func (v gitVersion) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

var versionCache sync.Map // Bin -> gitVersion

func (g *Git) version(ctx context.Context) (gitVersion, error) {
	if g == nil || g.Bin == "" {
		return gitVersion{}, ErrGitNotFound
	}
	if v, ok := versionCache.Load(g.Bin); ok {
		return v.(gitVersion), nil
	}
	s, err := g.Version(ctx)
	if err != nil {
		return gitVersion{}, err
	}
	v, err := parseVersion(s)
	if err != nil {
		return gitVersion{}, err
	}
	versionCache.Store(g.Bin, v)
	return v, nil
}

func (g *Git) requireVersion(ctx context.Context, major, minor int, feature string) error {
	v, err := g.version(ctx)
	if err != nil {
		return err
	}
	if !v.atLeast(major, minor) {
		return fmt.Errorf("%w: %s needs git >= %d.%d, found %s", ErrGitTooOld, feature, major, minor, v)
	}
	return nil
}

func isExit(err error, code int) bool {
	var ge *GitError
	return errors.As(err, &ge) && ge.ExitCode == code
}

func notRepoErr(err error) bool {
	var ge *GitError
	if !errors.As(err, &ge) || ge.ExitCode != 128 {
		return false
	}
	s := strings.ToLower(ge.Stderr)
	return strings.Contains(s, "not a git repository") || strings.Contains(s, "dubious ownership")
}
