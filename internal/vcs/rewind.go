package vcs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
)

// RewindOpts controls Rewind.
type RewindOpts struct {
	Paths          []string // subset (workspace-relative); empty = everything
	DryRun         bool
	ConversationID string // attributed safety checkpoint
	// ExtraBlobs were captured (CaptureFiles) after the target checkpoint and
	// recorded against it by the daemon; restored after the tree for paths
	// absent from the target tree, with the same boundary checks. Blobs in
	// the checkpoint's own trailer take precedence; among ExtraBlobs the
	// first entry for a path wins (pass them in capture order).
	ExtraBlobs []PathBlob
}

// SkippedPath is a path Rewind refused or failed to restore or remove.
type SkippedPath struct {
	Path   string
	Reason string
}

// RewindResult reports what Rewind changed (or, with DryRun, would change).
type RewindResult struct {
	Target    string
	SafetyID  string   // checkpoint taken just before rewinding (rewind is reversible)
	Restored  []string // written from the target tree or captured blobs
	Removed   []string // present now, absent in target (never touches ignored files unless captured)
	Unchanged int
	Skipped   []SkippedPath // unsafe or conflicting entries, with the reason
}

type writeOp struct {
	path, oid, mode string
	srcPresent      bool // the current entry at path is recorded in the safety tree
	linkTarget      string
}

type rewindPlan struct {
	removals  []string        // safety-tree entries absent from the target, deepest first
	removal   map[string]bool // set of removals
	writes    []*writeOp      // sorted by path
	ancRemove map[string]bool // untracked non-directories blocking a parent directory
	overwrite map[string]bool // untracked files/links at a write destination
	dirRemove map[string]bool // directories occupying a write destination
	dirFiles  map[string][]string
	capture   []string // untracked entries to capture before they are replaced
	skipped   []SkippedPath
	unchanged int
}

func (p *rewindPlan) skip(path, reason string) {
	p.skipped = append(p.skipped, SkippedPath{Path: path, Reason: reason})
}

