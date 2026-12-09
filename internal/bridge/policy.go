package bridge

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
)

// foldPaths is set where the default filesystems ignore case (macOS and
// Windows): there a differently-cased spelling names the same directory, so
// the data-directory refusal must not depend on case.
var foldPaths = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// withinFold is paths.IsWithin that also ignores case when fold is set.
func withinFold(root, p string, fold bool) bool {
	if fold {
		return paths.IsWithin(strings.ToLower(root), strings.ToLower(p))
	}
	return paths.IsWithin(root, p)
}

// inDenied reports whether p lies in an agy-x data directory candidate.
func (d *discovery) inDenied(p string) bool {
	for _, dd := range d.env.denied {
		if withinFold(dd, p, d.fold) {
			return true
		}
	}
	return false
}

// reachable is the lexical gate in front of every import lookup: only paths
// inside the workspace (as given or resolved), a home-like root or a data
// directory candidate (to report the refusal) are looked up on disk, so an
// import never makes the filesystem touch an unrelated location.
func (d *discovery) reachable(p string) bool {
	return d.zoneRoot(p) != "" || paths.IsWithin(d.wsAbs, p) || d.inDenied(p)
}

// uncLike reports whether an import spelling starts with two separators: a
// UNC share or a Windows device path (\\server\share, //server/share, \\?\,
// \\.\). Such a spelling is never an import, on any OS, so it can never make
// the host contact a remote server.
func uncLike(p string) bool {
	return len(p) >= 2 && (p[0] == '/' || p[0] == '\\') && (p[1] == '/' || p[1] == '\\')
}

// hiddenAllowed are the hidden directories readable outside the workspace:
// agent configuration roots.
var hiddenAllowed = map[string]bool{
	".claude": true, ".codex": true, ".agents": true, ".agent": true,
	".gemini": true, ".cursor": true, ".github": true,
}

// sensitiveDirs are never read through, in any root.
var sensitiveDirs = map[string]bool{
	".ssh": true, ".gnupg": true, ".aws": true, ".azure": true, ".kube": true,
	".docker": true, ".password-store": true, "keychains": true, "gcloud": true,
	".gcloud": true, ".terraform.d": true,
}

var sensitiveNames = map[string]bool{
	".netrc": true, "_netrc": true, ".npmrc": true, ".pypirc": true, ".yarnrc": true,
	".git-credentials": true, ".htpasswd": true, ".pgpass": true, ".my.cnf": true,
	"credentials": true, "credentials.json": true, "credentials.yaml": true,
	"credentials.yml": true, "credentials.toml": true, "credentials.xml": true,
	"secrets.json": true, "secrets.yaml": true, "secrets.yml": true, "secrets.toml": true,
}

var sensitiveExts = map[string]bool{
	".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true,
	".keystore": true, ".kdbx": true, ".gpg": true, ".tfstate": true, ".ovpn": true,
}

var envExamples = map[string]bool{
	".env.example": true, ".env.sample": true, ".env.template": true,
	".env.dist": true, ".env.defaults": true,
}

var docExts = map[string]bool{
	".md": true, ".mdc": true, ".mdx": true, ".markdown": true, ".txt": true,
}

func blockedComponent(c string) bool {
	return strings.EqualFold(c, ".git") || strings.EqualFold(c, paths.WorkspaceDirName)
}

func sensitiveFile(name string) bool {
	n := strings.ToLower(name)
	if sensitiveNames[n] {
		return true
	}
	if n == ".env" || strings.HasPrefix(n, ".env.") {
		return !envExamples[n]
	}
	if n == ".history" || n == ".zhistory" || strings.HasSuffix(n, "_history") {
		return true
	}
	for _, p := range []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return sensitiveExts[filepath.Ext(n)]
}

// components splits real (inside root) into its path components below root.
func components(root, real string) []string {
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." {
		return nil
	}
	return strings.Split(filepath.ToSlash(rel), "/")
}

