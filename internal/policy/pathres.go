package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
)

const maxSymlinkHops = 40

type componentKind int

const (
	compMissing componentKind = iota
	compRegular               // existing non-link file or directory
	compLink                  // symlink (or NTFS junction/mount point on Windows)
)

// resolvePath returns the canonical form of an absolute path the way the
// kernel would see it: every existing component is resolved through
// symlinks (including dangling ones, Windows junctions, 8.3 short names, and
// ".." after a symlink); the non-existing remainder is appended lexically.
// ok is false when the path cannot be resolved (symlink loops, unreadable
// links).
func resolvePath(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		return "", false
	}
	rawVol := filepath.VolumeName(p)
	vol := normVolumeName(rawVol)
	comps := splitOSComps(p[len(rawVol):])
	if r, ok, handled := resolveExistingFast(vol, comps, false); handled {
		return r, ok
	}
	return walkResolve(vol+string(filepath.Separator), comps)
}

// walkResolve walks comps starting at the canonical directory resolved,
// following symlinks component by component.
func walkResolve(resolved string, comps []string) (string, bool) {
	r, ok, _ := walkResolveX(resolved, 0, comps)
	return r, ok
}

// walkResolveX is walkResolve starting in a directory whose trailing
// missing-component count is missing (0 when it exists); it returns that
// count for the result. Components below a missing one are appended
// without lookups (they cannot exist yet), but the walk goes on: a later
// ".." that climbs back into existing directories resumes real resolution,
// as it would after a writer creates the missing directories, so
// "missing/../link/x" still follows link.
func walkResolveX(resolved string, missing int, comps []string) (string, bool, int) {
	hops := 0
	for i := 0; i < len(comps); i++ {
		c := comps[i]
		switch c {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			if missing > 0 {
				missing--
			}
			continue
		}
		norm, valid := normalizeComponent(resolved, c, i == len(comps)-1)
		if !valid {
			return "", false, 0
		}
		if missing > 0 {
			resolved = filepath.Join(resolved, norm)
			missing++
			continue
		}
		canon, kind := lstatComponent(resolved, norm)
		switch kind {
		case compMissing:
			resolved = filepath.Join(resolved, norm)
			missing = 1
			continue
		case compRegular:
			resolved = filepath.Join(resolved, canon)
			continue
		}
		next := filepath.Join(resolved, canon)
		hops++
		if hops > maxSymlinkHops {
			return "", false, 0
		}
		target, err := os.Readlink(next)
		if err != nil || target == "" {
			return "", false, 0
		}
		tv := filepath.VolumeName(target)
		rest := append(splitOSComps(target[len(tv):]), comps[i+1:]...)
		switch {
		case filepath.IsAbs(target):
			resolved = normVolumeName(tv) + string(filepath.Separator)
		case driveRooted(target):
			resolved = normVolumeName(filepath.VolumeName(resolved)) + string(filepath.Separator)
		case tv != "":
			return "", false, 0
		}
		comps = rest
		i = -1
	}
	return resolved, true, missing
}

func splitOSComps(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator })
}

func toSlash(p string) string { return filepath.ToSlash(p) }

// withinCI is containment for deny-direction checks: case-insensitive on
// file systems that usually are.
func withinCI(root, target string) bool {
	if pathCaseInsensitive {
		return paths.IsWithin(strings.ToLower(root), strings.ToLower(target))
	}
	return paths.IsWithin(root, target)
}

// pathCtx carries the per-call path environment of one evaluation.
type pathCtx struct {
	e       *Engine
	ws, wt  string
	cwd     string
	home    string
	cwds    []string
	roots   []rootPath
	rootsOK bool
	// nProject counts the leading roots that belong to the project
	// (workspace or worktree, sandbox.writable_roots); the rest come from
	// sandbox.extra_writable (scratch and cache dirs for commands).
	nProject int
	prot     []string
	protOK   bool
	deny     []denyCand
	denyOK   bool
	// rcache memoises resolvePath for the duration of one evaluation only;
	// nothing that depends on file-system state outlives the call.
	rcache    map[string]resolved
	linkDepth int
}

