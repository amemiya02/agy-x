package patcher

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/amemiya02/agy-x/internal/paths"
)

const isWindows = runtime.GOOS == "windows"

// wroot is one writable root in configured and canonical form.
type wroot struct {
	orig   string // absolute, cleaned, as configured
	canon  string // symlink-resolved (deepest existing ancestor + remainder)
	exists bool
}

type denyPattern struct {
	pat  string // slash form, lower-cased
	orig string // slash form, original case
	abs  bool
	src  string // as configured
}

// denyIdentity is an existing protected file or directory, matched by file
// identity so that spellings the file system treats as equal (Unicode
// normalisation on macOS, case folding, the Kelvin sign) cannot evade it.
type denyIdentity struct {
	fi   fs.FileInfo
	what string
}

// env is the validated, canonicalised form of Options.
type env struct {
	root, rootCanon string
	base            string
	roots           []wroot
	deny            []denyPattern
	denyIDs         []denyIdentity
	max             int64
}

func newEnv(opts Options) (*env, error) {
	if strings.TrimSpace(opts.Root) == "" {
		return nil, errors.New("patcher: Options.Root is required")
	}
	if strings.IndexByte(opts.Root, 0) >= 0 || strings.IndexByte(opts.Cwd, 0) >= 0 {
		return nil, errors.New("patcher: Options paths must not contain NUL bytes")
	}
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, fmt.Errorf("patcher: root: %w", err)
	}
	e := &env{root: filepath.Clean(root)}
	if e.rootCanon, err = filepath.EvalSymlinks(e.root); err != nil {
		return nil, fmt.Errorf("patcher: root %s: %w", e.root, err)
	}
	if fi, err := os.Stat(e.rootCanon); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("patcher: root %s is not a directory", e.root)
	}
	switch {
	case opts.Cwd == "":
		e.base = e.root
	case filepath.IsAbs(opts.Cwd):
		e.base = filepath.Clean(opts.Cwd)
	default:
		e.base = filepath.Join(e.root, opts.Cwd)
	}
	wr := opts.WritableRoots
	if len(wr) == 0 {
		wr = []string{e.root}
	}
	for _, w := range wr {
		if strings.IndexByte(w, 0) >= 0 {
			return nil, errors.New("patcher: writable root contains a NUL byte")
		}
		if !filepath.IsAbs(w) {
			return nil, fmt.Errorf("patcher: writable root %q must be absolute", w)
		}
		w = filepath.Clean(w)
		canon, exists, err := canonicalize(w)
		if err != nil {
			return nil, fmt.Errorf("patcher: writable root %s: %w", w, err)
		}
		e.roots = append(e.roots, wroot{orig: w, canon: canon, exists: exists})
	}
	switch {
	case opts.MaxFileBytes < 0:
		return nil, errors.New("patcher: MaxFileBytes must not be negative")
	case opts.MaxFileBytes == 0:
		e.max = DefaultMaxFileBytes
	default:
		e.max = opts.MaxFileBytes
	}
	for _, d := range opts.DenyWrite {
		pats, err := compileDeny(d)
		if err != nil {
			return nil, err
		}
		e.deny = append(e.deny, pats...)
	}
	e.collectDenyIdentities()
	return e, nil
}