// commonRefusal applies the checks shared by every root.
func commonRefusal(comps []string) string {
	for i, c := range comps {
		if blockedComponent(c) {
			return "inside a .git or .agy-x directory"
		}
		if i < len(comps)-1 && sensitiveDirs[strings.ToLower(c)] {
			return "inside a credential directory"
		}
	}
	if len(comps) > 0 && sensitiveFile(comps[len(comps)-1]) {
		return "credential-like file"
	}
	return ""
}

// relParts returns the components of p below root (case ignored when fold
// is set); ok is false when root is empty or p is not inside it.
func relParts(root, p string, fold bool) ([]string, bool) {
	if root == "" {
		return nil, false
	}
	if fold {
		root, p = strings.ToLower(root), strings.ToLower(p)
	}
	if !paths.IsWithin(root, p) {
		return nil, false
	}
	return components(root, p), true
}

// hostData names user-level agent state no instruction file may read,
// whoever wrote it: other projects' Claude transcripts and memories
// (projects/ below ~/.claude and the configured Claude directory) and
// Antigravity/Gemini session data (anything below the top level of
// ~/.gemini, as spelled or resolved: brains, conversations, caches). Case is
// ignored where the filesystem ignores it.
func (d *discovery) hostData(p string) string {
	for _, r := range d.claudeRoots {
		if c, ok := relParts(r, p, d.fold); ok && len(c) > 1 && equalPath(c[0], "projects", d.fold) {
			return "Claude project transcripts and memories"
		}
	}
	for _, r := range d.geminiRoots {
		if c, ok := relParts(r, p, d.fold); ok && len(c) > 1 {
			return "Antigravity/Gemini session data"
		}
	}
	return ""
}

// trust is the restriction an import chain runs under.
type trust struct {
	repo bool   // repository-controlled: started at or passed through a workspace file
	area string // the workspace subtree it may read ("" = none); see repoArea
}

// repoArea is the part of the workspace that repository-controlled files
// found in directory dir may read: the whole workspace, unless the
// workspace is, or contains, a home-like directory (for example the user
// opened ~ itself). Then the workspace is not a repository boundary, so
// the area is dir's own subtree, and nothing when dir is or contains a
// home-like directory.
func (d *discovery) repoArea(dir string) string {
	if !d.rootHoldsHome {
		return d.root
	}
	for _, h := range d.homeLike() {
		if paths.IsWithin(dir, h) {
			return ""
		}
	}
	return dir
}

// homeLike lists the home directory and every Claude/Codex directory
// (configured, as spelled under ~ and resolved).
func (d *discovery) homeLike() []string {
	out := append([]string(nil), d.homeRoots...)
	out = append(out, d.claudeRoots...)
	return append(out, d.codexRoots...)
}

// levelTrust is the trust of the sources found at walk directory dir.
func (d *discovery) levelTrust(dir string) trust {
	return trust{repo: true, area: d.repoArea(dir)}
}

// below is the trust for the imports of a file whose resolved path is real,
// reached under t: a repository chain stays one, and a workspace file
// starts one (a global file importing workspace content).
func (d *discovery) below(t trust, real string) trust {
	if t.repo || !withinFold(d.root, real, d.fold) {
		return t
	}
	return trust{repo: true, area: d.repoArea(filepath.Dir(real))}
}

// agentRoots returns the directories whose agent instruction files
// repository chains may use: rs as given, minus any that is, or contains,
// the home directory (CLAUDE_CONFIG_DIR=$HOME would otherwise admit every
// file in ~), minus filesystem roots.
func agentRoots(home string, rs ...string) []string {
	var out []string
	for _, r := range rs {
		if r == "" || isVolumeRoot(r) || (home != "" && paths.IsWithin(r, home)) {
			continue
		}
		dup := false
		for _, o := range out {
			dup = dup || o == r
		}
		if !dup {
			out = append(out, r)
		}
	}
	return out
}

