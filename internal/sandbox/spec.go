package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
)

// Spec is the resolved sandbox policy for one command.
type Spec struct {
	Mode          string   // config.SandboxReadOnly | SandboxWorkspaceWrite | SandboxFullAccess
	Workspace     string   // canonical workspace root (identity for reports)
	Cwd           string   // working directory of the command
	WritableRoots []string // absolute, symlink-resolved: workspace (or worktree) + writable_roots + extra_writable
	ReadOnly      []string // protected subpaths inside writable roots (deny_write resolved per root)
	DenyRead      []string // absolute, existing paths only
	Network       bool
	Env           []string // nil = os.Environ()
	Timeout       time.Duration
}

var (
	// ErrUnavailable means the platform sandbox cannot run commands here.
	ErrUnavailable = errors.New("sandbox: OS sandbox unavailable")
	// ErrNestedSandbox means the current process already runs inside a host
	// OS sandbox that prevents agy-x from applying its own.
	ErrNestedSandbox = errors.New("sandbox: a host OS sandbox is already active and agy-x cannot layer its own sandbox inside it")
)

// mandatoryReadOnly are paths (relative to every project root) that protect
// agy-x's own policy and state. They are enforced even when they do not exist
// yet so a sandboxed command can never create a workspace config, a shadow
// repository or a worktree binding that changes how later commands run.
var mandatoryReadOnly = []string{paths.ConfigFileName, paths.WorkspaceDirName}

// gitWorktreeReadOnly are files inside a linked worktree's private git dir
// that steer git outside the sandbox: config.worktree can set hooks or
// core.fsmonitor (extensions.worktreeConfig), and commondir/gitdir redirect
// which repository a later, unsandboxed git (the user's, an IDE's) uses in
// the worktree. The worktree's own .git link file is protected likewise.
var gitWorktreeReadOnly = []string{"config.worktree", "commondir", "gitdir"}

// SpecFor derives the spec for a workspace from config + profile name
// ("" = cfg.Profile). worktree != "" replaces the workspace as primary root.
func SpecFor(cfg *config.Config, profile, workspace, worktree, cwd string) (Spec, error) {
	if cfg == nil {
		return Spec{}, errors.New("sandbox: nil config")
	}
	prof, err := lookupProfile(cfg, profile)
	if err != nil {
		return Spec{}, err
	}
	switch prof.Sandbox {
	case config.SandboxReadOnly, config.SandboxWorkspaceWrite, config.SandboxFullAccess:
	default:
		return Spec{}, fmt.Errorf("sandbox: profile %q has invalid sandbox mode %q", profile, prof.Sandbox)
	}
	if strings.TrimSpace(workspace) == "" {
		return Spec{}, errors.New("sandbox: workspace is required")
	}
	ws, err := canonicalExisting(workspace)
	if err != nil {
		return Spec{}, fmt.Errorf("sandbox: workspace: %w", err)
	}
	primary := ws
	isWorktree := strings.TrimSpace(worktree) != ""
	if isWorktree {
		wt, err := canonicalExisting(worktree)
		if err != nil {
			return Spec{}, fmt.Errorf("sandbox: worktree: %w", err)
		}
		primary = wt
	}

	spec := Spec{
		Mode:      prof.Sandbox,
		Workspace: ws,
		Network:   prof.Network,
		Timeout:   cfg.Sandbox.CommandTimeout.Duration,
	}
	if spec.Timeout < 0 {
		spec.Timeout = 0
	}

	switch {
	case cwd == "":
		spec.Cwd = primary
	case filepath.IsAbs(paths.ExpandHome(cwd)):
		spec.Cwd = canonicalLoose(paths.ExpandHome(cwd))
	default:
		spec.Cwd = canonicalLoose(filepath.Join(primary, cwd))
	}

	if prof.Sandbox != config.SandboxReadOnly {
		var gitRoots []string
		if isWorktree {
			gitRoots = worktreeGitRoots(primary)
		}
		projectRoots := []string{primary}
		for _, raw := range cfg.Sandbox.WritableRoots {
			p, ok, err := resolveConfigPath(raw, primary)
			if err != nil {
				return Spec{}, err
			}
			if ok {
				projectRoots = append(projectRoots, p)
			}
		}
		roots := append([]string{}, projectRoots...)
		roots = append(roots, gitRoots...)
		for _, raw := range cfg.Sandbox.ExtraWritable {
			p, ok, err := resolveConfigPath(raw, "")
			if err != nil {
				return Spec{}, err
			}
			if ok {
				roots = append(roots, p)
			}
		}
		spec.WritableRoots = normalizeRoots(roots)
		spec.ReadOnly = readOnlyFor(cfg.Sandbox.DenyWrite, spec.WritableRoots, projectRoots, gitRoots, ws, isWorktree)
	}

	for _, raw := range cfg.Sandbox.DenyRead {
		p := strings.TrimSpace(paths.ExpandVars(strings.TrimSpace(raw)))
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		c, err := canonicalExisting(p)
		if err != nil {
			continue
		}
		spec.DenyRead = appendUnique(spec.DenyRead, c)
	}
	sort.Strings(spec.DenyRead)
	return spec, nil
}