type resolved struct {
	p  string
	ok bool
	// missing counts the trailing components of p that do not exist.
	missing int
}

// resolve is resolvePath memoised within the evaluation. Every directory
// prefix, in both the spelling it was reached by and its canonical form, is
// resolved once, so a further path below an already-seen directory costs at
// most one OS lookup per new component and none below a directory known to
// be missing.
func (pc *pathCtx) resolve(p string) (string, bool) {
	r := pc.resolveFull(p)
	return r.p, r.ok
}

func (pc *pathCtx) resolveFull(p string) resolved {
	if pc == nil || !filepath.IsAbs(p) {
		r, ok := resolvePath(p)
		return resolved{p: r, ok: ok}
	}
	rawVol := filepath.VolumeName(p)
	vol := normVolumeName(rawVol)
	comps := splitOSComps(p[len(rawVol):])
	// The longest prefix of plain names is resolved through the memo; a
	// raw tail with "." or ".." is then walked in order (".." after a
	// symlink is not lexical).
	k := 0
	for k < len(comps) && k < maxMemoDepth && comps[k] != "." && comps[k] != ".." {
		k++
	}
	hasTail := k < len(comps)
	pr := pc.resolvePrefixTop(vol, comps[:k], hasTail)
	if !pr.ok || !hasTail {
		return pr
	}
	r, ok, missing := walkResolveX(pr.p, pr.missing, comps[k:])
	return resolved{p: r, ok: ok, missing: missing}
}

// resolvePrefixTop resolves comps[:k] via a single-call kernel lookup on
// Windows when its parent is not yet cached (warming rcache with every
// canonical prefix of the result), falling back to the recursive prefix walk.
func (pc *pathCtx) resolvePrefixTop(vol string, comps []string, hasTail bool) resolved {
	if len(comps) > 1 && runtime.GOOS == "windows" {
		root := vol + string(filepath.Separator)
		key := root + strings.Join(comps, string(filepath.Separator))
		last := comps[len(comps)-1]
		hasColon := strings.IndexByte(last, ':') >= 0
		if hasTail && hasColon {
			return resolved{}
		}
		if !hasColon {
			if r, hit := pc.rcache[key]; hit {
				return r
			}
		}
		parentKey := root + strings.Join(comps[:len(comps)-1], string(filepath.Separator))
		if _, parentHit := pc.rcache[parentKey]; !parentHit {
			if canon, ok, handled := resolveExistingFast(vol, comps, hasTail); handled {
				if !ok {
					return resolved{}
				}
				if pc.rcache == nil {
					pc.rcache = make(map[string]resolved, 32)
				}
				pc.cacheCanonicalPrefixes(canon)
				r := resolved{p: canon, ok: true}
				if !hasColon {
					pc.rcache[key] = r
				}
				return r
			}
		}
	}
	return pc.resolvePrefix(vol, comps, hasTail)
}

// cacheCanonicalPrefixes records every existing canonical prefix of canon
// (returned by GetFinalPathNameByHandleW with symlinks, junctions, short names
// and casing already resolved) so later resolutions under the same tree hit
// rcache with zero syscalls.
func (pc *pathCtx) cacheCanonicalPrefixes(canon string) {
	vol := filepath.VolumeName(canon)
	comps := splitOSComps(canon[len(vol):])
	if len(comps) == 0 {
		return
	}
	cur := vol
	for _, c := range comps {
		cur += string(filepath.Separator) + c
		if _, hit := pc.rcache[cur]; !hit {
			pc.rcache[cur] = resolved{p: cur, ok: true}
		}
	}
}

const maxMemoDepth = 128