// repoHomeFile reports whether p, outside the workspace area, is one of the
// user's agent instruction files that repository-controlled instructions
// may use: a file directly in ~/.claude or ~/.codex, or one below
// ~/.claude/rules. This only ever allows, so case is never folded here.
func (d *discovery) repoHomeFile(p string) bool {
	for _, r := range d.claudeRoots {
		if c, ok := relParts(r, p, false); ok && (len(c) == 1 || (len(c) > 1 && c[0] == "rules")) {
			return true
		}
	}
	for _, r := range d.codexRoots {
		if c, ok := relParts(r, p, false); ok && len(c) == 1 {
			return true
		}
	}
	return false
}

// repoMayRead is the trust check for a resolved path reached under t: the
// chain's workspace area, or repoHomeFile.
func (d *discovery) repoMayRead(real string, t trust) bool {
	return (t.area != "" && paths.IsWithin(t.area, real)) || d.repoHomeFile(real)
}

// repoMayList reports whether a repository rules walk under t may list the
// resolved directory real: inside the area, below a ~/.claude/rules, or a
// Claude/Codex directory itself (whose direct files repoHomeFile admits).
func (d *discovery) repoMayList(real string, t trust) bool {
	if t.area != "" && paths.IsWithin(t.area, real) {
		return true
	}
	for _, r := range append(append([]string(nil), d.claudeRoots...), d.codexRoots...) {
		if filepath.Clean(r) == filepath.Clean(real) {
			return true
		}
	}
	for _, r := range d.claudeRoots {
		if paths.IsWithin(filepath.Join(r, "rules"), real) {
			return true
		}
	}
	return false
}

// repoMayReach is the lexical form of repoMayRead for an import path before
// any lookup (the workspace as given also counts for a whole-workspace
// area, and data-directory paths pass so the refusal names the data
// directory).
func (d *discovery) repoMayReach(p string, t trust) bool {
	return d.repoMayRead(p, t) || (t.area == d.root && paths.IsWithin(d.wsAbs, p)) || d.inDenied(p)
}

