package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// registerPhase3Tools registers the review, config editor, log and
// dashboard tools. The gate and worktree tools are registered by
// registerGateTools and registerWorktreeTools.
func (d *Daemon) registerPhase3Tools() {
	d.tool("x_review_scope", d.toolReviewScope)
	d.tool("x_config_view", d.toolConfigView)
	d.tool("app_config_read", d.toolConfigRead)
	d.tool("app_config_validate", d.toolConfigValidate)
	d.tool("app_config_write", d.toolConfigWrite)
	d.tool("app_logs_page", d.toolLogsPage)
	d.tool("x_dashboard", d.toolDashboard)
}

// --- x_review_scope -----------------------------------------------------------

const (
	reviewPageBytes     = 24 << 10 // patch bytes per page (the header fits in the 32 KiB cap)
	reviewMaxUntracked  = 500      // untracked files rendered as new-file diffs
	reviewMaxNewFile    = 1 << 20  // larger untracked files are listed, not rendered
	reviewMaxPatchBytes = 16 << 20 // whole-diff ceiling (pages beyond it are refused)
	reviewTextFiles     = 200      // files listed in the model-facing text
)

type reviewFile struct {
	Path    string   `json:"path"`
	Status  string   `json:"status"` // A | M | D | T | U (untracked)
	Added   int      `json:"added"`
	Removed int      `json:"removed"`
	Binary  bool     `json:"binary,omitempty"`
	Anchors []string `json:"anchors,omitempty"` // path:start-end on the new side (path:line for pure deletions)
}