// resolvePrefix resolves vol + "/" + join(comps), where comps holds plain
// names only, memoising every prefix. hasTail reports whether further
// components follow comps (so the last element of comps is not final).
// Symlink targets are resolved through the memo as well; a link whose
// resolution needs itself (a loop) or a chain deeper than maxSymlinkHops is
// unresolvable, as for the kernel.
func (pc *pathCtx) resolvePrefix(vol string, comps []string, hasTail bool) resolved {
	root := vol + string(filepath.Separator)
	if len(comps) == 0 {
		return resolved{p: root, ok: true}
	}
	name := comps[len(comps)-1]
	isFinal := !hasTail
	hasColon := runtime.GOOS == "windows" && strings.IndexByte(name, ':') >= 0
	// On Windows, reject non-final ADS components before consulting rcache so
	// a cached final "foo:stream" cannot satisfy "foo:stream\child".
	if hasColon && !isFinal {
		return resolved{}
	}
	key := root + strings.Join(comps, string(filepath.Separator))
	if !hasColon {
		if r, hit := pc.rcache[key]; hit {
			return r
		}
	}
	if pc.rcache == nil {
		pc.rcache = make(map[string]resolved, 32)
	}
	parent := pc.resolvePrefix(vol, comps[:len(comps)-1], true)
	var r resolved
	if parent.ok {
		norm, valid := normalizeComponent(parent.p, name, isFinal)
		switch {
		case !valid:
		case parent.missing > 0:
			r = resolved{p: filepath.Join(parent.p, norm), ok: true, missing: parent.missing + 1}
		default:
			next := filepath.Join(parent.p, norm)
			if c, hit := pc.rcache[next]; hit && next != key {
				r = c
				break
			}
			canon, kind := lstatComponent(parent.p, norm)
			canonNext := filepath.Join(parent.p, canon)
			switch kind {
			case compMissing:
				r = resolved{p: next, ok: true, missing: 1}
			case compRegular:
				r = resolved{p: canonNext, ok: true}
			case compLink:
				if canonNext != key && canonNext != next {
					if c, hit := pc.rcache[canonNext]; hit {
						r = c
						break
					}
				}
				target, err := os.Readlink(canonNext)
				if err != nil || target == "" || pc.linkDepth >= maxSymlinkHops {
					break
				}
				if driveRooted(target) {
					target = normVolumeName(filepath.VolumeName(parent.p)) + target
				} else if !filepath.IsAbs(target) {
					if filepath.VolumeName(target) != "" {
						break
					}
					// Keep the raw spelling: ".." in a link target applies
					// after the link's directory is resolved.
					target = parent.p + string(filepath.Separator) + target
				}
				if !hasColon {
					pc.rcache[key] = resolved{} // in progress: a loop resolves to !ok
				}
				if canonNext != key {
					pc.rcache[canonNext] = resolved{}
				}
				pc.linkDepth++
				r = pc.resolveFull(target)
				pc.linkDepth--
				if canonNext != key {
					pc.rcache[canonNext] = r
				}
			}
			if next != key && next != canonNext {
				pc.rcache[next] = r
			}
		}
	}
	if !hasColon {
		pc.rcache[key] = r
	}
	if r.ok {
		// Resolution is idempotent: a canonical result resolves to itself.
		if _, hit := pc.rcache[r.p]; !hit {
			pc.rcache[r.p] = r
		}
	}
	return r
}

// canonRaw is the memoised form of canonRaw.
func (pc *pathCtx) canonRaw(clean, raw string) canonPath {
	if clean == "" {
		return canonPath{}
	}
	if raw == "" {
		raw = clean
	}
	r, ok := pc.resolve(raw)
	return canonPath{lex: filepath.Clean(clean), res: r, ok: ok}
}

type rootPath struct{ lex, res string }

// denyCand is one concrete location protected by a deny_write entry, in
// both its lexical and symlink-resolved spellings.
type denyCand struct {
	entry    string
	lex, res string
	resOK    bool
}

func cleanAbs(base, p string, home string) string {
	if p == "" {
		return ""
	}
	if home != "" && (p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)) {
		p = filepath.Join(home, p[1:])
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") {
		p = filepath.FromSlash(p)
	}
	if !filepath.IsAbs(p) {
		if base == "" {
			return ""
		}
		p = joinBase(base, p)
	}
	return filepath.Clean(p)
}

// joinBase resolves the relative path p against base. On Windows a path
// rooted without a drive ("\x", "/x") names that path on base's drive, not
// a path below base.
func joinBase(base, p string) string {
	if driveRooted(p) {
		return filepath.VolumeName(base) + p
	}
	return filepath.Join(base, p)
}