// collectDenyIdentities records the identity of every existing path named by
// a literal DenyWrite pattern (or "<literal>/**") and of each root's .git.
func (e *env) collectDenyIdentities() {
	bases := []string{e.rootCanon}
	for _, w := range e.roots {
		if w.exists {
			bases = append(bases, w.canon)
		}
	}
	add := func(p, what string) {
		if fi, err := os.Stat(p); err == nil {
			e.denyIDs = append(e.denyIDs, denyIdentity{fi: fi, what: what})
		}
	}
	for _, b := range bases {
		add(filepath.Join(b, ".git"), "git internals")
	}
	for _, d := range e.deny {
		lit := strings.TrimSuffix(d.orig, "/**")
		if lit == "" || strings.ContainsAny(lit, `*?[]{}\`) {
			continue
		}
		what := fmt.Sprintf("the deny_write rule %q", d.src)
		if d.abs {
			add(filepath.FromSlash(lit), what)
			continue
		}
		for _, b := range bases {
			add(filepath.Join(b, filepath.FromSlash(lit)), what)
		}
	}
}

// denyByIdentity checks the existing ancestors-or-self of t (below its
// writable root) against the protected identities.
func (e *env) denyByIdentity(t *target) *Problem {
	if len(e.denyIDs) == 0 {
		return nil
	}
	p := t.real
	for within(t.root, p) && p != t.root {
		if fi, err := os.Stat(p); err == nil {
			for _, d := range e.denyIDs {
				if os.SameFile(fi, d.fi) {
					return problem(t.raw, ErrDenied, "%s is protected by %s", t.real, d.what)
				}
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return nil
}

// canonicalize resolves symlinks in the deepest existing ancestor of p and
// joins the remainder.
func canonicalize(p string) (canon string, exists bool, err error) {
	cur := p
	var rest []string
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false, fmt.Errorf("no existing ancestor")
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
	real, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", false, err
	}
	for i := len(rest) - 1; i >= 0; i-- {
		real = filepath.Join(real, rest[i])
	}
	return real, len(rest) == 0, nil
}

func compileDeny(raw string) ([]denyPattern, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	s = paths.ExpandHome(s)
	var out []denyPattern
	add := func(p string, abs bool) error {
		lp := strings.ToLower(p)
		if !doublestar.ValidatePattern(lp) || !doublestar.ValidatePattern(p) {
			return fmt.Errorf("patcher: invalid DenyWrite pattern %q", raw)
		}
		out = append(out, denyPattern{pat: lp, orig: p, abs: abs, src: raw})
		return nil
	}
	if filepath.IsAbs(s) {
		s = filepath.ToSlash(filepath.Clean(s))
		if err := add(s, true); err != nil {
			return nil, err
		}
		// Also match the symlink-resolved spelling of the literal prefix
		// (e.g. /var → /private/var on macOS).
		base, rest := doublestar.SplitPattern(s)
		if canon, _, err := canonicalize(filepath.FromSlash(base)); err == nil {
			cs := filepath.ToSlash(canon)
			if rest != "" {
				cs = strings.TrimSuffix(cs, "/") + "/" + rest
			}
			if !strings.EqualFold(cs, s) {
				if err := add(cs, true); err != nil {
					return nil, err
				}
			}
		}
		return out, nil
	}
	s = filepath.ToSlash(s)
	for strings.HasPrefix(s, "./") {
		s = s[2:]
	}
	s = strings.TrimSuffix(s, "/")
	if s == "" || s == "." {
		return nil, fmt.Errorf("patcher: DenyWrite pattern %q would deny the whole root", raw)
	}
	if err := add(s, false); err != nil {
		return nil, err
	}
	return out, nil
}

// matchDeny reports whether pat matches p or one of its ancestors.
func matchDeny(pat, p string) bool {
	for p != "" {
		if doublestar.MatchUnvalidated(pat, p) {
			return true
		}
		i := strings.LastIndexByte(p, '/')
		if i <= 0 {
			return false
		}
		p = p[:i]
	}
	return false
}

// within reports whether target is root or below it. On Windows, where
// paths.IsWithin compares case-insensitively, the canonical spellings must
// also agree exactly so that a differently-cased directory on a
// case-sensitive volume is not mistaken for the root.
func within(root, target string) bool {
	if !paths.IsWithin(root, target) {
		return false
	}
	if !isWindows {
		return true
	}
	r, t := filepath.Clean(root), filepath.Clean(target)
	vr, vt := filepath.VolumeName(r), filepath.VolumeName(t)
	if !strings.EqualFold(vr, vt) {
		return false
	}
	return strings.HasPrefix(t[len(vt):], r[len(vr):])
}

// target is a resolved, boundary-checked path.
type target struct {
	raw     string
	lexical string // cleaned absolute path as written
	real    string // symlink-resolved absolute path
	root    string // canonical writable root containing real
	dirs    []string
	name    string
	fi      fs.FileInfo // Lstat of the existing file (nil if missing)
}

func (t *target) exists() bool { return t.fi != nil }

func problem(path string, kind error, format string, args ...any) *Problem {
	return &Problem{Path: path, Reason: fmt.Sprintf(format, args...), err: kind}
}

// resolve resolves raw (as written in the patch) and enforces every
// boundary rule. The result never designates a symlink, directory or
// special file.
func (e *env) resolve(raw string) (*target, *Problem) {
	if err := checkRawPath(raw, isWindows); err != nil {
		return nil, problem(raw, ErrDenied, "invalid path: %v", err)
	}
	p := raw
	if isWindows {
		p = filepath.FromSlash(p)
	}
	if filepath.IsAbs(p) {
		p = filepath.Clean(p)
	} else {
		p = filepath.Join(e.base, p)
	}
	return e.resolveAbs(raw, p)
}

func (e *env) resolveAbs(raw, lexical string) (*target, *Problem) {
	cur := lexical
	var rest []string
	var lfi fs.FileInfo
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			lfi = fi
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			if errors.Is(err, syscall.ENOTDIR) {
				return nil, problem(raw, ErrConflict, "a parent of %s is not a directory", lexical)
			}
			return nil, problem(raw, ErrDenied, "cannot inspect %s: %v", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, problem(raw, ErrOutsideRoot, "%s has no existing ancestor", lexical)
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
	if len(rest) == 0 && lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, problem(raw, ErrDenied, "%s is a symlink; writing through symlinks is not allowed", lexical)
	}
	if len(rest) > 0 && !lfi.IsDir() && lfi.Mode()&fs.ModeSymlink == 0 {
		return nil, problem(raw, ErrConflict, "%s is not a directory", cur)
	}
	real, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return nil, problem(raw, ErrDenied, "cannot resolve symlinks in %s: %v", cur, err)
	}
	for i := len(rest) - 1; i >= 0; i-- {
		real = filepath.Join(real, rest[i])
	}
	var w *wroot
	for i := range e.roots {
		r := &e.roots[i]
		if within(r.canon, real) && (w == nil || len(r.canon) > len(w.canon)) {
			w = r
		}
	}
	if w == nil {
		if real != lexical {
			return nil, problem(raw, ErrOutsideRoot, "%s resolves to %s, which is outside the writable roots", raw, real)
		}
		return nil, problem(raw, ErrOutsideRoot, "%s is outside the writable roots", lexical)
	}
	if !w.exists {
		return nil, problem(raw, ErrOutsideRoot, "writable root %s does not exist", w.orig)
	}
	rel, err := filepath.Rel(w.canon, real)
	if err != nil {
		return nil, problem(raw, ErrOutsideRoot, "%s: %v", real, err)
	}
	comps := splitRel(rel)
	if len(comps) == 0 {
		return nil, problem(raw, ErrDenied, "%s is a writable root directory, not a file", real)
	}
	if err := checkRawPath(strings.Join(comps, "/"), isWindows); err != nil {
		return nil, problem(raw, ErrDenied, "invalid path %s: %v", real, err)
	}
	t := &target{raw: raw, lexical: lexical, real: real, root: w.canon, dirs: comps[:len(comps)-1], name: comps[len(comps)-1]}
	if pr := e.policy(t); pr != nil {
		return nil, pr
	}
	fi, err := probe(t.root, t.dirs, t.name)
	if err != nil {
		switch {
		case errors.Is(err, errIsSymlink):
			return nil, problem(raw, ErrDenied, "%s is a symlink; writing through symlinks is not allowed", real)
		case errors.Is(err, errIsDir):
			return nil, problem(raw, ErrDenied, "%s is a directory", real)
		case errors.Is(err, errNotRegular):
			return nil, problem(raw, ErrDenied, "%s is not a regular file (device, pipe or socket)", real)
		case errors.Is(err, errNotDir):
			return nil, problem(raw, ErrConflict, "%v", err)
		case errors.Is(err, errLinkInPath):
			return nil, problem(raw, ErrOutsideRoot, "%v", err)
		}
		return nil, problem(raw, ErrDenied, "cannot inspect %s: %v", real, err)
	}
	t.fi = fi
	if pr := e.denyByIdentity(t); pr != nil {
		return nil, pr
	}
	return t, nil
}

// policy enforces .git and DenyWrite rules on both the lexical and the
// resolved spelling of the path.
func (e *env) policy(t *target) *Problem {
	var rels []string
	seen := map[string]bool{}
	forms := []string{e.root, e.rootCanon}
	for _, w := range e.roots {
		forms = append(forms, w.orig, w.canon)
	}
	for _, x := range []string{t.lexical, t.real} {
		for _, r := range forms {
			if rel, ok := relSlash(r, x); ok && rel != "" && !seen[rel] {
				seen[rel] = true
				rels = append(rels, rel)
			}
		}
	}
	for _, rel := range rels {
		if hasGitComponent(rel) {
			return problem(t.raw, ErrDenied, "%s is inside a .git directory; git internals are protected", t.real)
		}
	}
	for _, d := range e.deny {
		if d.abs {
			for _, x := range []string{t.lexical, t.real} {
				if matchDeny(d.pat, strings.ToLower(filepath.ToSlash(x))) {
					return problem(t.raw, ErrDenied, "%s matches the deny_write rule %q", t.real, d.src)
				}
			}
			continue
		}
		for _, rel := range rels {
			if matchDeny(d.pat, strings.ToLower(rel)) {
				return problem(t.raw, ErrDenied, "%s matches the deny_write rule %q", t.real, d.src)
			}
		}
	}
	return nil
}

// probe walks dirs below root through os.Root handles (rejecting links and
// non-directories) and Lstats name. A missing component yields (nil, nil).
func probe(root string, dirs []string, name string) (fs.FileInfo, error) {
	dir, err := openDirChain(root, nil, "", nil)
	if err != nil {
		return nil, err
	}
	for _, c := range dirs {
		fi, err := dir.Lstat(c)
		if errors.Is(err, fs.ErrNotExist) {
			dir.Close()
			return nil, nil
		}
		if err != nil {
			dir.Close()
			return nil, err
		}
		next, err := stepInto(dir, c, fi)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	defer dir.Close()
	fi, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fi, classify(fi)
}
