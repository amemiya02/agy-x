package vcs

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
)

// Archives are lossless snapshots of whole directories that live outside the
// workspace's checkpoint tree, taken before agy-x deletes them: an agy-x
// worktree under .agy-x/worktrees (or under a worktree.dir outside the
// workspace) before a forced removal. Checkpoints never contain agy-x state,
// so a worktree cannot be captured as a checkpoint; an archive stores the
// directory's every regular file and symlink (tracked, untracked and ignored
// by the worktree's own rules; the worktree's .git pointer excluded) as a
// root commit in the workspace's Shadow Git, anchored at
// refs/agy-x/archives/<unix seconds>-<commit>.
//
// Archives are pruned by Prune once they are older than ArchiveRetention (or
// the prune age, whichever is longer).

// ArchiveRetention is the minimum time an archive is kept.
const ArchiveRetention = 30 * 24 * time.Hour

const (
	refArchivesPrefix = "refs/agy-x/archives/"
	archiveTrailer    = "Agyx-Archive: "
)

// ErrNotArchive is returned for an id that names no archive.
var ErrNotArchive = errors.New("vcs: no such archive")

// ErrUnarchivable is returned when a directory holds entries an archive
// cannot reproduce exactly (a nested repository, a socket or device node).
var ErrUnarchivable = errors.New("vcs: directory cannot be archived losslessly")

// Archive describes one archived directory.
type Archive struct {
	ID             string            `json:"id"`   // commit in the shadow
	Tree           string            `json:"tree"` // archived tree
	Label          string            `json:"label,omitempty"`
	Source         string            `json:"source"` // absolute directory archived
	ConversationID string            `json:"conversation,omitempty"`
	Files          int               `json:"files"`
	Bytes          int64             `json:"bytes"`
	Meta           map[string]string `json:"meta,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}

// ArchiveOpts are the descriptive fields of a new archive.
type ArchiveOpts struct {
	Label          string
	ConversationID string
	Meta           map[string]string // free-form (e.g. worktree name, branch, tip)
}

type archiveMeta struct {
	V            int               `json:"v"`
	Label        string            `json:"label,omitempty"`
	Source       string            `json:"source"`
	Conversation string            `json:"conversation,omitempty"`
	Files        int               `json:"files"`
	Bytes        int64             `json:"bytes"`
	Meta         map[string]string `json:"meta,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
}

// ArchiveDir stores every file under dir in the shadow and returns the
// archive. It refuses (ErrUnarchivable) a directory holding a nested
// repository or special files, and (ErrCaptureLimit) one larger than the
// shadow's capture limits, so an archive that exists is always complete.
// dir must not be the workspace, contain it, or lie inside the shadow.
func (s *Shadow) ArchiveDir(ctx context.Context, dir string, o ArchiveOpts) (*Archive, error) {
	src, err := paths.CanonicalDir(dir)
	if err != nil {
		return nil, fmt.Errorf("vcs: archive %s: %w", dir, err)
	}
	if st, err := os.Lstat(src); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("vcs: archive %s: not a directory", dir)
	}
	if paths.IsWithin(src, s.ws) || paths.IsWithin(s.dir, src) {
		return nil, fmt.Errorf("vcs: archive %s: overlaps the workspace root or its shadow", dir)
	}
	files, size, err := s.archiveInventory(src)
	if err != nil {
		return nil, err
	}

	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	index := filepath.Join(s.dir, "archive-"+randomSuffix()+".index")
	defer func() {
		os.Remove(index)
		os.Remove(index + ".lock")
	}()
	env := append(append([]string{}, s.env...), "GIT_WORK_TREE="+src, "GIT_INDEX_FILE="+index)
	run := func(stdin io.Reader, args ...string) ([]byte, error) {
		return s.git.RunEnv(ctx, src, env, stdin, s.args(args)...)
	}
	// -f adds files the worktree's own ignore rules exclude; the shadow's
	// info/attributes disables every filter, so the bytes are stored as is.
	if _, err := run(nil, "add", "--all", "--force", "--", ".", ":(exclude,top)"+paths.WorkspaceDirName); err != nil {
		return nil, fmt.Errorf("vcs: archive %s: %w", dir, err)
	}
	out, err := run(nil, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, fmt.Errorf("vcs: archive %s: %w", dir, err)
	}
	indexed := 0
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if rec == "" {
			continue
		}
		if strings.HasPrefix(rec, modeGitlink+" ") {
			return nil, fmt.Errorf("%w: %s holds a nested repository at %s", ErrUnarchivable, dir, rec[strings.IndexByte(rec, '\t')+1:])
		}
		indexed++
	}
	if indexed != files {
		return nil, fmt.Errorf("vcs: archive %s: indexed %d of %d files (the directory changed during the archive?)", dir, indexed, files)
	}
	out, err = run(nil, "write-tree")
	if err != nil {
		return nil, fmt.Errorf("vcs: archive %s: %w", dir, err)
	}
	tree := strings.TrimSpace(string(out))
	if !isHexOID(tree) {
		return nil, fmt.Errorf("vcs: write-tree returned %q", tree)
	}
	created := s.now().UTC().Truncate(time.Second)
	meta := archiveMeta{V: 1, Label: o.Label, Source: src, Conversation: o.ConversationID, Files: files, Bytes: size, Meta: o.Meta, CreatedAt: created}
	js, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("vcs: encode archive metadata: %w", err)
	}
	subject := "agy-x archive"
	if l := subjectLabel(o.Label); l != "" {
		subject += ": " + l
	}
	date := fmt.Sprintf("@%d +0000", created.Unix())
	out, err = s.runEnv(ctx, []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date},
		strings.NewReader(subject+"\n\n"+archiveTrailer+string(js)+"\n"), "commit-tree", tree, "-F", "-")
	if err != nil {
		return nil, fmt.Errorf("vcs: commit archive: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if !isHexOID(id) {
		return nil, fmt.Errorf("vcs: commit-tree returned %q", id)
	}
	ref := refArchivesPrefix + strconv.FormatInt(created.Unix(), 10) + "-" + id
	// The ref names the commit, so an identical archive made in the same
	// second updates it to the same value: no old-value check.
	if err := s.updateRefs(ctx, []refUpdate{{ref: ref, newOID: id}}); err != nil {
		return nil, err
	}
	return meta.archive(id, tree), nil
}