// driveRooted reports a Windows path that starts at the root of the
// current drive: rooted, but without a drive letter or UNC volume.
func driveRooted(p string) bool {
	return runtime.GOOS == "windows" && p != "" && os.IsPathSeparator(p[0]) && filepath.VolumeName(p) == ""
}

// canon returns the lexical and resolved absolute forms of p.
type canonPath struct {
	lex, res string
	ok       bool
}

func canon(abs string) canonPath { return canonRaw(abs, abs) }

// canonRaw resolves the raw spelling (which may contain ".." after a
// symlink) and keeps the cleaned spelling as the lexical form.
func canonRaw(clean, raw string) canonPath {
	if clean == "" {
		return canonPath{}
	}
	if raw == "" {
		raw = clean
	}
	r, ok := resolvePath(raw)
	return canonPath{lex: filepath.Clean(clean), res: r, ok: ok}
}

// writableRoots returns the writable roots (workspace or bound worktree,
// sandbox.writable_roots, sandbox.extra_writable) in lexical and resolved
// form.
func (pc *pathCtx) writableRoots() []rootPath {
	if pc.rootsOK {
		return pc.roots
	}
	pc.rootsOK = true
	add := func(p string) {
		if p == "" {
			return
		}
		lex := cleanAbs(pc.ws, p, pc.home)
		if lex == "" {
			return
		}
		res, ok := pc.resolve(lex)
		if !ok {
			res = lex
		}
		pc.roots = append(pc.roots, rootPath{lex: lex, res: res})
	}
	if pc.wt != "" {
		add(pc.wt)
	} else {
		add(pc.ws)
	}
	for _, r := range pc.e.cfg.Sandbox.WritableRoots {
		if v := expandRootVars(r); v != "" {
			add(v)
		}
	}
	pc.nProject = len(pc.roots)
	for _, r := range pc.e.cfg.Sandbox.ExtraWritable {
		if v := expandRootVars(r); v != "" {
			add(v)
		}
	}
	return pc.roots
}

// expandRootVars expands ~ and $VARS in a configured root. A root that
// references a variable which is unset (and has no well-known fallback) is
// ignored rather than collapsing to "/".
func expandRootVars(r string) string {
	r = strings.TrimSpace(r)
	if r == "" {
		return ""
	}
	missing := false
	v := os.Expand(r, func(k string) string {
		x := paths.ExpandVars("$" + k)
		if x == "" {
			missing = true
		}
		return x
	})
	if missing {
		return ""
	}
	return paths.ExpandHome(v)
}

// insideWritable reports whether the resolved write target lies inside a
// writable root. Both the lexical and the resolved forms must be inside:
// a symlink inside the workspace pointing elsewhere does not count. With
// projectOnly, only the project roots count: file-edit tools run outside the
// OS sandbox, and extra_writable (temp and cache dirs) exists so sandboxed
// builds can write their caches, not for source edits.
func (pc *pathCtx) insideWritable(cp canonPath, projectOnly bool) bool {
	if !cp.ok {
		return false
	}
	roots := pc.writableRoots()
	if projectOnly {
		roots = roots[:pc.nProject]
	}
	for _, r := range roots {
		if paths.IsWithin(r.res, cp.res) || paths.IsWithin(r.lex, cp.res) {
			return true
		}
	}
	return false
}

// denyWriteHit returns the deny_write entry protecting the target, if any.
func (pc *pathCtx) denyWriteHit(cp canonPath) string {
	for _, c := range pc.denyCands() {
		if withinCI(c.lex, cp.lex) || (cp.ok && withinCI(c.lex, cp.res)) {
			return c.entry
		}
		if c.resOK && cp.ok && withinCI(c.res, cp.res) {
			return c.entry
		}
	}
	return ""
}

