package vcs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
)

const (
	shadowLayoutVersion = "1"
	layoutMarker        = "agyx-layout"
	identityName        = "agy-x"
	identityEmail       = "agy-x@localhost"

	defaultPruneGrace      = time.Hour
	defaultMaxCaptureFiles = 20000
	defaultMaxCaptureBytes = 1 << 30
)

// Shadow is the per-workspace shadow repository at <ws>/.agy-x/shadow
// (GIT_DIR=shadow/git, GIT_INDEX_FILE=shadow/index, GIT_WORK_TREE=<ws>).
// It never touches the user's .git (except adding ".agy-x/" to
// .git/info/exclude) and has no alternates, so snapshots are lossless.
//
// A Shadow is safe for concurrent use. Checkpoint, Rewind, Prune and Diff
// against the work tree are serialised across goroutines and processes;
// CaptureFiles, Get and List run without the lock.
type Shadow struct {
	git      *Git
	ws       string // canonical workspace root
	dir      string // <ws>/.agy-x/shadow
	gitDir   string
	index    string
	objects  string
	captures string
	pruneGen string
	lockPath string
	noHooks  string
	sem      chan struct{}
	env      []string
	cfg      []string
	symlinks bool

	now             func() time.Time
	pruneGrace      time.Duration
	maxCaptureFiles int
	maxCaptureBytes int64

	// cache holds the latest checkpoint's metadata and tree blob OIDs (pointer
	// so Shadow values remain copyable by tests). Used to skip git cat-file on
	// identical-tree turns and redundant capture journaling for blobs already
	// reachable from the checkpoint a PreToolUse write attaches to.
	cache *treeCache
}

type treeCache struct {
	mu       sync.RWMutex
	pruneGen string
	commit   string
	oids     map[string]bool
	cp       *Checkpoint
}