func lookupProfile(cfg *config.Config, name string) (config.Profile, error) {
	if name != "" {
		p, ok := cfg.Profiles[name]
		if !ok {
			return config.Profile{}, fmt.Errorf("sandbox: unknown profile %q", name)
		}
		return p, nil
	}
	_, p := cfg.ActiveProfile("")
	if p.Sandbox == "" {
		return config.Profile{}, fmt.Errorf("sandbox: no usable default profile (profile = %q)", cfg.Profile)
	}
	return p, nil
}

// resolveConfigPath expands a configured path. Relative paths are resolved
// against base (or dropped when base is empty). Paths that expand to nothing
// are dropped; a path resolving to the filesystem root is an error because it
// would disable the sandbox.
func resolveConfigPath(raw, base string) (string, bool, error) {
	p := strings.TrimSpace(paths.ExpandVars(strings.TrimSpace(raw)))
	if p == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(p) {
		if base == "" {
			return "", false, nil
		}
		p = filepath.Join(base, p)
	}
	c := canonicalLoose(p)
	if isFilesystemRoot(c) {
		return "", false, fmt.Errorf("sandbox: writable path %q resolves to the filesystem root", raw)
	}
	return c, true, nil
}

func isFilesystemRoot(p string) bool {
	p = filepath.Clean(p)
	return filepath.Dir(p) == p
}

// canonicalExisting returns the absolute, symlink-resolved form of an existing path.
func canonicalExisting(p string) (string, error) {
	abs, err := filepath.Abs(paths.ExpandHome(p))
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(r), nil
}

// canonicalLoose resolves symlinks in the deepest existing ancestor of p and
// re-appends the missing tail, so /tmp/new/dir becomes /private/tmp/new/dir
// on macOS even before it exists.
func canonicalLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	abs = filepath.Clean(abs)
	var tail []string
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{r}, reverse(tail)...)
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func reverse(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}

// within reports whether p is root or beneath it. Comparison folds case on
// macOS and Windows, whose default filesystems are case-insensitive.
func within(root, p string) bool {
	if root == "" || p == "" {
		return false
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		root = strings.ToLower(root)
		p = strings.ToLower(p)
	}
	return paths.IsWithin(root, p)
}

func withinAny(roots []string, p string) bool {
	for _, r := range roots {
		if within(r, p) {
			return true
		}
	}
	return false
}

// normalizeRoots drops empty entries and exact duplicates, preserving order
// (the primary root stays first).
func normalizeRoots(in []string) []string {
	var out []string
	for _, r := range in {
		if r != "" {
			out = appendUnique(out, r)
		}
	}
	return out
}

func appendUnique(s []string, v string) []string {
	for _, e := range s {
		if e == v {
			return s
		}
	}
	return append(s, v)
}