// repoScope describes, for notes, what repository-controlled instructions
// may import.
func (d *discovery) repoScope() string {
	disp := func(rs []string, suffix string) []string {
		var out []string
		seen := map[string]bool{}
		for _, r := range rs {
			if suffix != "" {
				r = filepath.Join(r, suffix)
			}
			if s := displayPath("", d.env.home, r, d.windows); !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return out
	}
	homes := append(disp(d.claudeRoots, ""), disp(d.codexRoots, "")...)
	if len(homes) == 0 {
		return "repository instructions may import only files in the workspace"
	}
	s := "repository instructions may import only files in the workspace, files directly in " + orList(homes)
	if rules := disp(d.claudeRoots, "rules"); len(rules) > 0 {
		s += ", and files below " + orList(rules)
	}
	return s
}

// orList joins items as "a", "a or b", "a, b or c".
func orList(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
}

// policy decides whether a resolved (symlink-free) path may be read. It
// returns "" when allowed, else a short reason. It is the policy for the
// user's own (global) files; files a repository controls must also pass
// repoMayRead. A home-like directory inside the workspace (the workspace is
// ~ or contains it) keeps the home rules for its files.
func (d *discovery) policy(real string) string {
	if d.inDenied(real) {
		return "inside the agy-x data directory"
	}
	if why := d.hostData(real); why != "" {
		return why
	}
	inWS := paths.IsWithin(d.root, real)
	for _, hr := range d.homeRoots {
		if !paths.IsWithin(hr, real) {
			continue
		}
		if inWS && !paths.IsWithin(d.root, hr) {
			// The workspace lies inside this home root: workspace rules.
			break
		}
		comps := components(hr, real)
		if why := commonRefusal(comps); why != "" {
			return why
		}
		for _, c := range comps {
			if strings.HasPrefix(c, ".") && !hiddenAllowed[strings.ToLower(c)] {
				return "hidden path in the home directory"
			}
		}
		if !docExts[strings.ToLower(filepath.Ext(real))] {
			return "not a Markdown or text file (home directory)"
		}
		return ""
	}
	if inWS {
		return commonRefusal(components(d.root, real))
	}
	return "outside the workspace and the user's home"
}

// zoneRoot returns the root a path lexically belongs to (the workspace, else
// the innermost home-like root), or "".
func (d *discovery) zoneRoot(p string) string {
	if paths.IsWithin(d.root, p) {
		return d.root
	}
	for _, hr := range d.homeRoots {
		if paths.IsWithin(hr, p) {
			return hr
		}
	}
	return ""
}

// loaded is the outcome of reading one candidate file.
type loaded struct {
	real   string
	text   string // decoded, sanitised (no frontmatter split, no comment strip)
	size   int64
	cut    bool
	reason string // Skip* when the file cannot be used
	detail string // human-readable reason for unsafe/unreadable
}

// errNotFound distinguishes "no such file" from unreadable files.
var errNotFound = errors.New("not found")

// load resolves and reads lex. realParent is the resolved path of lex's
// directory when known (""otherwise): a file that is not a symlink is then
// resolved without walking its whole path again. Under a repository trust,
// a file that resolves somewhere other than where it was found must pass
// repoMayRead. errNotFound means there is nothing to list.
func (d *discovery) load(lex, realParent string, t trust) (loaded, error) {
	li, err := os.Lstat(lex)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return loaded{}, errNotFound
		}
		return loaded{reason: SkipUnreadable, detail: "cannot stat"}, nil
	}
	real, fi := filepath.Join(realParent, filepath.Base(lex)), li
	if li.Mode()&fs.ModeSymlink != 0 || realParent == "" {
		if real, err = filepath.EvalSymlinks(lex); err != nil {
			return loaded{reason: SkipUnreadable, detail: "dangling or unreadable symlink"}, nil
		}
		if fi, err = os.Stat(real); err != nil {
			return loaded{real: real, reason: SkipUnreadable, detail: "cannot stat"}, nil
		}
	}
	if !fi.Mode().IsRegular() {
		return loaded{real: real, reason: SkipUnreadable, detail: "not a regular file"}, nil
	}
	if why := d.policy(real); why != "" {
		return loaded{real: real, size: fi.Size(), reason: SkipUnsafe, detail: why}, nil
	}
	if t.repo && real != filepath.Clean(lex) && !d.repoMayRead(real, t) {
		// A repository source that is a link (or lies in a linked
		// directory) resolving outside what the repository may use.
		return loaded{real: real, size: fi.Size(), reason: SkipUnsafe, detail: "a repository source resolving outside the workspace and the agent instruction files"}, nil
	}
	data, cut, err := readLimited(real, maxFileBytes, fi.Size())
	if err != nil {
		return loaded{real: real, size: fi.Size(), reason: SkipUnreadable, detail: "read error"}, nil
	}
	if isBinary(data) {
		return loaded{real: real, size: fi.Size(), reason: SkipUnreadable, detail: "binary file"}, nil
	}
	if hasPrivateKey(data) {
		return loaded{real: real, size: fi.Size(), reason: SkipUnsafe, detail: "contains a private key"}, nil
	}
	return loaded{real: real, text: decode(data, cut), size: fi.Size(), cut: cut}, nil
}

// resolveDir returns the resolved path of the directory lex, given the
// resolved path of its parent: one Lstat when lex is not a symlink. ok is
// false when lex does not exist or is not a directory.
func resolveDir(lex, realParent string) (string, bool) {
	li, err := os.Lstat(lex)
	if err != nil {
		return "", false
	}
	if li.Mode()&fs.ModeSymlink == 0 && realParent != "" {
		return filepath.Join(realParent, filepath.Base(lex)), li.IsDir()
	}
	real, err := filepath.EvalSymlinks(lex)
	if err != nil {
		return "", false
	}
	fi, err := os.Stat(real)
	if err != nil || !fi.IsDir() {
		return "", false
	}
	return real, true
}