func (d *Daemon) toolReviewScope(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Base   string `json:"base"`
		Path   string `json:"path"`
		Cursor string `json:"cursor"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	g := d.sub.git
	if g == nil {
		return nil, userErrorf("x_review_scope needs git: %v", d.sub.gitErr)
	}
	root := t.writableRoot()
	if _, err := g.Toplevel(ctx, root); err != nil {
		return nil, userErrorf("%s is not inside a git repository", root)
	}
	var spec []string
	if a.Path != "" {
		p, err := reviewPathspec(root, a.Path)
		if err != nil {
			return nil, err
		}
		spec = []string{p}
	}
	from, fromDesc, err := d.reviewBase(ctx, root, a.Base)
	if err != nil {
		return nil, err
	}
	files, patch, err := d.reviewDiff(ctx, root, from, spec)
	if err != nil {
		return nil, err
	}
	digest := textutil.ShortHash(patch)[:8]
	offset := 0
	if a.Cursor != "" {
		off, dig, ok := parseReviewCursor(a.Cursor)
		if !ok {
			return nil, userErrorf("invalid cursor %q", a.Cursor)
		}
		if dig != digest {
			return nil, userErrorf("the diff changed since the previous page; call x_review_scope again without a cursor")
		}
		offset = off
	}
	if offset > len(patch) {
		offset = len(patch)
	}
	end := reviewPageEnd(patch, offset, reviewPageBytes)
	page := patch[offset:end]
	next := ""
	if end < len(patch) {
		next = fmt.Sprintf("p%d.%s", end, digest)
	}
	added, removed := 0, 0
	for _, f := range files {
		added += f.Added
		removed += f.Removed
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Review scope: %d file(s), +%d -%d, %s.\n", len(files), added, removed, fromDesc)
	if offset == 0 {
		for i, f := range files {
			if i == reviewTextFiles {
				fmt.Fprintf(&b, "… and %d more files\n", len(files)-i)
				break
			}
			line := fmt.Sprintf("%s %s (+%d -%d)", f.Status, f.Path, f.Added, f.Removed)
			if f.Binary {
				line = fmt.Sprintf("%s %s (binary)", f.Status, f.Path)
			}
			if len(f.Anchors) > 0 {
				line += " at " + strings.Join(capStrings(f.Anchors, 8), ", ")
			}
			b.WriteString(line + "\n")
		}
	}
	if len(patch) == 0 {
		b.WriteString("No changes.\n")
	} else {
		fmt.Fprintf(&b, "\nPatch bytes %d–%d of %d", offset, end, len(patch))
		if next != "" {
			fmt.Fprintf(&b, " (more: call again with cursor %q)", next)
		}
		b.WriteString(":\n")
		b.WriteString(page)
	}
	data := map[string]any{"base": fromDesc, "files": files, "patch": page, "offset": offset, "total": len(patch), "nextCursor": next}
	return result(b.String(), "review", t.Workspace, data), nil
}

// reviewBase resolves what the review compares against: HEAD (uncommitted
// changes) or the merge-base of base and HEAD (the branch under review). An
// unborn HEAD compares against the empty tree.
func (d *Daemon) reviewBase(ctx context.Context, root, base string) (string, string, error) {
	g := d.sub.git
	if base == "" {
		if oid, err := g.HeadOID(ctx, root); err == nil && oid != "" {
			return oid, "uncommitted changes against HEAD", nil
		}
		out, err := g.RunEnv(ctx, root, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
		if err != nil {
			return "", "", fmt.Errorf("empty tree: %w", err)
		}
		return strings.TrimSpace(string(out)), "all files (the repository has no commits yet)", nil
	}
	if strings.HasPrefix(base, "-") {
		return "", "", userErrorf("invalid base %q", base)
	}
	mb, err := g.MergeBase(ctx, root, base, "HEAD")
	if err != nil {
		return "", "", userErrorf("cannot compare against %q: %v", base, err)
	}
	return mb, fmt.Sprintf("branch changes since merge-base %s with %s (including uncommitted)", shortOID(mb), base), nil
}

// reviewDiff returns the changed files and the patch from `from` to the
// working tree (tracked changes plus untracked, non-ignored files), limited
// to root and spec, with paths relative to root.
func (d *Daemon) reviewDiff(ctx context.Context, root, from string, spec []string) ([]reviewFile, string, error) {
	g := d.sub.git
	base := []string{"-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--relative"}
	tail := append([]string{from, "--"}, spec...)
	status, err := g.Run(ctx, root, append(append(append([]string{}, base...), "--name-status", "-z"), tail...)...)
	if err != nil {
		return nil, "", fmt.Errorf("git diff: %w", err)
	}
	nums, err := g.Run(ctx, root, append(append(append([]string{}, base...), "--numstat", "-z"), tail...)...)
	if err != nil {
		return nil, "", fmt.Errorf("git diff: %w", err)
	}
	files, err := parseReviewStat(status, nums)
	if err != nil {
		return nil, "", err
	}
	patchOut, err := g.Run(ctx, root, append(append(append([]string{}, base...), "-U3"), tail...)...)
	if err != nil {
		return nil, "", fmt.Errorf("git diff: %w", err)
	}
	var patch strings.Builder
	patch.Write(patchOut)
	others, err := g.Run(ctx, root, append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, spec...)...)
	if err != nil {
		return nil, "", fmt.Errorf("git ls-files: %w", err)
	}
	untracked := splitNulStrings(others)
	for i, p := range untracked {
		if patch.Len() > reviewMaxPatchBytes {
			break
		}
		f := reviewFile{Path: filepath.ToSlash(p), Status: "U"}
		if i >= reviewMaxUntracked {
			f.Binary = true
			files = append(files, f)
			continue
		}
		text, lines, binary := newFileDiff(filepath.Join(root, filepath.FromSlash(p)), f.Path)
		f.Added, f.Binary = lines, binary
		if lines > 0 {
			f.Anchors = []string{fmt.Sprintf("%s:1-%d", f.Path, lines)}
		}
		files = append(files, f)
		patch.WriteString(text)
	}
	out := patch.String()
	if len(out) > reviewMaxPatchBytes {
		out = textutil.Truncate(out, reviewMaxPatchBytes)
	}
	addAnchors(files, string(patchOut))
	return files, out, nil
}

// parseReviewStat joins `--name-status -z` and `--numstat -z` output.
func parseReviewStat(status, nums []byte) ([]reviewFile, error) {
	tok := splitNulStrings(status)
	if len(tok)%2 != 0 {
		return nil, errors.New("git diff: malformed --name-status output")
	}
	var files []reviewFile
	idx := map[string]int{}
	for i := 0; i < len(tok); i += 2 {
		idx[tok[i+1]] = len(files)
		files = append(files, reviewFile{Path: tok[i+1], Status: tok[i][:1]})
	}
	for _, rec := range splitNulStrings(nums) {
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		i, ok := idx[parts[2]]
		if !ok {
			continue
		}
		if parts[0] == "-" {
			files[i].Binary = true
			continue
		}
		files[i].Added, _ = strconv.Atoi(parts[0])
		files[i].Removed, _ = strconv.Atoi(parts[1])
	}
	return files, nil
}

// addAnchors records each tracked file's changed line ranges from the hunk
// headers of patch. Sections are matched to files by the path in their
// "diff --git" header, not by position: a type change (file to symlink)
// is one stat entry but two patch sections.
func addAnchors(files []reviewFile, patch string) {
	idx := make(map[string]int, len(files))
	for i, f := range files {
		if f.Status != "U" {
			idx[f.Path] = i
		}
	}
	for _, sec := range strings.Split(patch, "\ndiff --git ") {
		sec = strings.TrimPrefix(sec, "diff --git ")
		head, body, _ := strings.Cut(sec, "\n")
		p, ok := diffHeaderPath(head)
		if !ok {
			continue
		}
		i, ok := idx[p]
		if !ok {
			continue
		}
		f := &files[i]
		deleted := false
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "deleted file mode ") {
				deleted = true
			}
			if !strings.HasPrefix(line, "@@ ") {
				continue
			}
			oldStart, newStart, newCount, ok := parseHunkHeader(line)
			if !ok {
				continue
			}
			switch {
			case newCount > 0:
				f.Anchors = append(f.Anchors, fmt.Sprintf("%s:%d-%d", f.Path, newStart, newStart+newCount-1))
			case deleted || f.Status == "D":
				f.Anchors = append(f.Anchors, fmt.Sprintf("%s:%d (deleted)", f.Path, oldStart))
			default:
				f.Anchors = append(f.Anchors, fmt.Sprintf("%s:%d", f.Path, max(newStart, 1)))
			}
		}
	}
}

// diffHeaderPath returns the path of a "diff --git" header line without
// its "diff --git " prefix ("a/P b/P", or C-quoted halves for unusual
// names). Renames are off, so both halves name the same path.
func diffHeaderPath(head string) (string, bool) {
	if strings.HasPrefix(head, `"`) {
		q, err := strconv.QuotedPrefix(head)
		if err != nil {
			return "", false
		}
		a, err := strconv.Unquote(q)
		if err != nil || !strings.HasPrefix(a, "a/") {
			return "", false
		}
		return a[2:], true
	}
	if !strings.HasPrefix(head, "a/") || len(head) < 5 || (len(head)-5)%2 != 0 {
		return "", false
	}
	n := (len(head) - 5) / 2
	p := head[2 : 2+n]
	if head[2+n:] != " b/"+p {
		return "", false
	}
	return p, true
}