func (m *archiveMeta) archive(id, tree string) *Archive {
	return &Archive{ID: id, Tree: tree, Label: m.Label, Source: m.Source, ConversationID: m.Conversation,
		Files: m.Files, Bytes: m.Bytes, Meta: m.Meta, CreatedAt: m.CreatedAt}
}

// archiveInventory counts the regular files and symlinks under src (the
// top-level .git pointer and agy-x state excluded) and refuses entries an
// archive cannot reproduce.
func (s *Shadow) archiveInventory(src string) (int, int64, error) {
	files, size := 0, int64(0)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == src {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		top := !strings.ContainsRune(rel, filepath.Separator)
		name := d.Name()
		if strings.EqualFold(name, ".git") {
			if top {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return fmt.Errorf("%w: nested repository at %s", ErrUnarchivable, filepath.ToSlash(filepath.Dir(rel)))
		}
		if top && d.IsDir() && strings.EqualFold(name, paths.WorkspaceDirName) {
			return filepath.SkipDir
		}
		switch t := d.Type(); {
		case t.IsDir():
			return nil
		case t.IsRegular(), t&fs.ModeSymlink != 0:
		default:
			return fmt.Errorf("%w: %s is not a regular file or symlink", ErrUnarchivable, filepath.ToSlash(rel))
		}
		if err := validTreePath(filepath.ToSlash(rel)); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrUnarchivable, filepath.ToSlash(rel), err)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		size += info.Size()
		if files > s.maxCaptureFiles || size > s.maxCaptureBytes {
			return fmt.Errorf("%w (max %d files / %d bytes)", ErrCaptureLimit, s.maxCaptureFiles, s.maxCaptureBytes)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrUnarchivable) || errors.Is(err, ErrCaptureLimit) {
			return 0, 0, err
		}
		return 0, 0, fmt.Errorf("vcs: archive %s: %w", src, err)
	}
	return files, size, nil
}