// OpenShadow opens (creating on first use) the shadow repository of
// workspace and makes sure the user's repository, if any, ignores .agy-x/.
func OpenShadow(ctx context.Context, g *Git, workspace string) (*Shadow, error) {
	if g == nil {
		return nil, ErrGitNotFound
	}
	if err := g.requireVersion(ctx, 2, 20, "shadow checkpoints"); err != nil {
		return nil, err
	}
	ws, err := paths.CanonicalDir(workspace)
	if err != nil {
		return nil, fmt.Errorf("vcs: workspace %s: %w", workspace, err)
	}
	if st, err := os.Stat(ws); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("vcs: workspace %s is not a directory", workspace)
	}
	state := filepath.Join(ws, paths.WorkspaceDirName)
	dir := filepath.Join(state, "shadow")
	for _, d := range []string{state, dir} {
		if err := ensureRealDir(d); err != nil {
			return nil, err
		}
	}
	s := &Shadow{
		git:             g,
		ws:              ws,
		dir:             dir,
		gitDir:          filepath.Join(dir, "git"),
		index:           filepath.Join(dir, "index"),
		captures:        filepath.Join(dir, "captures"),
		pruneGen:        filepath.Join(dir, "prune-gen"),
		lockPath:        filepath.Join(dir, "lock"),
		now:             time.Now,
		pruneGrace:      defaultPruneGrace,
		maxCaptureFiles: defaultMaxCaptureFiles,
		maxCaptureBytes: defaultMaxCaptureBytes,
		cache:           &treeCache{},
	}
	s.objects = filepath.Join(s.gitDir, "objects")
	s.noHooks = filepath.Join(s.gitDir, "agyx-no-hooks")
	s.sem = semaphoreFor(s.gitDir)
	s.env = []string{
		"GIT_DIR=" + s.gitDir,
		"GIT_WORK_TREE=" + s.ws,
		"GIT_INDEX_FILE=" + s.index,
		"GIT_AUTHOR_NAME=" + identityName,
		"GIT_AUTHOR_EMAIL=" + identityEmail,
		"GIT_COMMITTER_NAME=" + identityName,
		"GIT_COMMITTER_EMAIL=" + identityEmail,
	}

	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ensureRealDir(s.gitDir); err != nil {
		return nil, err
	}
	if !s.layoutCurrent() {
		if err := s.initialize(ctx); err != nil {
			return nil, err
		}
	} else {
		s.symlinks = s.readSymlinkSetting()
	}
	s.cfg = s.configArgs()
	if err := os.MkdirAll(s.captures, 0o755); err != nil {
		return nil, fmt.Errorf("vcs: shadow captures dir: %w", err)
	}
	common, err := g.CommonGitDir(ctx, s.ws)
	if err != nil {
		return nil, fmt.Errorf("vcs: locate user repository: %w", err)
	}
	if common != "" && !paths.IsWithin(s.dir, common) {
		if err := EnsureExcluded(common, paths.WorkspaceDirName+"/"); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Workspace returns the canonical workspace root.
func (s *Shadow) Workspace() string { return s.ws }

// ensureRealDir creates d (one level) or verifies it is a real directory; a
// symlink is refused so a hostile checkout cannot redirect shadow writes.
func ensureRealDir(d string) error {
	fi, err := os.Lstat(d)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(d, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("vcs: create %s: %w", d, err)
		}
		fi, err = os.Lstat(d)
	}
	if err != nil {
		return fmt.Errorf("vcs: %s: %w", d, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a real directory", ErrUnsafeLayout, d)
	}
	return nil
}

func (s *Shadow) layoutCurrent() bool {
	b, err := os.ReadFile(filepath.Join(s.gitDir, layoutMarker))
	if err != nil || strings.TrimSpace(string(b)) != shadowLayoutVersion {
		return false
	}
	_, err = os.Stat(filepath.Join(s.gitDir, "HEAD"))
	return err == nil
}

func (s *Shadow) readSymlinkSetting() bool {
	b, err := os.ReadFile(filepath.Join(s.gitDir, layoutMarker+".symlinks"))
	if err != nil {
		return !isWindows
	}
	return strings.TrimSpace(string(b)) == "true"
}

// configArgs are passed to every shadow invocation so the behaviour does not
// depend on the user's global configuration.
func (s *Shadow) configArgs() []string {
	kv := []string{
		"core.hooksPath=" + s.noHooks,
		"core.fsmonitor=false",
		"core.autocrlf=false",
		"core.safecrlf=false",
		"core.quotepath=false",
		"core.splitIndex=false",
		"core.untrackedCache=false",
		"core.sparseCheckout=false",
		"core.symlinks=" + fmt.Sprint(s.symlinks),
		"core.logAllRefUpdates=false",
		"gc.auto=0",
		"gc.autoDetach=false",
		"maintenance.auto=false",
		"commit.gpgSign=false",
		"advice.addEmbeddedRepo=false",
		"advice.addIgnoredFile=false",
		"diff.external=",
		"diff.noprefix=false",
		"user.name=" + identityName,
		"user.email=" + identityEmail,
	}
	if isWindows {
		kv = append(kv, "core.longpaths=true")
	}
	args := make([]string, 0, 2*len(kv))
	for _, x := range kv {
		args = append(args, "-c", x)
	}
	return args
}

func (s *Shadow) initialize(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(s.gitDir, "HEAD")); err != nil {
		v, err := s.git.version(ctx)
		if err != nil {
			return err
		}
		args := []string{"init", "--bare", "--quiet", "--template="}
		if v.atLeast(2, 29) {
			args = append(args, "--object-format=sha1")
		}
		args = append(args, s.gitDir)
		if _, err := s.git.Run(ctx, s.dir, args...); err != nil {
			return fmt.Errorf("vcs: init shadow: %w", err)
		}
	}
	if err := ensureRealDir(s.gitDir); err != nil {
		return err
	}
	s.symlinks = probeSymlinks(s.dir)
	if err := s.appendConfig(ctx); err != nil {
		return err
	}
	for _, d := range []string{filepath.Join(s.gitDir, "info"), s.noHooks, s.objects, filepath.Join(s.gitDir, "refs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("vcs: shadow layout: %w", err)
		}
	}
	files := map[string]string{
		filepath.Join(s.gitDir, "info", "exclude"): "# agy-x shadow repository\n/" + paths.WorkspaceDirName + "/\n.git\n",
		// $GIT_DIR/info/attributes outranks every .gitattributes: store the
		// exact bytes on disk, never run filters or eol conversion.
		filepath.Join(s.gitDir, "info", "attributes"):     "* -text -eol -filter -ident -working-tree-encoding\n",
		filepath.Join(s.gitDir, layoutMarker+".symlinks"): fmt.Sprintln(s.symlinks),
	}
	for p, content := range files {
		if err := writeSmallFileAtomic(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return writeSmallFileAtomic(filepath.Join(s.gitDir, layoutMarker), []byte(shadowLayoutVersion+"\n"), 0o644)
}

const configMarker = "# agy-x shadow settings v1"

// appendConfig adds the shadow settings to the config written by git init
// in one write (later values override init's, e.g. core.bare) and checks
// that git parses the result.
func (s *Shadow) appendConfig(ctx context.Context) error {
	cfgFile := filepath.Join(s.gitDir, "config")
	data, err := os.ReadFile(cfgFile)
	if err != nil {
		return fmt.Errorf("vcs: read shadow config: %w", err)
	}
	if !strings.Contains(string(data), configMarker) {
		var b strings.Builder
		b.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteString(configMarker + "\n")
		sections := []struct {
			name string
			kv   [][2]string
		}{
			{"core", [][2]string{
				{"bare", "false"}, {"autocrlf", "false"}, {"safecrlf", "false"},
				{"symlinks", fmt.Sprint(s.symlinks)}, {"quotepath", "false"}, {"fsmonitor", "false"},
				{"untrackedCache", "false"}, {"splitIndex", "false"}, {"hooksPath", s.noHooks},
				{"logAllRefUpdates", "false"},
			}},
			{"gc", [][2]string{{"auto", "0"}, {"autoDetach", "false"}}},
			{"maintenance", [][2]string{{"auto", "false"}}},
			{"commit", [][2]string{{"gpgSign", "false"}}},
			{"user", [][2]string{{"name", identityName}, {"email", identityEmail}}},
		}
		if isWindows {
			sections[0].kv = append(sections[0].kv, [2]string{"longpaths", "true"})
		}
		for _, sec := range sections {
			b.WriteString("[" + sec.name + "]\n")
			for _, kv := range sec.kv {
				b.WriteString("\t" + kv[0] + " = " + quoteConfigValue(kv[1]) + "\n")
			}
		}
		if err := writeSmallFileAtomic(cfgFile, []byte(b.String()), 0o644); err != nil {
			return err
		}
	}
	out, err := s.git.Run(ctx, s.dir, "config", "--file", cfgFile, "--get", "core.hooksPath")
	if err != nil {
		return fmt.Errorf("vcs: verify shadow config: %w", err)
	}
	if got := strings.TrimRight(string(out), "\r\n"); got != s.noHooks {
		return fmt.Errorf("vcs: shadow config round trip: core.hooksPath = %q", got)
	}
	return nil
}

// quoteConfigValue renders v as a double-quoted git config value.
func quoteConfigValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}

// probeSymlinks reports whether this process can create symlinks in dir.
func probeSymlinks(dir string) bool {
	if !isWindows {
		return true
	}
	p := filepath.Join(dir, fmt.Sprintf(".agyx-symlink-probe-%d", time.Now().UnixNano()))
	if err := os.Symlink("probe-target", p); err != nil {
		return false
	}
	_ = os.Remove(p)
	return true
}

// lock serialises shadow mutations within this process (channel semaphore)
// and across processes (file lock on shadow/lock).
func (s *Shadow) lock(ctx context.Context) (func(), error) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("vcs: waiting for shadow lock: %w", ctx.Err())
	}
	fl, err := acquireFileLock(ctx, s.lockPath)
	if err != nil {
		<-s.sem
		return nil, err
	}
	return func() {
		fl.release()
		<-s.sem
	}, nil
}