// parseHunkHeader parses "@@ -a[,b] +c[,d] @@".
func parseHunkHeader(line string) (oldStart, newStart, newCount int, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 || !strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return 0, 0, 0, false
	}
	num := func(s string) (int, int, bool) {
		a, b, has := strings.Cut(s, ",")
		start, err := strconv.Atoi(a)
		if err != nil {
			return 0, 0, false
		}
		count := 1
		if has {
			if count, err = strconv.Atoi(b); err != nil {
				return 0, 0, false
			}
		}
		return start, count, true
	}
	o, _, ok1 := num(fields[1][1:])
	n, c, ok2 := num(fields[2][1:])
	return o, n, c, ok1 && ok2
}

// newFileDiff renders an untracked file as a new-file diff without running
// git filters on it.
func newFileDiff(abs, rel string) (string, int, bool) {
	header := fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\n", rel, rel)
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		kind := "not a regular file"
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			kind = "symbolic link"
		}
		return header + "(" + kind + ", not shown)\n", 0, true
	}
	if fi.Size() > reviewMaxNewFile {
		return header + fmt.Sprintf("(new file of %s, not shown)\n", textutil.HumanBytes(fi.Size())), 0, true
	}
	b, err := readSameRegular(abs, fi, reviewMaxNewFile)
	if err != nil {
		return header + "(unreadable: " + err.Error() + ")\n", 0, true
	}
	if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 || !utf8.Valid(b) {
		return header + fmt.Sprintf("Binary files /dev/null and b/%s differ\n", rel), 0, true
	}
	if len(b) == 0 {
		return header, 0, false
	}
	text := string(b)
	noEOL := !strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var sb strings.Builder
	sb.WriteString(header)
	fmt.Fprintf(&sb, "--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", rel, len(lines))
	for _, l := range lines {
		sb.WriteString("+" + l + "\n")
	}
	if noEOL {
		sb.WriteString("\\ No newline at end of file\n")
	}
	return sb.String(), len(lines), false
}