// denyCands expands the deny_write entries against the writable roots once
// per evaluation; resolving them per checked path would cost a handful of
// lstat calls for every candidate.
func (pc *pathCtx) denyCands() []denyCand {
	if pc.denyOK {
		return pc.deny
	}
	pc.denyOK = true
	seen := map[[2]string]bool{}
	add := func(entry, lex, res string, ok bool) {
		k := [2]string{lex, res}
		if seen[k] {
			return
		}
		seen[k] = true
		pc.deny = append(pc.deny, denyCand{entry: entry, lex: lex, res: res, resOK: ok})
	}
	for _, d := range pc.e.cfg.Sandbox.DenyWrite {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if x := paths.ExpandHome(d); filepath.IsAbs(x) {
			x = filepath.Clean(x)
			res, ok := pc.resolve(x)
			add(d, x, res, ok)
			continue
		}
		bases := pc.writableRoots()
		if pc.wt != "" && pc.ws != "" {
			wsRes, ok := pc.resolve(pc.ws)
			if !ok {
				wsRes = pc.ws
			}
			bases = append(bases[:len(bases):len(bases)], rootPath{lex: pc.ws, res: wsRes})
		}
		for _, r := range bases {
			// r.res is canonical, so only d itself needs resolving; both
			// lexical spellings of the root are kept for string checks.
			res, ok := pc.resolve(filepath.Join(r.res, d))
			add(d, filepath.Join(r.lex, d), res, ok)
			if r.res != r.lex {
				add(d, filepath.Join(r.res, d), res, ok)
			}
		}
	}
	return pc.deny
}

// protectedDirs are agy-x's own state: the workspace shadow history, the
// plugin root and the daemon data directory.
func (pc *pathCtx) protectedDirs() []string {
	if pc.protOK {
		return pc.prot
	}
	pc.protOK = true
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		pc.prot = append(pc.prot, p)
		if r, ok := pc.resolve(p); ok && r != p {
			pc.prot = append(pc.prot, r)
		}
	}
	for _, root := range []string{pc.ws, pc.wt} {
		if root != "" {
			add(filepath.Join(root, paths.WorkspaceDirName, "shadow"))
		}
	}
	add(paths.PluginRoot())
	add(dataDirNoCreate())
	return pc.prot
}

// dataDirNoCreate mirrors paths.DataDir without creating the directory.
func dataDirNoCreate() string {
	dir := os.Getenv(paths.EnvDataDir)
	if dir == "" {
		dir = os.Getenv(paths.EnvPluginData)
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		switch runtime.GOOS {
		case "darwin":
			dir = filepath.Join(home, "Library", "Application Support", "agy-x")
		case "windows":
			if d := os.Getenv("LOCALAPPDATA"); d != "" {
				dir = filepath.Join(d, "agy-x")
			} else {
				dir = filepath.Join(home, "AppData", "Local", "agy-x")
			}
		default:
			if d := os.Getenv("XDG_STATE_HOME"); d != "" {
				dir = filepath.Join(d, "agy-x")
			} else {
				dir = filepath.Join(home, ".local", "state", "agy-x")
			}
		}
	}
	dir = paths.ExpandHome(dir)
	if a, err := filepath.Abs(dir); err == nil {
		return a
	}
	return ""
}

// forms builds the glob-matching spellings of a set of absolute paths.
func (pc *pathCtx) forms(cp canonPath) *pathForms {
	pf := &pathForms{}
	addAbs := func(p string) {
		if p == "" {
			return
		}
		s := foldPath(toSlash(p))
		for _, x := range pf.abs {
			if x == s {
				return
			}
		}
		pf.abs = append(pf.abs, s)
		pf.comps = append(pf.comps, splitComps(s))
	}
	addAbs(cp.lex)
	if cp.ok {
		addAbs(cp.res)
	}
	for _, root := range []string{pc.ws, pc.wt} {
		if root == "" {
			continue
		}
		rs := []string{root}
		if r, ok := pc.resolve(root); ok && r != root {
			rs = append(rs, r)
		}
		for _, r := range rs {
			for _, p := range []string{cp.lex, cp.res} {
				if p == "" || !withinCI(r, p) {
					continue
				}
				rel, err := filepath.Rel(r, p)
				if err != nil {
					rel, err = filepath.Rel(strings.ToLower(r), strings.ToLower(p))
					if err != nil {
						continue
					}
				}
				rel = foldPath(toSlash(rel))
				dup := false
				for _, x := range pf.rel {
					if x == rel {
						dup = true
					}
				}
				if !dup {
					pf.rel = append(pf.rel, rel)
				}
			}
		}
	}
	return pf
}