// ListArchives returns the archives, newest first.
func (s *Shadow) ListArchives(ctx context.Context) ([]Archive, error) {
	refs, err := s.archiveRefs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Archive, 0, len(refs))
	for _, r := range refs {
		a, err := s.readArchive(ctx, r.id)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// GetArchive returns the archive with the given (possibly abbreviated) id.
func (s *Shadow) GetArchive(ctx context.Context, id string) (*Archive, error) {
	if len(id) < 7 || len(id) > 40 || !isHex(id) {
		return nil, fmt.Errorf("%w: %q", ErrNotArchive, id)
	}
	refs, err := s.archiveRefs(ctx)
	if err != nil {
		return nil, err
	}
	var match string
	for _, r := range refs {
		if strings.HasPrefix(r.id, strings.ToLower(id)) {
			if match != "" && match != r.id {
				return nil, fmt.Errorf("vcs: archive id %s is ambiguous", id)
			}
			match = r.id
		}
	}
	if match == "" {
		return nil, fmt.Errorf("%w: %s", ErrNotArchive, id)
	}
	return s.readArchive(ctx, match)
}

type archiveRef struct {
	ref, id string
	created int64
}

func (s *Shadow) archiveRefs(ctx context.Context) ([]archiveRef, error) {
	refs, err := s.listRefs(ctx)
	if err != nil {
		return nil, err
	}
	var out []archiveRef
	for ref, oid := range refs {
		name, ok := strings.CutPrefix(ref, refArchivesPrefix)
		if !ok {
			continue
		}
		ts, id, ok := strings.Cut(name, "-")
		n, err := strconv.ParseInt(ts, 10, 64)
		if !ok || err != nil || id != oid || !isHexOID(id) {
			continue // not one of ours; never touched
		}
		out = append(out, archiveRef{ref: ref, id: id, created: n})
	}
	return out, nil
}

func (s *Shadow) readArchive(ctx context.Context, id string) (*Archive, error) {
	var a *Archive
	err := s.stream(ctx, []string{"log", "-z", "-1", "--no-walk", "--format=%H%x00%T%x00%B", id, "--"}, func(r *bufio.Reader) error {
		commit, err := readNulToken(r)
		if err != nil {
			return err
		}
		tree, err := readNulToken(r)
		if err != nil {
			return err
		}
		body, err := readNulToken(r)
		if err != nil && err != io.EOF {
			return err
		}
		m, err := parseArchiveMeta(body)
		if err != nil {
			return err
		}
		a = m.archive(strings.TrimSpace(commit), tree)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotArchive, id)
	}
	return a, nil
}

func parseArchiveMeta(body string) (*archiveMeta, error) {
	for line := range strings.SplitSeq(body, "\n") {
		if js, ok := strings.CutPrefix(line, archiveTrailer); ok {
			var m archiveMeta
			if err := json.Unmarshal([]byte(js), &m); err != nil || m.V < 1 {
				return nil, fmt.Errorf("%w: bad metadata", ErrNotArchive)
			}
			return &m, nil
		}
	}
	return nil, ErrNotArchive
}

// RestoreArchive writes an archive's files into dest. dest must be absent,
// an empty directory, or (exact) a linked git worktree whose contents the
// archive replaces: with exact, every file under dest that the archive does
// not hold is removed (dest's top-level .git and agy-x state are never
// touched), so dest ends up byte-identical to the archived directory except
// for empty directories, which archives do not record. It returns the
// number of files written.
func (s *Shadow) RestoreArchive(ctx context.Context, id, dest string, exact bool) (int, error) {
	a, err := s.GetArchive(ctx, id)
	if err != nil {
		return 0, err
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return 0, fmt.Errorf("vcs: restore archive: %w", err)
	}
	target, err := paths.CanonicalDir(abs)
	if err != nil {
		return 0, fmt.Errorf("vcs: restore archive: %w", err)
	}
	if paths.IsWithin(target, s.ws) || paths.IsWithin(s.dir, target) {
		return 0, fmt.Errorf("vcs: restore archive into %s: overlaps the workspace root or its shadow", dest)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return 0, err
	}
	if len(entries) > 0 {
		if !exact {
			return 0, fmt.Errorf("vcs: restore archive into %s: directory is not empty", dest)
		}
		// exact deletes what the archive lacks: confine that to a fresh
		// linked worktree (its top-level .git is a file pointing at the
		// repository), never an arbitrary directory or a main checkout.
		if fi, err := os.Lstat(filepath.Join(target, ".git")); err != nil || !fi.Mode().IsRegular() {
			return 0, fmt.Errorf("vcs: restore archive into %s: an exact restore needs an empty directory or a linked git worktree", dest)
		}
	}

	unlock, err := s.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	index := filepath.Join(s.dir, "restore-"+randomSuffix()+".index")
	defer func() {
		os.Remove(index)
		os.Remove(index + ".lock")
	}()
	env := append(append([]string{}, s.env...), "GIT_WORK_TREE="+target, "GIT_INDEX_FILE="+index)
	run := func(args ...string) ([]byte, error) {
		return s.git.RunEnv(ctx, target, env, nil, s.args(args)...)
	}
	if _, err := run("read-tree", a.Tree); err != nil {
		return 0, fmt.Errorf("vcs: restore archive: %w", err)
	}
	out, err := run("ls-files", "-z")
	if err != nil {
		return 0, fmt.Errorf("vcs: restore archive: %w", err)
	}
	want := map[string]bool{}
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			want[p] = true
		}
	}
	if exact {
		if err := removeExtra(target, want); err != nil {
			return 0, err
		}
	}
	if _, err := run("checkout-index", "--all", "--force"); err != nil {
		return 0, fmt.Errorf("vcs: restore archive: %w", err)
	}
	return len(want), nil
}

// removeExtra deletes files under root that keep does not list, leaving the
// top-level .git and agy-x state alone, then empty directories left behind.
func removeExtra(root string, keep map[string]bool) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		top := !strings.Contains(slash, "/")
		if top && (strings.EqualFold(d.Name(), ".git") || strings.EqualFold(d.Name(), paths.WorkspaceDirName)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		if !keep[slash] {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("vcs: restore archive: %w", err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Remove(dirs[i]) // fails, harmlessly, unless empty
	}
	return nil
}

// archiveExpired reports whether an archive ref may be pruned.
func archiveExpired(name string, now time.Time, olderThan time.Duration) bool {
	ts, _, ok := strings.Cut(name, "-")
	n, err := strconv.ParseInt(ts, 10, 64)
	if !ok || err != nil {
		return false
	}
	return now.Sub(time.Unix(n, 0)) > max(ArchiveRetention, olderThan)
}