// readSameRegular reads at most limit bytes of the file at abs, provided
// the file it opens is the one Lstat saw (want): a path swapped for a
// symlink or a FIFO between the two is refused, never followed.
func readSameRegular(abs string, want os.FileInfo, limit int64) ([]byte, error) {
	f, err := os.OpenFile(abs, os.O_RDONLY|nonBlockingOpen, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !got.Mode().IsRegular() || !os.SameFile(want, got) {
		return nil, errors.New("the file changed while it was being read")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("grew past %s while it was being read", textutil.HumanBytes(limit))
	}
	return b, nil
}

// reviewPageEnd picks the end of a page starting at off: the last file
// boundary within the page if one falls past its first third, else the last
// line boundary, else a UTF-8-safe hard cut.
func reviewPageEnd(s string, off, size int) int {
	if len(s)-off <= size {
		return len(s)
	}
	window := s[off : off+size]
	if i := strings.LastIndex(window, "\ndiff --git "); i > size/3 {
		return off + i + 1
	}
	if i := strings.LastIndexByte(window, '\n'); i > 0 {
		return off + i + 1
	}
	end := off + size
	for end > off && !utf8.RuneStart(s[end]) {
		end--
	}
	return end
}

func parseReviewCursor(c string) (int, string, bool) {
	rest, ok := strings.CutPrefix(c, "p")
	if !ok {
		return 0, "", false
	}
	o, dig, ok := strings.Cut(rest, ".")
	n, err := strconv.Atoi(o)
	if !ok || err != nil || n < 0 || dig == "" {
		return 0, "", false
	}
	return n, dig, true
}

// reviewPathspec validates a user path against root and returns a literal
// pathspec relative to root.
func reviewPathspec(root, p string) (string, error) {
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, filepath.FromSlash(p))
	}
	abs = filepath.Clean(abs)
	if !paths.IsWithin(root, abs) {
		return "", userErrorf("path %s is outside %s", p, root)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", userErrorf("path %s: %v", p, err)
	}
	return ":(literal)" + filepath.ToSlash(rel), nil
}