// expandGlobOperand expands a glob operand against the file system with
// dotglob off (a leading "*" does not match dot files). Errors and empty
// results yield no paths.
func expandGlobOperand(abs string) []string {
	m, err := filepath.Glob(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, x := range m {
		rel := x
		hidden := false
		for _, comp := range splitOSComps(rel) {
			if strings.HasPrefix(comp, ".") && comp != "." && comp != ".." {
				hidden = true
				break
			}
		}
		if hidden && !patternAllowsDot(abs, x) {
			continue
		}
		out = append(out, x)
		if len(out) >= maxOperands {
			break
		}
	}
	return out
}

// patternAllowsDot reports whether every hidden component of match is
// matched by a pattern component that itself starts with a dot.
func patternAllowsDot(pattern, match string) bool {
	pc := splitOSComps(pattern)
	mc := splitOSComps(match)
	if len(pc) != len(mc) {
		return true
	}
	for i := range mc {
		if strings.HasPrefix(mc[i], ".") && !strings.HasPrefix(pc[i], ".") && hasGlobChars(pc[i]) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Critical locations (destructive analyzer)

var homeChildren = set("documents", "desktop", "downloads", "library", "pictures", "music", "movies", "videos",
	"applications", "public", "dropbox", "google drive", "onedrive", "icloud drive", ".ssh", ".gnupg", ".aws", ".config",
	".local", ".kube", ".docker", "appdata", "source", "go", "src", "code", "projects", "work", "dev")

var systemParents = set("/usr", "/system", "/private", "/var", "/etc", "/library", "/opt", "/bin", "/sbin", "/lib",
	"/lib64", "/boot", "/dev", "/proc", "/sys", "/applications", "/volumes", "/home", "/users", "/root", "/srv", "/nix")

// isCriticalPath reports whether deleting or recursively changing p would
// damage the operating system or the user's home.
func isCriticalPath(p, home string) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	vol := filepath.VolumeName(p)
	rest := strings.TrimLeft(p[len(vol):], `/\`)
	comps := splitOSComps(rest)
	if len(comps) <= 1 {
		return true // a volume root or a top-level directory
	}
	lp := strings.ToLower(toSlash(p[len(vol):]))
	if len(comps) == 2 && systemParents["/"+strings.ToLower(comps[0])] {
		return true
	}
	if vol != "" && len(comps) == 2 {
		switch strings.ToLower(comps[0]) {
		case "windows", "program files", "program files (x86)", "programdata", "users":
			return true
		}
	}
	if strings.HasPrefix(lp, "/system/") || strings.HasPrefix(lp, "/usr/") && len(comps) <= 3 {
		return true
	}
	if home != "" {
		h := filepath.Clean(home)
		if withinCI(p, h) {
			return true // home itself or one of its ancestors
		}
		if withinCI(h, p) {
			rel, err := filepath.Rel(strings.ToLower(h), strings.ToLower(p))
			if err == nil {
				rc := splitOSComps(rel)
				if len(rc) == 1 && homeChildren[rc[0]] {
					return true
				}
			}
		}
	}
	return false
}

// isBlockDevice reports whether p names a disk device.
func isBlockDevice(p string) bool {
	l := strings.ToLower(p)
	if !strings.HasPrefix(l, "/dev/") {
		return strings.HasPrefix(l, `\\.\physicaldrive`) || strings.HasPrefix(l, `\\.\c:`)
	}
	name := l[5:]
	for _, pre := range [...]string{"sd", "hd", "vd", "xvd", "nvme", "disk", "rdisk", "mmcblk", "md", "dm-", "mapper/", "loop", "sr", "nbd"} {
		if strings.HasPrefix(name, pre) {
			return true
		}
	}
	return false
}