// readOnlyFor resolves deny_write per root plus agy-x's mandatory protections.
func readOnlyFor(denyWrite, writable, projectRoots, gitRoots []string, workspace string, worktree bool) []string {
	var out []string
	add := func(p string, mandatory bool) {
		if !withinAny(writable, p) {
			return
		}
		if !mandatory {
			// Enforce a missing entry only when its parent exists: protecting
			// .git/hooks before .git exists would break `git init`.
			if _, err := os.Lstat(p); err != nil {
				if _, err := os.Lstat(filepath.Dir(p)); err != nil {
					return
				}
			}
		}
		out = appendUnique(out, p)
	}
	internal := map[string]bool{}
	for _, g := range gitRoots {
		internal[g] = true
	}
	for _, raw := range denyWrite {
		e := strings.TrimSpace(paths.ExpandVars(strings.TrimSpace(raw)))
		if e == "" {
			continue
		}
		if filepath.IsAbs(e) {
			add(canonicalLoose(e), false)
			continue
		}
		for _, root := range writable {
			if internal[root] {
				continue
			}
			add(canonicalLoose(filepath.Join(root, e)), false)
		}
	}
	for _, root := range appendUnique(append([]string{}, projectRoots...), workspace) {
		for _, rel := range mandatoryReadOnly {
			p := canonicalLoose(filepath.Join(root, rel))
			if rootInside(writable, p) {
				// A writable root (e.g. a bound worktree) lives inside this
				// directory; protect only the state that steers agy-x.
				for _, sub := range []string{"shadow", paths.ConfigFileName} {
					add(filepath.Join(p, sub), true)
				}
				continue
			}
			add(p, true)
		}
	}
	if worktree {
		// projectRoots[0] is the worktree: its .git file says where git
		// looks, so it stays read-only whether or not its git dir was
		// accepted. gitRoots[0], when there is one, is that git dir.
		add(filepath.Join(projectRoots[0], ".git"), true)
		if len(gitRoots) > 0 {
			for _, rel := range gitWorktreeReadOnly {
				add(filepath.Join(gitRoots[0], rel), true)
			}
		}
		// Whatever a git root turns out to be, its hooks and config never
		// become writable.
		for _, g := range gitRoots {
			for _, rel := range []string{"hooks", "config"} {
				add(filepath.Join(g, rel), true)
			}
		}
	}
	for _, p := range agyxStatePaths() {
		add(p, true)
	}
	sort.Strings(out)
	return out
}

// rootInside reports whether some writable root lies strictly inside p.
func rootInside(roots []string, p string) bool {
	for _, r := range roots {
		if within(p, r) && !within(r, p) {
			return true
		}
	}
	return false
}

// agyxStatePaths are agy-x's global state locations (data dir, global config
// files, IPC socket directory). They are protected whenever a writable root
// happens to contain them.
func agyxStatePaths() []string {
	var out []string
	if l, err := paths.Planned(); err == nil {
		out = append(out, canonicalLoose(l.Data))
		if l.Socket != "" {
			out = append(out, canonicalLoose(filepath.Dir(l.Socket)))
		}
	}
	for _, g := range config.GlobalPaths() {
		out = append(out, canonicalLoose(g))
	}
	return out
}

// agyxSocketDirs are the daemon's runtime directory and socket location; the
// sandbox must never reach the control plane that grants approvals.
func agyxSocketDirs() []string {
	l, err := paths.Planned()
	if err != nil {
		return nil
	}
	out := []string{canonicalLoose(l.Run)}
	if l.Socket != "" {
		out = appendUnique(out, canonicalLoose(filepath.Dir(l.Socket)))
	}
	return out
}

// ensureWorkspaceStateDirs creates missing agy-x workspace state directories
// (<root>/.agy-x) and a linked worktree's config.worktree listed in
// spec.ReadOnly whose parent is a writable root. Backends that protect only
// existing paths (bind mounts, ACEs) can then protect them. agy-x creates the
// same directory for its own state, and an empty config.worktree sets
// nothing, so git reads it as no file at all.
func ensureWorkspaceStateDirs(spec Spec) {
	if spec.Mode == config.SandboxReadOnly {
		return
	}
	for _, ro := range spec.ReadOnly {
		base := filepath.Base(ro)
		if base != paths.WorkspaceDirName && base != "config.worktree" {
			continue
		}
		parent := filepath.Dir(ro)
		isRoot := false
		for _, r := range spec.WritableRoots {
			if r == parent {
				isRoot = true
				break
			}
		}
		if !isRoot {
			continue
		}
		if _, err := os.Lstat(ro); err == nil {
			continue
		}
		if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
			continue
		}
		if base == paths.WorkspaceDirName {
			_ = os.Mkdir(ro, 0o755)
		} else if f, err := os.OpenFile(ro, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
			_ = f.Close()
		}
	}
}