// Rewind restores the workspace to checkpoint id: safety checkpoint first,
// then the target tree is compared with the safety tree, files added since
// are removed, changed files are written from the target tree, and captured
// blobs are restored. Blob contents stream from `git cat-file --batch`;
// every write is boundary-checked (each parent a real directory, the
// resolved parent inside the workspace), written to a temp file, fsynced and
// renamed over the destination, so an existing symlink is replaced and never
// followed. Symlinks are created only when their target stays inside the
// workspace. Untracked (ignored) entries that have to be replaced are
// captured into the safety checkpoint first, so rewinding to SafetyID undoes
// the rewind completely.
func (s *Shadow) Rewind(ctx context.Context, id string, o RewindOpts) (*RewindResult, error) {
	filter, err := s.normalizeFilter(o.Paths)
	if err != nil {
		return nil, err
	}
	extras, err := normalizeBlobs(o.ExtraBlobs)
	if err != nil {
		return nil, err
	}
	target, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !o.DryRun {
		if err := s.anchorCaptures(ctx); err != nil {
			return nil, err
		}
	}
	safetyTree, warnings, err := s.snapshotTree(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := s.planRewind(ctx, target, safetyTree, filter, extras)
	if err != nil {
		return nil, err
	}
	res := &RewindResult{Target: target.ID, Unchanged: plan.unchanged, Skipped: plan.skipped}
	if o.DryRun {
		for _, op := range plan.writes {
			res.Restored = append(res.Restored, op.path)
		}
		res.Removed = plan.previewRemoved()
		sortResult(res)
		return res, nil
	}
	var safetyBlobs []PathBlob
	if len(plan.capture) > 0 {
		if safetyBlobs, err = s.CaptureFiles(plan.capture, ReasonPreWrite); err != nil {
			return nil, fmt.Errorf("vcs: rewind: capture entries about to be replaced: %w", err)
		}
	}
	safety, err := s.commitLocked(ctx, safetyTree, CheckpointOpts{
		ConversationID: o.ConversationID,
		Kind:           KindRewindSafety,
		Label:          "before rewind to " + shortID(target.ID),
	}, safetyBlobs, warnings)
	if err != nil {
		return nil, err
	}
	res.SafetyID = safety.ID
	if err := s.applyPlan(ctx, plan, res); err != nil {
		return res, err
	}
	sortResult(res)
	return res, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func sortResult(r *RewindResult) {
	sort.Strings(r.Restored)
	sort.Strings(r.Removed)
	sort.SliceStable(r.Skipped, func(i, j int) bool { return r.Skipped[i].Path < r.Skipped[j].Path })
}

func (p *rewindPlan) previewRemoved() []string {
	seen := map[string]bool{}
	var out []string
	add := func(x string) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	for _, r := range p.removals {
		add(r)
	}
	for a := range p.ancRemove {
		add(a)
	}
	for _, files := range p.dirFiles {
		for _, f := range files {
			add(f)
		}
	}
	return out
}

type rawChange struct {
	srcMode, dstMode, dstOID, status, path string
}

// diffTrees streams `git diff-tree -r` between the safety and target trees.
func (s *Shadow) diffTrees(ctx context.Context, from, to string, filter []string) ([]rawChange, error) {
	if from == to {
		return nil, nil
	}
	args := []string{"diff-tree", "-r", "-z", "--no-renames", "--no-ext-diff", from, to}
	if len(filter) > 0 {
		args = append(append(args, "--"), literalPathspecs(filter)...)
	}
	var out []rawChange
	err := s.stream(ctx, args, func(r *bufio.Reader) error {
		for {
			hdr, err := readNulToken(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			p, err := readNulToken(r)
			if err != nil {
				return fmt.Errorf("vcs: malformed diff-tree output: %w", err)
			}
			f := strings.Fields(strings.TrimPrefix(hdr, ":"))
			if len(f) != 5 || !strings.HasPrefix(hdr, ":") {
				return fmt.Errorf("vcs: malformed diff-tree record %q", hdr)
			}
			out = append(out, rawChange{srcMode: f[0], dstMode: f[1], dstOID: f[3], status: f[4][:1], path: p})
		}
	})
	return out, err
}

// lsTree streams every entry of tree (recursively).
func (s *Shadow) lsTree(ctx context.Context, tree string, fn func(mode, typ, oid, path string)) error {
	return s.stream(ctx, []string{"ls-tree", "-r", "-z", "--full-tree", tree}, func(r *bufio.Reader) error {
		for {
			rec, err := readNulToken(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			meta, p, ok := strings.Cut(rec, "\t")
			f := strings.Fields(meta)
			if !ok || len(f) != 3 {
				return fmt.Errorf("vcs: malformed ls-tree record %q", rec)
			}
			fn(f[0], f[1], f[2], p)
		}
	})
}

func normMode(m string) string {
	switch m {
	case ModeExec, ModeSymlink, modeGitlink:
		return m
	}
	return ModeFile
}

func sameBlob(a fileBlob, oid, mode string) bool {
	if a.OID != oid {
		return false
	}
	if isWindows && a.Mode != ModeSymlink && mode != ModeSymlink {
		return true // the exec bit is not tracked on Windows
	}
	return a.Mode == mode
}

func (s *Shadow) planRewind(ctx context.Context, target *Checkpoint, safetyTree string, filter []string, extras []PathBlob) (*rewindPlan, error) {
	p := &rewindPlan{
		removal:   map[string]bool{},
		ancRemove: map[string]bool{},
		overwrite: map[string]bool{},
		dirRemove: map[string]bool{},
		dirFiles:  map[string][]string{},
	}
	changes, err := s.diffTrees(ctx, safetyTree, target.Tree, filter)
	if err != nil {
		return nil, err
	}
	writes := map[string]*writeOp{}
	changedTarget := 0
	for _, c := range changes {
		if !matchFilter(c.path, filter) {
			continue
		}
		if c.status == "D" {
			if c.srcMode != modeGitlink && validTreePath(c.path) == nil {
				p.removal[c.path] = true
			}
			continue
		}
		if err := validTreePath(c.path); err != nil {
			p.skip(c.path, err.Error())
			continue
		}
		if c.dstMode == modeGitlink {
			if c.status != "A" {
				p.skip(c.path, "nested repositories (gitlinks) are not restored")
			}
			continue
		}
		changedTarget++
		if c.srcMode == modeGitlink {
			p.skip(c.path, "a nested git repository occupies this path")
			continue
		}
		writes[c.path] = &writeOp{path: c.path, oid: c.dstOID, mode: normMode(c.dstMode), srcPresent: c.status != "A"}
	}

	// Captured blobs: the checkpoint's own trailer first, then ExtraBlobs.
	var cands []PathBlob
	candSet := map[string]bool{}
	for _, b := range append(append([]PathBlob{}, target.Blobs...), extras...) {
		if !matchFilter(b.Path, filter) || candSet[b.Path] {
			continue
		}
		if err := validTreePath(b.Path); err != nil {
			p.skip(b.Path, err.Error())
			continue
		}
		if !validBlobMode(b.Mode) || !isHexOID(b.OID) {
			p.skip(b.Path, "invalid captured blob")
			continue
		}
		candSet[b.Path] = true
		cands = append(cands, b)
	}
	candAnc := map[string]bool{}
	for _, b := range cands {
		for _, a := range ancestors(b.Path) {
			candAnc[a] = true
		}
	}
	inTree := map[string]bool{}   // blob path is a file or directory in the target tree
	treeFile := map[string]bool{} // target tree file that is an ancestor of a blob path
	total := 0
	err = s.lsTree(ctx, target.Tree, func(mode, typ, oid, p string) {
		if len(candSet) > 0 {
			if candSet[p] {
				inTree[p] = true
			}
			if candAnc[p] {
				treeFile[p] = true
			}
			for _, a := range ancestors(p) {
				if candSet[a] {
					inTree[a] = true
				}
			}
		}
		if typ == "blob" && matchFilter(p, filter) && validTreePath(p) == nil {
			total++
		}
	})
	if err != nil {
		return nil, err
	}
	p.unchanged = total - changedTarget

	chosen := map[string]bool{}
	chosenAnc := map[string]bool{}
	for _, b := range cands {
		if inTree[b.Path] {
			continue // the tree version wins
		}
		conflict := chosenAnc[b.Path]
		for _, a := range ancestors(b.Path) {
			if treeFile[a] {
				p.skip(b.Path, "the checkpoint has a file at parent "+a)
				conflict = true
				break
			}
			if chosen[a] {
				conflict = true
			}
		}
		if conflict {
			if !p.hasSkip(b.Path) {
				p.skip(b.Path, "conflicts with another captured path")
			}
			continue
		}
		var (
			cur     fileBlob
			exists  bool
			readErr error
		)
		if s.checkRealParents(b.Path) == nil {
			cur, exists, readErr = s.blobOfPath(s.absPath(b.Path), false)
		}
		if readErr != nil {
			err := readErr
			p.skip(b.Path, "cannot read the current file: "+err.Error())
			continue
		}
		if exists && sameBlob(cur, b.OID, b.Mode) {
			p.unchanged++
			delete(p.removal, b.Path)
			continue
		}
		chosen[b.Path] = true
		for _, a := range ancestors(b.Path) {
			chosenAnc[a] = true
		}
		op := &writeOp{path: b.Path, oid: b.OID, mode: b.Mode}
		if p.removal[b.Path] {
			delete(p.removal, b.Path)
			op.srcPresent = true
		}
		writes[b.Path] = op
	}

	ordered := make([]*writeOp, 0, len(writes))
	for _, op := range writes {
		ordered = append(ordered, op)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].path < ordered[j].path })

	if err := s.resolveLinks(ctx, p, ordered); err != nil {
		return nil, err
	}
	for _, op := range ordered {
		if op.mode == ModeSymlink && op.linkTarget == "" {
			continue // rejected by resolveLinks
		}
		if reason := s.planDisplacement(op, p); reason != "" {
			p.skip(op.path, reason)
			continue
		}
		p.writes = append(p.writes, op)
	}

	for r := range p.removal {
		p.removals = append(p.removals, r)
	}
	sort.Slice(p.removals, func(i, j int) bool {
		di, dj := strings.Count(p.removals[i], "/"), strings.Count(p.removals[j], "/")
		if di != dj {
			return di > dj
		}
		return p.removals[i] > p.removals[j]
	})
	sort.Strings(p.capture)
	return p, nil
}

func (p *rewindPlan) hasSkip(path string) bool {
	for _, s := range p.skipped {
		if s.Path == path {
			return true
		}
	}
	return false
}

const maxLinkTarget = 4096

// resolveLinks reads the targets of symlink writes and rejects unsafe ones.
func (s *Shadow) resolveLinks(ctx context.Context, p *rewindPlan, ops []*writeOp) error {
	var links []*writeOp
	for _, op := range ops {
		if op.mode == ModeSymlink {
			if !s.symlinks {
				p.skip(op.path, "symlinks cannot be created on this system")
				continue
			}
			links = append(links, op)
		}
	}
	if len(links) == 0 {
		return nil
	}
	oids := make([]string, len(links))
	for i, op := range links {
		oids[i] = op.oid
	}
	b, err := s.openBlobBatch(ctx, oids)
	if err != nil {
		return err
	}
	for _, op := range links {
		r, size, err := b.next(op.oid)
		if err != nil {
			if errors.Is(err, errObjectUnusable) {
				p.skip(op.path, err.Error())
				continue
			}
			b.abort()
			return err
		}
		if size > maxLinkTarget {
			p.skip(op.path, "symlink target too long")
			continue
		}
		data, err := io.ReadAll(r)
		if err != nil {
			b.abort()
			return err
		}
		if reason := s.linkTargetUnsafe(op.path, string(data)); reason != "" {
			p.skip(op.path, reason)
			continue
		}
		op.linkTarget = string(data)
	}
	return b.close()
}

// linkTargetUnsafe returns why a symlink at linkRel pointing to target must
// not be created ("" when it is safe): the target, lexically and after
// resolving existing symlinks, has to stay inside the workspace and outside
// .git and .agy-x.
func (s *Shadow) linkTargetUnsafe(linkRel, target string) string {
	if target == "" || strings.ContainsRune(target, 0) {
		return "invalid symlink target"
	}
	t := target
	if isWindows {
		t = filepath.FromSlash(t)
		vol := filepath.VolumeName(t)
		if (vol != "" && !filepath.IsAbs(t)) || (vol == "" && len(t) > 0 && os.IsPathSeparator(t[0])) {
			return "symlink target is drive-relative"
		}
	}
	var joined string
	if filepath.IsAbs(t) {
		joined = filepath.Clean(t)
	} else {
		joined = filepath.Join(s.ws, filepath.FromSlash(path.Dir(linkRel)), t)
	}
	if !paths.IsWithin(s.ws, joined) {
		return "symlink target " + target + " escapes the workspace"
	}
	if rel, err := filepath.Rel(s.ws, joined); err == nil && rel != "." {
		for i, c := range strings.Split(filepath.ToSlash(rel), "/") {
			if isDotGit(c, isWindows) || (i == 0 && isStateDir(c, isWindows)) {
				return "symlink target " + target + " points into .git or .agy-x"
			}
		}
	}
	real, err := evalExisting(joined)
	if err != nil {
		return "cannot resolve symlink target: " + err.Error()
	}
	if !paths.IsWithin(s.ws, real) {
		return "symlink target " + target + " resolves outside the workspace"
	}
	return ""
}

// planDisplacement inspects what currently occupies op's destination and
// parents, records untracked entries that must be captured, and returns a
// non-empty reason when the write has to be skipped.
func (s *Shadow) planDisplacement(op *writeOp, p *rewindPlan) string {
	for _, a := range ancestors(op.path) {
		fi, err := os.Lstat(s.absPath(a))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || isNotDirErr(err) {
				return "" // the rest of the path is created fresh
			}
			return "cannot inspect parent " + a + ": " + err.Error()
		}
		if fi.IsDir() {
			continue
		}
		// A file or symlink sits where a directory is needed. It is replaced
		// by a directory, so whatever the destination resolves to through
		// it now is irrelevant (and must not be inspected: a symlinked
		// parent would point outside the workspace).
		if p.removal[a] || p.ancRemove[a] {
			return ""
		}
		if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
			return "parent " + a + " is a special file"
		}
		p.ancRemove[a] = true
		p.capture = append(p.capture, a)
		return ""
	}
	fi, err := os.Lstat(s.absPath(op.path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || isNotDirErr(err) {
			return ""
		}
		return "cannot inspect destination: " + err.Error()
	}
	switch {
	case fi.IsDir():
		if p.dirRemove[op.path] {
			return ""
		}
		files, reason := s.dirContents(op.path)
		if reason != "" {
			return reason
		}
		p.dirRemove[op.path] = true
		var captured []string
		for _, f := range files {
			if !p.removal[f] {
				p.capture = append(p.capture, f)
				captured = append(captured, f)
			}
		}
		p.dirFiles[op.path] = captured
	case fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0:
		if op.srcPresent || p.overwrite[op.path] {
			return ""
		}
		p.overwrite[op.path] = true
		p.capture = append(p.capture, op.path)
	default:
		return "destination is a special file"
	}
	return ""
}

// dirContents lists the files and symlinks below the directory rel; it
// refuses directories holding a nested repository or too many entries.
func (s *Shadow) dirContents(rel string) ([]string, string) {
	var files []string
	reason := ""
	err := filepath.WalkDir(s.absPath(rel), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.EqualFold(d.Name(), ".git") {
			reason = "a nested git repository occupies this path"
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			reason = "a special file inside the directory occupying this path"
			return filepath.SkipAll
		}
		r, err := filepath.Rel(s.ws, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(r))
		if len(files) > s.maxCaptureFiles {
			reason = "the directory occupying this path is too large to capture"
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && reason == "" {
		reason = "cannot inspect the directory occupying this path: " + err.Error()
	}
	return files, reason
}

// applyPlan performs removals, then writes, then validates created symlinks
// and prunes directories emptied by removals.
func (s *Shadow) applyPlan(ctx context.Context, p *rewindPlan, res *RewindResult) error {
	reported := map[string]bool{}
	addRemoved := func(r string) {
		if !reported[r] {
			reported[r] = true
			res.Removed = append(res.Removed, r)
		}
	}
	for _, rel := range p.removals {
		removed, err := s.removeEntry(rel)
		if err != nil {
			res.Skipped = append(res.Skipped, SkippedPath{Path: rel, Reason: err.Error()})
			continue
		}
		if removed {
			addRemoved(rel)
		}
	}

	var fileOIDs []string
	for _, op := range p.writes {
		if op.mode != ModeSymlink {
			fileOIDs = append(fileOIDs, op.oid)
		}
	}
	var batch *blobBatch
	if len(fileOIDs) > 0 {
		var err error
		if batch, err = s.openBlobBatch(ctx, fileOIDs); err != nil {
			return err
		}
	}
	var links []*writeOp
	for _, op := range p.writes {
		var content io.Reader
		var size int64
		if op.mode != ModeSymlink {
			r, n, err := batch.next(op.oid)
			if err != nil {
				if errors.Is(err, errObjectUnusable) {
					res.Skipped = append(res.Skipped, SkippedPath{Path: op.path, Reason: err.Error()})
					continue
				}
				batch.abort()
				return fmt.Errorf("vcs: rewind: read %s: %w", op.path, err)
			}
			content, size = r, n
		}
		if err := ctx.Err(); err != nil {
			if batch != nil {
				batch.abort()
			}
			return err
		}
		if err := s.writeEntry(op, content, size, p, addRemoved); err != nil {
			res.Skipped = append(res.Skipped, SkippedPath{Path: op.path, Reason: err.Error()})
			continue
		}
		res.Restored = append(res.Restored, op.path)
		if op.mode == ModeSymlink {
			links = append(links, op)
		}
	}
	if batch != nil {
		if err := batch.close(); err != nil {
			return fmt.Errorf("vcs: rewind: %w", err)
		}
	}

	// A link checked before the writes may resolve differently now that
	// other links and directories exist; re-check and drop unsafe ones.
	for _, op := range links {
		if reason := s.linkTargetUnsafe(op.path, op.linkTarget); reason != "" {
			if err := os.Remove(s.absPath(op.path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("vcs: rewind: remove unsafe symlink %s: %w", op.path, err)
			}
			res.Restored = removeString(res.Restored, op.path)
			res.Skipped = append(res.Skipped, SkippedPath{Path: op.path, Reason: reason})
		}
	}

	s.pruneEmptyDirs(res.Removed)
	return nil
}

func removeString(list []string, x string) []string {
	out := list[:0]
	for _, v := range list {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

// checkRealParents verifies every ancestor of rel is a real directory.
func (s *Shadow) checkRealParents(rel string) error {
	for _, a := range ancestors(rel) {
		fi, err := os.Lstat(s.absPath(a))
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("parent %s is not a directory", a)
		}
	}
	return nil
}

// removeEntry deletes a tracked file or symlink (never a directory, never
// through a symlinked parent). removed=false when it was already gone.
func (s *Shadow) removeEntry(rel string) (bool, error) {
	if err := s.checkRealParents(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	abs := s.absPath(rel)
	fi, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if fi.IsDir() {
		return false, errors.New("path is now a directory")
	}
	if err := os.Remove(abs); err != nil {
		return false, err
	}
	return true, nil
}

// prepareParent creates the parent directories of rel, removing untracked
// files or symlinks that were captured for that purpose, and verifies the
// resolved parent lies inside the workspace.
func (s *Shadow) prepareParent(rel string, p *rewindPlan, addRemoved func(string)) (string, error) {
	for _, a := range ancestors(rel) {
		abs := s.absPath(a)
		fi, err := os.Lstat(abs)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(abs, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
			if fi, err = os.Lstat(abs); err != nil {
				return "", err
			}
			if !fi.IsDir() {
				return "", fmt.Errorf("parent %s is not a directory", a)
			}
		case err != nil:
			return "", err
		case fi.IsDir():
		case p.removal[a] || p.ancRemove[a]:
			if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
				return "", fmt.Errorf("parent %s is a special file", a)
			}
			if err := os.Remove(abs); err != nil {
				return "", err
			}
			addRemoved(a)
			if err := os.Mkdir(abs, 0o755); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("parent %s is not a directory", a)
		}
	}
	parent := filepath.Dir(s.absPath(rel))
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	if !paths.IsWithin(s.ws, real) {
		return "", fmt.Errorf("parent resolves outside the workspace (%s)", real)
	}
	if paths.IsWithin(filepath.Join(s.ws, paths.WorkspaceDirName), real) {
		return "", errors.New("parent resolves into the .agy-x state directory")
	}
	return parent, nil
}

func (s *Shadow) writeEntry(op *writeOp, content io.Reader, size int64, p *rewindPlan, addRemoved func(string)) error {
	parent, err := s.prepareParent(op.path, p, addRemoved)
	if err != nil {
		return err
	}
	abs := s.absPath(op.path)
	var existing os.FileInfo
	fi, err := os.Lstat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case fi.IsDir():
		if !p.dirRemove[op.path] {
			return errors.New("destination is a directory")
		}
		if _, reason := s.dirContents(op.path); reason != "" {
			return errors.New(reason)
		}
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
		for _, f := range p.dirFiles[op.path] {
			addRemoved(f)
		}
	case fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0:
		if !op.srcPresent && !p.overwrite[op.path] {
			return errors.New("destination appeared during the rewind")
		}
		existing = fi
	default:
		return errors.New("destination is a special file")
	}
	if op.mode == ModeSymlink {
		return writeSymlinkAtomic(parent, abs, op.linkTarget)
	}
	return writeFileAtomic(parent, abs, content, size, existing, op.mode == ModeExec)
}

// restorePerm keeps an existing regular file's permission bits (adjusting
// only the exec bits) so restoring never widens access; new files get the
// usual 0666/0777 minus umask.
func restorePerm(existing os.FileInfo, exec bool) (os.FileMode, bool) {
	if existing != nil && existing.Mode().IsRegular() {
		perm := existing.Mode().Perm()
		if exec {
			perm |= (perm & 0o444) >> 2
		} else {
			perm &^= 0o111
		}
		return perm, true
	}
	if exec {
		return 0o777, false
	}
	return 0o666, false
}

// writeFileAtomic writes size bytes from r to dest via temp + fsync + rename.
func writeFileAtomic(dir, dest string, r io.Reader, size int64, existing os.FileInfo, exec bool) error {
	perm, explicit := restorePerm(existing, exec)
	tmp := filepath.Join(dir, ".agy-x-"+randomSuffix()+".tmp")
	createPerm := perm
	if explicit {
		createPerm = 0o600
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createPerm)
	if err != nil {
		return err
	}
	n, err := io.CopyN(f, r, size)
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && explicit {
		err = os.Chmod(tmp, perm)
	}
	if err == nil {
		err = renameReplace(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func writeSymlinkAtomic(dir, dest, target string) error {
	t := target
	if isWindows {
		t = filepath.FromSlash(t)
	}
	tmp := filepath.Join(dir, ".agy-x-"+randomSuffix()+".lnk")
	if err := os.Symlink(t, tmp); err != nil {
		return err
	}
	if err := renameReplace(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// renameReplace renames src over dst. On Windows a read-only destination is
// made writable first (rename cannot replace read-only files there).
func renameReplace(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || !isWindows {
		return err
	}
	if fi, lerr := os.Lstat(dst); lerr == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o200 == 0 {
		if cerr := os.Chmod(dst, fi.Mode().Perm()|0o200); cerr == nil {
			return os.Rename(src, dst)
		}
	}
	return err
}

// pruneEmptyDirs removes directories left empty by removals (never the
// workspace root, never through symlinks).
func (s *Shadow) pruneEmptyDirs(removed []string) {
	dirs := map[string]bool{}
	for _, r := range removed {
		for _, a := range ancestors(r) {
			dirs[a] = true
		}
	}
	list := make([]string, 0, len(dirs))
	for d := range dirs {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		di, dj := strings.Count(list[i], "/"), strings.Count(list[j], "/")
		if di != dj {
			return di > dj
		}
		return list[i] > list[j]
	})
	for _, d := range list {
		abs := s.absPath(d)
		if fi, err := os.Lstat(abs); err != nil || !fi.IsDir() {
			continue
		}
		_ = os.Remove(abs) // fails (and is left alone) unless empty
	}
}

// errObjectUnusable marks a per-object problem (missing, not a blob).
var errObjectUnusable = errors.New("vcs: object unusable")

// blobBatch streams blob contents from one `git cat-file --batch` process.
type blobBatch struct {
	p   *pipeProc
	cur *io.LimitedReader
}

func (s *Shadow) openBlobBatch(ctx context.Context, oids []string) (*blobBatch, error) {
	p, err := s.startPipe(ctx, []string{"cat-file", "--batch"}, true)
	if err != nil {
		return nil, err
	}
	go func() {
		w := bufio.NewWriterSize(p.stdin, 64<<10)
		for _, o := range oids {
			if _, err := w.WriteString(o + "\n"); err != nil {
				break
			}
		}
		_ = w.Flush()
		_ = p.stdin.Close()
	}()
	return &blobBatch{p: p}, nil
}

// next returns a reader over the content of the next object, which must be
// oid. Unread content is discarded by the following call.
func (b *blobBatch) next(oid string) (io.Reader, int64, error) {
	if err := b.discard(); err != nil {
		return nil, 0, err
	}
	line, err := b.p.stdout.ReadString('\n')
	if err != nil {
		return nil, 0, fmt.Errorf("vcs: cat-file: %w (%s)", err, strings.TrimSpace(b.p.stderr.String()))
	}
	f := strings.Fields(line)
	if len(f) == 2 && f[0] == oid && f[1] == "missing" {
		return nil, 0, fmt.Errorf("%w: object %s is missing", errObjectUnusable, oid)
	}
	if len(f) != 3 || f[0] != oid {
		return nil, 0, fmt.Errorf("vcs: unexpected cat-file header %q", strings.TrimSpace(line))
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || size < 0 {
		return nil, 0, fmt.Errorf("vcs: unexpected cat-file header %q", strings.TrimSpace(line))
	}
	b.cur = &io.LimitedReader{R: b.p.stdout, N: size}
	if f[1] != "blob" {
		return nil, 0, fmt.Errorf("%w: object %s is a %s", errObjectUnusable, oid, f[1])
	}
	return b.cur, size, nil
}

func (b *blobBatch) discard() error {
	if b.cur == nil {
		return nil
	}
	if _, err := io.Copy(io.Discard, b.cur); err != nil {
		return err
	}
	b.cur = nil
	c, err := b.p.stdout.ReadByte()
	if err != nil {
		return err
	}
	if c != '\n' {
		return fmt.Errorf("vcs: cat-file stream out of sync")
	}
	return nil
}

func (b *blobBatch) close() error {
	if err := b.discard(); err != nil {
		b.abort()
		return err
	}
	return b.p.finish()
}

func (b *blobBatch) abort() { b.p.abort() }