func (s *Shadow) args(args []string) []string {
	out := make([]string, 0, len(s.cfg)+len(args))
	out = append(out, s.cfg...)
	return append(out, args...)
}

// run runs git against the shadow repository with cwd = workspace root.
func (s *Shadow) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return s.git.RunEnv(ctx, s.ws, s.env, stdin, s.args(args)...)
}

// runEnv is run with extra environment entries (after the shadow ones).
func (s *Shadow) runEnv(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	full := append(append([]string{}, s.env...), env...)
	return s.git.RunEnv(ctx, s.ws, full, stdin, s.args(args)...)
}

// runStderr runs git and also returns stderr on success (for warnings).
func (s *Shadow) runStderr(ctx context.Context, args ...string) (string, error) {
	return s.git.exec(ctx, s.ws, s.env, nil, io.Discard, s.args(args))
}

func (s *Shadow) stream(ctx context.Context, args []string, fn func(r *bufio.Reader) error) error {
	return s.git.stream(ctx, s.ws, s.env, s.args(args), fn)
}

func (s *Shadow) startPipe(ctx context.Context, args []string, withStdin bool) (*pipeProc, error) {
	return s.git.startPipe(ctx, s.ws, s.env, s.args(args), withStdin)
}

// Size returns the bytes used by the shadow directory.
func (s *Shadow) Size() (int64, error) {
	var total int64
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			total += fi.Size()
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("vcs: shadow size: %w", err)
	}
	return total, nil
}

// writeSmallFileAtomic writes data to p through a temp file + fsync + rename.
func writeSmallFileAtomic(p string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(p)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(p)+"-*")
	if err != nil {
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: write %s: %w", p, err)
	}
	return nil
}