// worktreeGitRoots returns the git metadata a linked worktree needs to
// commit: its private git dir and the common objects/refs/logs directories.
// Hooks and config of the common directory are never included.
//
// A sandboxed command in the main checkout can write that checkout's .git:
// it can replace .git/worktrees/<name> with a link, or rewrite its
// commondir, and the git dir is one of the worktree's writable roots. So the
// git dir is accepted only when its own gitdir file points back at this
// worktree, the git dir is a real directory (not a link) in a directory
// named worktrees, as git makes them, the common dir only when it is the
// git dir's grandparent and a real git dir (HEAD, objects), and the shared
// directories only when they are real directories there. (The main checkout
// can write its own .git, and so forge a gitdir file there: the name and
// link checks keep the main .git itself from being taken for a worktree's
// git dir, and readOnlyFor protects hooks and config in every git root.)
// Otherwise there are no git roots, and the worktree cannot commit from the
// sandbox.
func worktreeGitRoots(wt string) []string {
	dotGit := filepath.Join(wt, ".git")
	gitdir, ok := readGitPointer(dotGit, "gitdir:", wt)
	if !ok {
		return nil
	}
	parent, err := canonicalExisting(filepath.Dir(filepath.Clean(gitdir)))
	if err != nil || filepath.Base(parent) != "worktrees" {
		return nil
	}
	gd := filepath.Join(parent, filepath.Base(filepath.Clean(gitdir)))
	if fi, err := os.Lstat(gd); err != nil || !fi.IsDir() {
		return nil
	}
	back, ok := readGitPointer(filepath.Join(gd, "gitdir"), "", gd)
	if !ok {
		return nil
	}
	if b, err := canonicalExisting(back); err != nil || !samePath(b, dotGit) {
		return nil
	}
	out := []string{gd}
	cd, ok := readGitPointer(filepath.Join(gd, "commondir"), "", gd)
	if !ok {
		return out
	}
	common, err := canonicalExisting(cd)
	if err != nil || !samePath(common, filepath.Dir(parent)) {
		return out
	}
	if fi, err := os.Lstat(filepath.Join(common, "HEAD")); err != nil || !fi.Mode().IsRegular() {
		return out
	}
	if fi, err := os.Lstat(filepath.Join(common, "objects")); err != nil || !fi.IsDir() {
		return out
	}
	// A bare repository has no logs until something writes a reflog, and a
	// commit from the worktree does (it has a work tree): make it, so the
	// sandboxed commit can.
	_ = os.Mkdir(filepath.Join(common, "logs"), 0o755)
	for _, sub := range []string{"objects", "refs", "logs"} {
		p := filepath.Join(common, sub)
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

// readGitPointer reads a one-line git pointer file (prefix "gitdir:" for a
// worktree's .git, "" for gitdir and commondir) and returns the path it
// names, relative paths taken from base.
func readGitPointer(file, prefix, base string) (string, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(b))
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	p := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if p == "" {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return p, true
}

// samePath reports whether a and b are the same path, folding case where
// within does.
func samePath(a, b string) bool { return within(a, b) && within(b, a) }

// pinTargets returns the existing directories strictly between a writable
// root and each ReadOnly path. Backends forbid renaming or deleting them so a
// protected subpath cannot be detached by moving its parent.
func pinTargets(spec Spec) []string {
	var out []string
	for _, ro := range spec.ReadOnly {
		root := ""
		for _, r := range spec.WritableRoots {
			if within(r, ro) && len(r) > len(root) {
				root = r
			}
		}
		if root == "" {
			continue
		}
		for a := filepath.Dir(ro); within(root, a) && !within(a, root); a = filepath.Dir(a) {
			if fi, err := os.Lstat(a); err == nil && fi.IsDir() {
				out = appendUnique(out, a)
			}
			if filepath.Dir(a) == a {
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func (s Spec) validate() error {
	switch s.Mode {
	case config.SandboxReadOnly, config.SandboxWorkspaceWrite, config.SandboxFullAccess:
	default:
		return fmt.Errorf("sandbox: invalid mode %q", s.Mode)
	}
	for _, group := range [][]string{s.WritableRoots, s.ReadOnly, s.DenyRead} {
		for _, p := range group {
			if !filepath.IsAbs(p) {
				return fmt.Errorf("sandbox: path %q is not absolute", p)
			}
			if strings.ContainsRune(p, 0) {
				return fmt.Errorf("sandbox: path %q contains NUL", p)
			}
			if isFilesystemRoot(p) && s.Mode != config.SandboxFullAccess {
				for _, w := range s.WritableRoots {
					if w == p {
						return fmt.Errorf("sandbox: the filesystem root cannot be a writable root")
					}
				}
			}
		}
	}
	return nil
}

// cwdOrPrimary returns the working directory for the command.
func (s Spec) cwdOrPrimary() string {
	if s.Cwd != "" {
		return s.Cwd
	}
	if len(s.WritableRoots) > 0 {
		return s.WritableRoots[0]
	}
	return s.Workspace
}