func splitNulStrings(b []byte) []string {
	var out []string
	for _, p := range bytes.Split(b, []byte{0}) {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func capStrings(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(append([]string{}, s[:n]...), fmt.Sprintf("+%d more", len(s)-n))
}

func shortOID(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

// --- config editor ----------------------------------------------------------------

// configTarget is a config file the editor may open, with its layer.
type configTarget struct {
	Path  string
	Layer string // workspace | global
}

// configTargets lists the files the policy editor may read and write: the
// workspace agy-x.toml (either location) and the global config files agy-x
// loads. Nothing else is reachable through the editor tools.
func configTargets(ws string) []configTarget {
	var out []configTarget
	if ws != "" {
		out = append(out,
			configTarget{filepath.Join(ws, paths.ConfigFileName), "workspace"},
			configTarget{filepath.Join(ws, paths.WorkspaceDirName, paths.ConfigFileName), "workspace"})
	}
	for _, p := range config.GlobalPaths() {
		out = append(out, configTarget{p, "global"})
	}
	return out
}

// resolveConfigTarget maps a path or file:// URI (default: the workspace
// config, else the global one in use) to an allowed config target. Paths
// are compared after resolving symlinks in the parent directory, so a link
// cannot smuggle another file in.
func resolveConfigTarget(ws, rawPath, uri string) (configTarget, error) {
	targets := configTargets(ws)
	if rawPath == "" && uri != "" {
		rawPath = uriToPath(uri)
	}
	if rawPath == "" {
		if ws != "" {
			return configTarget{config.WorkspacePath(ws), "workspace"}, nil
		}
		for _, tg := range targets {
			if _, err := os.Stat(tg.Path); err == nil {
				return tg, nil
			}
		}
		if len(targets) == 0 {
			return configTarget{}, userErrorf("no config location is available")
		}
		return targets[0], nil
	}
	abs, err := filepath.Abs(paths.ExpandHome(rawPath))
	if err != nil {
		return configTarget{}, userErrorf("path %s: %v", rawPath, err)
	}
	want := canonicalFilePath(abs)
	for _, tg := range targets {
		if canonicalFilePath(tg.Path) == want {
			return configTarget{Path: tg.Path, Layer: tg.Layer}, nil
		}
	}
	return configTarget{}, userErrorf("%s is not an agy-x config file in use here; the policy editor opens %s", rawPath, describeTargets(targets))
}

func canonicalFilePath(p string) string {
	p = filepath.Clean(p)
	dir, base := filepath.Split(p)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
	}
	return filepath.Join(dir, base)
}

func describeTargets(ts []configTarget) string {
	var s []string
	for _, t := range ts {
		s = append(s, t.Path)
	}
	return strings.Join(s, ", ")
}

// configState is the editor's view of one file.
type configState struct {
	*config.FileState
	Layer   string `json:"layer"`
	Trusted bool   `json:"trusted"`
}

func readConfigState(tg configTarget) (*configState, error) {
	fs, err := config.ReadFileState(tg.Path)
	if err != nil {
		return nil, err
	}
	trusted := tg.Layer != "workspace" || !fs.Exists || config.IsTrusted(tg.Path, []byte(fs.Content))
	return &configState{FileState: fs, Layer: tg.Layer, Trusted: trusted}, nil
}

func (d *Daemon) toolConfigView(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		URI  string `json:"uri"`
		Path string `json:"path"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	tg, err := resolveConfigTarget(t.Workspace, a.Path, a.URI)
	if err != nil {
		return nil, err
	}
	st, err := readConfigState(tg)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf("Opened the agy-x policy editor for %s (%s config", st.Path, st.Layer)
	switch {
	case !st.Exists:
		text += ", not created yet"
	case !st.Trusted:
		text += ", not trusted: its settings are ignored until the user saves it from the editor or runs `agy-x ctl trust`"
	}
	text += fmt.Sprintf(", %d issue(s)).", len(st.Issues))
	return result(text, "config", t.Workspace, st), nil
}

func (d *Daemon) toolConfigRead(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Path string `json:"path"`
		URI  string `json:"uri"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	tg, err := resolveConfigTarget(t.Workspace, a.Path, a.URI)
	if err != nil {
		return nil, err
	}
	st, err := readConfigState(tg)
	if err != nil {
		return nil, err
	}
	return result(fmt.Sprintf("%s: %d issue(s)", st.Path, len(st.Issues)), "config", t.Workspace, st), nil
}

func (d *Daemon) toolConfigValidate(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Path    string          `json:"path"`
		Content *string         `json:"content"`
		Edits   []config.Edit   `json:"edits"`
		Extra   json.RawMessage `json:"-"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	tg, err := resolveConfigTarget(t.Workspace, a.Path, "")
	if err != nil {
		return nil, err
	}
	var content []byte
	switch {
	case a.Content != nil:
		content = []byte(*a.Content)
	default:
		cur, err := os.ReadFile(tg.Path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if content, err = config.ApplyEdits(cur, a.Edits); err != nil {
			return errorResultData(err.Error(), "config", t.Workspace, map[string]any{"path": tg.Path, "valid": false, "error": err.Error()}), nil
		}
	}
	l, err := config.LoadBytes(tg.Path, content)
	if err != nil {
		return errorResultData(err.Error(), "config", t.Workspace, map[string]any{"path": tg.Path, "valid": false, "error": err.Error()}), nil
	}
	errs := 0
	for _, is := range l.Issues {
		if is.Severity == "error" {
			errs++
		}
	}
	data := map[string]any{"path": tg.Path, "valid": errs == 0, "issues": l.Issues, "content": string(content), "hash": textutil.ShortHash(string(content))}
	return result(fmt.Sprintf("%s: %d issue(s), %d error(s)", tg.Path, len(l.Issues), errs), "config", t.Workspace, data), nil
}

// toolConfigWrite saves structured edits from the policy editor. The edits
// must validate without errors. Saving a workspace config from the editor is
// the user's explicit review of its full content, so the result is trusted
// (the same as `agy-x ctl trust`), and the save is recorded as an alert.
// Sandboxed processes cannot reach this tool (it is not read-only).
func (d *Daemon) toolConfigWrite(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	if t.Client != "app" && t.Client != "ctl" {
		return nil, userErrorf("app_config_write is only available to the agy-x policy editor")
	}
	var a struct {
		Path     string        `json:"path"`
		BaseHash string        `json:"base_hash"`
		Edits    []config.Edit `json:"edits"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if len(a.Edits) == 0 {
		return nil, userErrorf("no edits")
	}
	tg, err := resolveConfigTarget(t.Workspace, a.Path, "")
	if err != nil {
		return nil, err
	}
	cur, err := os.ReadFile(tg.Path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// The editor must say which content it edited: without base_hash an edit
	// would apply to (and trust) whatever is on disk now, possibly content
	// the user never saw.
	if exists && a.BaseHash == "" {
		return nil, userErrorf("base_hash is required to edit an existing file (the hash app_config_read returned)")
	}
	if a.BaseHash != "" && (!exists || textutil.ShortHash(string(cur)) != a.BaseHash) {
		st, _ := readConfigState(tg)
		return errorResultData("the file changed on disk since the editor loaded it; reload and reapply the edits", "config", t.Workspace,
			map[string]any{"conflict": true, "current": st}), nil
	}
	proposed := cur
	if len(proposed) == 0 {
		proposed = []byte(config.NewFileHeader)
	}
	next, err := config.ApplyEdits(proposed, a.Edits)
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	l, err := config.LoadBytes(tg.Path, next)
	if err != nil {
		return nil, userErrorf("%v", err)
	}
	var errs []config.Issue
	for _, is := range l.Issues {
		if is.Severity == "error" {
			errs = append(errs, is)
		}
	}
	if len(errs) > 0 {
		return errorResultData(fmt.Sprintf("not saved: %d error(s), first: %s", len(errs), errs[0]), "config", t.Workspace,
			map[string]any{"issues": l.Issues}), nil
	}
	base := ""
	if exists {
		base = textutil.ShortHash(string(cur))
	}
	fs, err := config.WriteBytes(tg.Path, base, next)
	if errors.Is(err, config.ErrConflict) {
		return errorResultData("the file changed on disk while saving; reload and reapply the edits", "config", t.Workspace, map[string]any{"conflict": true}), nil
	}
	if err != nil {
		return nil, err
	}
	trusted := tg.Layer != "workspace"
	if tg.Layer == "workspace" {
		// Trust exactly the bytes that were validated and written.
		if _, err := config.Trust(tg.Path, next); err != nil {
			d.log.Warn("trust after editor save failed", "path", tg.Path, "err", err)
		} else {
			trusted = true
		}
	}
	_ = state.AppendAlert(d.layout.State, state.Alert{At: time.Now().UnixMilli(), Source: "config",
		Message: fmt.Sprintf("%s saved from the agy-x policy editor (%d edit(s), hash %s)", tg.Path, len(a.Edits), fs.Hash)})
	if t.Workspace != "" {
		d.cfgs.Invalidate(t.Workspace)
	}
	d.dropEngines()
	st := &configState{FileState: fs, Layer: tg.Layer, Trusted: trusted}
	return result(fmt.Sprintf("Saved %s (%d edit(s)).", tg.Path, len(a.Edits)), "config", t.Workspace, st), nil
}

// dropEngines discards compiled policy engines so the next decision uses the
// saved config.
func (d *Daemon) dropEngines() {
	d.sub.enginesMu.Lock()
	d.sub.engines = map[string]*policy.Engine{}
	d.sub.enginesMu.Unlock()
}

// --- app_logs_page -------------------------------------------------------------

const (
	logChunk     = 64 << 10
	logLineCap   = 4 << 10
	logGenerates = 4 // daemon.log plus .1 … .3
)

type logEntry struct {
	Time    string         `json:"time"`
	Level   string         `json:"level"`
	Message string         `json:"msg"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Raw     string         `json:"raw,omitempty"` // a line that is not JSON
}

// toolLogsPage pages the daemon log newest first. The cursor names a log
// generation and a byte offset in it, plus the generation's first-line
// signature, so a rotation between pages moves the cursor to the renamed
// file instead of skipping or repeating lines.
func (d *Daemon) toolLogsPage(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
		Level  string `json:"level"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	limit := clampLimit(a.Limit, 100, 500)
	minLevel := logRank(a.Level)
	gen, off, sig := 0, int64(-1), ""
	if a.Cursor != "" {
		var ok bool
		if gen, off, sig, ok = parseLogCursor(a.Cursor); !ok {
			return nil, userErrorf("invalid cursor %q", a.Cursor)
		}
		// Follow the file if it was rotated since the cursor was issued.
		found := false
		for g := gen; g < logGenerates; g++ {
			if logSignature(d.logPath(g)) == sig {
				gen, found = g, true
				break
			}
		}
		if !found {
			return result("The log rotated past this page; start again without a cursor.", "logs", t.Workspace,
				map[string]any{"entries": []logEntry{}, "nextCursor": "", "expired": true, "path": d.layout.DaemonLog}), nil
		}
	}
	var entries []logEntry
	next := ""
	for gen < logGenerates && len(entries) < limit {
		path := d.logPath(gen)
		lines, start, err := readLinesBackward(path, off, limit-len(entries), func(line string) bool {
			e := parseLogLine(line)
			return logRank(e.Level) >= minLevel
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, l := range lines {
			entries = append(entries, parseLogLine(l))
		}
		if start > 0 {
			next = fmt.Sprintf("g%d.%d.%s", gen, start, logSignature(path))
			break
		}
		gen++
		off = -1
		if gen < logGenerates && len(entries) >= limit {
			if _, err := os.Stat(d.logPath(gen)); err == nil {
				next = fmt.Sprintf("g%d.%d.%s", gen, -1, logSignature(d.logPath(gen)))
			}
		}
	}
	data := map[string]any{"entries": entries, "nextCursor": next, "path": d.layout.DaemonLog}
	return result(fmt.Sprintf("%d log entries", len(entries)), "logs", t.Workspace, data), nil
}

func (d *Daemon) logPath(gen int) string {
	if gen == 0 {
		return d.layout.DaemonLog
	}
	return fmt.Sprintf("%s.%d", d.layout.DaemonLog, gen)
}

func parseLogCursor(c string) (int, int64, string, bool) {
	rest, ok := strings.CutPrefix(c, "g")
	if !ok {
		return 0, 0, "", false
	}
	parts := strings.SplitN(rest, ".", 3)
	if len(parts) != 3 {
		return 0, 0, "", false
	}
	g, err1 := strconv.Atoi(parts[0])
	o, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || g < 0 || g >= logGenerates || o < -1 {
		return 0, 0, "", false
	}
	return g, o, parts[2], true
}

// logSignature identifies a log generation by its first line, which stays
// with the file across renames.
func logSignature(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "none"
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, 512))
	line, _ := r.ReadString('\n')
	return textutil.ShortHash(line)[:8]
}

// readLinesBackward returns up to n lines that keep accepts, newest first,
// reading backwards from end (-1 = end of file). It also returns the offset
// of the oldest line returned when n lines were found before the file start
// (the end for the next page), or 0 when it reached the start of the file.
func readLinesBackward(path string, end int64, n int, keep func(string) bool) ([]string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if end < 0 || end > fi.Size() {
		end = fi.Size()
	}
	var out []string
	var carry []byte // the earliest, possibly partial, line of the previous chunk
	pos := end
	for pos > 0 {
		size := min(int64(logChunk), pos)
		chunk := make([]byte, size, size+int64(len(carry)))
		if _, err := f.ReadAt(chunk, pos-size); err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		pos -= size
		buf := append(chunk, carry...)
		lines := bytes.Split(buf, []byte{'\n'})
		starts := make([]int64, len(lines))
		o := pos
		for j, l := range lines {
			starts[j] = o
			o += int64(len(l)) + 1
		}
		// lines[0] may continue in the previous chunk; it is kept for the
		// next round, except at the start of the file.
		first := 1
		if pos == 0 {
			first = 0
		}
		for i := len(lines) - 1; i >= first; i-- {
			l := lines[i]
			if len(bytes.TrimSpace(l)) == 0 || !keep(string(l)) {
				continue
			}
			out = append(out, string(l))
			if len(out) == n {
				return out, starts[i], nil
			}
		}
		carry = append([]byte(nil), lines[0]...)
	}
	return out, 0, nil
}

func parseLogLine(line string) logEntry {
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return logEntry{Level: "INFO", Raw: textutil.Truncate(line, logLineCap)}
	}
	e := logEntry{}
	if v, ok := m["time"].(string); ok {
		e.Time = v
	}
	if v, ok := m["level"].(string); ok {
		e.Level = v
	}
	if v, ok := m["msg"].(string); ok {
		e.Message = textutil.Truncate(v, logLineCap)
	}
	delete(m, "time")
	delete(m, "level")
	delete(m, "msg")
	if len(m) > 0 {
		for k, v := range m {
			if s, ok := v.(string); ok && len(s) > logLineCap {
				m[k] = textutil.Truncate(s, logLineCap)
			}
		}
		e.Attrs = m
	}
	return e
}

func logRank(level string) int {
	switch strings.ToLower(level) {
	case "debug":
		return 0
	case "", "info":
		return 1
	case "warn", "warning":
		return 2
	case "error":
		return 3
	}
	return 1
}

// --- x_dashboard ------------------------------------------------------------------

func (d *Daemon) toolDashboard(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Tab string `json:"tab"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	tab := a.Tab
	if tab == "" {
		tab = "worktrees"
	}
	db := d.store.DB()
	counts := map[string]map[string]int{"worktrees": {}, "memory": {}}
	count := func(kind, q string, args ...any) error {
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				return err
			}
			counts[kind][k] = n
		}
		return rows.Err()
	}
	if t.Workspace != "" {
		if err := count("worktrees", `SELECT status, COUNT(*) FROM worktrees WHERE workspace_root=? AND status<>'removed' GROUP BY status`, t.Workspace); err != nil {
			return nil, err
		}
		if err := count("memory", `SELECT status, COUNT(*) FROM memories WHERE workspace_root=? GROUP BY status`, t.Workspace); err != nil {
			return nil, err
		}
	}
	var staged int
	if t.Workspace != "" {
		_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_staging WHERE workspace_root=? AND processed_at IS NULL`, t.Workspace).Scan(&staged)
	}
	counts["memory"]["staged"] = staged
	parts := []string{}
	if n := sumCounts(counts["worktrees"]); n > 0 {
		parts = append(parts, fmt.Sprintf("%d worktree(s)", n))
	}
	if n := sumCounts(counts["memory"]); n > 0 {
		parts = append(parts, fmt.Sprintf("%d memory item(s)", n))
	}
	text := "Opened the agy-x dashboard on the " + tab + " tab"
	if len(parts) > 0 {
		text += " (" + strings.Join(parts, ", ") + ")"
	}
	return result(text+".", "dashboard", t.Workspace, map[string]any{"tab": tab, "counts": counts}), nil
}

func sumCounts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
