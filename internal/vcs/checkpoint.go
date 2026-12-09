package vcs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/amemiya02/agy-x/internal/paths"
)

// Kind classifies a checkpoint.
type Kind string

const (
	KindTurn         Kind = "turn"
	KindPatch        Kind = "patch"
	KindTool         Kind = "tool"
	KindManual       Kind = "manual"
	KindRewindSafety Kind = "rewind-safety"
	KindStop         Kind = "stop"
	KindMerge        Kind = "merge"
)

func (k Kind) valid() bool {
	switch k {
	case KindTurn, KindPatch, KindTool, KindManual, KindRewindSafety, KindStop, KindMerge:
		return true
	}
	return false
}

// Checkpoint is one snapshot commit in the shadow repository.
type Checkpoint struct {
	ID             string // commit OID
	Tree           string
	Parent         string
	Kind           Kind
	Label          string
	ConversationID string
	TurnIndex      int
	FilesChanged   int
	CreatedAt      time.Time
	Blobs          []PathBlob // extra blobs captured outside the tree (ignored/deleted files)
	// Warnings lists files git could not read while taking this snapshot
	// (only set on the value returned by Checkpoint/Rewind, not persisted).
	Warnings []string
}

// CheckpointOpts describes a checkpoint to take.
type CheckpointOpts struct {
	ConversationID string
	TurnIndex      int
	Kind           Kind
	Label          string
	Blobs          []PathBlob // from CaptureFiles, recorded in the commit message trailer
}

const (
	refAll             = "refs/agy-x/all"
	refCheckpointsGlob = "refs/agy-x/checkpoints/*"
	refCheckpoints     = "refs/agy-x/checkpoints/"
	refBlobsPrefix     = "refs/agy-x/blobs/"
	refCapturesPrefix  = "refs/agy-x/captures/"
	metaTrailer        = "Agyx-Meta: "
	zeroOID            = "0000000000000000000000000000000000000000"
	emptyTreeOID       = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	noConversationRef  = "_none"
	maxSubjectLabel    = 120
)

// convRef maps a conversation ID to its ref. IDs made only of
// [A-Za-z0-9._-] (not starting with '.', '_' or '-', no "..", no ".lock"
// suffix) are used verbatim; anything else is sanitised and suffixed with a
// hash so distinct IDs never share a ref. The empty ID has its own ref.
func convRef(conv string) string {
	if conv == "" {
		return refCheckpoints + noConversationRef
	}
	if safeRefName(conv) {
		return refCheckpoints + conv
	}
	var b strings.Builder
	for _, r := range conv {
		if r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	sum := sha256.Sum256([]byte(conv))
	return refCheckpoints + "_" + b.String() + "_" + hex.EncodeToString(sum[:6])
}

func safeRefName(s string) bool {
	if s == "" || len(s) > 128 || strings.Contains(s, "..") || strings.HasSuffix(s, ".lock") || strings.HasSuffix(s, ".") {
		return false
	}
	switch s[0] {
	case '.', '_', '-':
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

type metaBlob struct {
	Path   string `json:"path"`
	OID    string `json:"oid"`
	Mode   string `json:"mode"`
	Size   int64  `json:"size"`
	Reason string `json:"reason,omitempty"`
}

type checkpointMeta struct {
	V            int        `json:"v"`
	Kind         Kind       `json:"kind"`
	Label        string     `json:"label,omitempty"`
	Conversation string     `json:"conversation,omitempty"`
	Turn         int        `json:"turn"`
	CreatedAt    time.Time  `json:"created_at"`
	FilesChanged int        `json:"files_changed"`
	Blobs        []metaBlob `json:"blobs,omitempty"`
}

func (m *checkpointMeta) checkpoint(id, tree, parent string) *Checkpoint {
	cp := &Checkpoint{
		ID: id, Tree: tree, Parent: parent,
		Kind: m.Kind, Label: m.Label, ConversationID: m.Conversation,
		TurnIndex: m.Turn, FilesChanged: m.FilesChanged, CreatedAt: m.CreatedAt,
	}
	for _, b := range m.Blobs {
		cp.Blobs = append(cp.Blobs, PathBlob(b))
	}
	return cp
}

func subjectLabel(label string) string {
	line, _, _ := strings.Cut(label, "\n")
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(line))
	if len([]rune(line)) > maxSubjectLabel {
		line = string([]rune(line)[:maxSubjectLabel]) + "…"
	}
	return line
}

func buildMessage(m *checkpointMeta) (string, error) {
	js, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("vcs: encode checkpoint metadata: %w", err)
	}
	subject := "agy-x " + string(m.Kind)
	if l := subjectLabel(m.Label); l != "" {
		subject += ": " + l
	}
	return subject + "\n\n" + metaTrailer + string(js) + "\n", nil
}

func parseMeta(body string) (*checkpointMeta, error) {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], metaTrailer) {
			var m checkpointMeta
			if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[i], metaTrailer)), &m); err != nil {
				return nil, fmt.Errorf("%w: bad metadata: %v", ErrNotCheckpoint, err)
			}
			if m.V < 1 || !m.Kind.valid() {
				return nil, fmt.Errorf("%w: unsupported metadata", ErrNotCheckpoint)
			}
			return &m, nil
		}
	}
	return nil, ErrNotCheckpoint
}

// normalizeBlobs validates caller-supplied blobs (paths, OIDs, modes).
func normalizeBlobs(in []PathBlob) ([]PathBlob, error) {
	out := make([]PathBlob, 0, len(in))
	for _, b := range in {
		p := b.Path
		if isWindows {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		p = path.Clean(p)
		if err := validTreePath(p); err != nil {
			return nil, fmt.Errorf("vcs: blob path %q: %v", b.Path, err)
		}
		if !isHexOID(b.OID) {
			return nil, fmt.Errorf("vcs: blob %q: invalid object id %q", b.Path, b.OID)
		}
		if !validBlobMode(b.Mode) {
			return nil, fmt.Errorf("vcs: blob %q: invalid mode %q", b.Path, b.Mode)
		}
		if b.Reason != "" && !validReason(b.Reason) {
			return nil, fmt.Errorf("vcs: blob %q: invalid reason %q", b.Path, b.Reason)
		}
		b.Path = p
		out = append(out, b)
	}
	return out, nil
}

// Checkpoint snapshots the whole worktree (respecting .gitignore; .agy-x/
// excluded) into a commit on refs/agy-x/checkpoints/<sanitized conv> and
// refs/agy-x/all. Serialised per Shadow; identical trees still create a
// checkpoint only if Kind is manual (otherwise returns the previous one with
// FilesChanged 0). A checkpoint that carries Blobs is always created, since
// the blobs would otherwise be dropped.
func (s *Shadow) Checkpoint(ctx context.Context, o CheckpointOpts) (*Checkpoint, error) {
	if !o.Kind.valid() {
		return nil, fmt.Errorf("vcs: invalid checkpoint kind %q", o.Kind)
	}
	blobs, err := normalizeBlobs(o.Blobs)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.anchorCaptures(ctx); err != nil {
		return nil, err
	}
	tree, warnings, err := s.snapshotTree(ctx)
	if err != nil {
		return nil, err
	}
	return s.commitLocked(ctx, tree, o, blobs, warnings)
}

// snapshotTree (lock held) stages the work tree into the shadow index and
// writes it as a tree. Read errors on individual files (vanished, no
// permission) are retried and then reported as warnings. A corrupt or stale
// shadow index is discarded and rebuilt once.
func (s *Shadow) snapshotTree(ctx context.Context) (string, []string, error) {
	tree, warnings, err := s.snapshotOnce(ctx)
	if err == nil || ctx.Err() != nil {
		return tree, warnings, err
	}
	if rerr := os.Remove(s.index); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return "", nil, err
	}
	tree, warnings, err2 := s.snapshotOnce(ctx)
	if err2 != nil {
		return "", nil, fmt.Errorf("vcs: snapshot: %w (after rebuilding index; first error: %v)", err2, err)
	}
	return tree, warnings, nil
}

func (s *Shadow) snapshotOnce(ctx context.Context) (string, []string, error) {
	// We hold the shadow lock, so an index.lock can only be a crash leftover.
	if err := os.Remove(s.index + ".lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("vcs: remove stale index lock: %w", err)
	}
	var stderr string
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		stderr, err = s.runStderr(ctx, "add", "--all", "--ignore-errors", "--", ".", ":(exclude,top)"+paths.WorkspaceDirName)
		if err == nil || !isExit(err, 1) {
			break
		}
		// Exit 1 with --ignore-errors: some files could not be indexed (most
		// often they vanished mid-scan). Retry, then accept with warnings.
		var ge *GitError
		errors.As(err, &ge)
		stderr = ge.Stderr
		if attempt == 3 {
			err = nil
		}
	}
	if err != nil {
		return "", nil, fmt.Errorf("vcs: snapshot: %w", err)
	}
	warnings := gitWarnings(stderr)
	out, err := s.run(ctx, nil, "write-tree")
	if err != nil {
		return "", nil, fmt.Errorf("vcs: snapshot: %w", err)
	}
	tree := strings.TrimSpace(string(out))
	if !isHexOID(tree) {
		return "", nil, fmt.Errorf("vcs: write-tree returned %q", tree)
	}
	return tree, warnings, nil
}

func gitWarnings(stderr string) []string {
	var out []string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "warning: ") || strings.HasPrefix(line, "fatal: ") {
			out = append(out, line)
		}
	}
	return out
}

type tip struct{ commit, tree string }

// readTips returns the tips of the given refs (missing refs are absent).
func (s *Shadow) readTips(ctx context.Context, refs ...string) (map[string]tip, error) {
	args := append([]string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(tree)"}, refs...)
	out, err := s.run(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, r := range refs {
		want[r] = true
	}
	tips := map[string]tip{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 3 || !want[f[0]] {
			continue
		}
		tips[f[0]] = tip{commit: f[1], tree: f[2]}
	}
	return tips, nil
}

// commitLocked (lock held) records tree as a checkpoint, honouring the
// identical-tree rule, and advances the conversation ref and refs/agy-x/all.
func (s *Shadow) commitLocked(ctx context.Context, tree string, o CheckpointOpts, blobs []PathBlob, warnings []string) (*Checkpoint, error) {
	ref := convRef(o.ConversationID)
	tips, err := s.readTips(ctx, ref, refAll)
	if err != nil {
		return nil, err
	}
	convTip, hasConv := tips[ref]
	allTip, hasAll := tips[refAll]
	if hasConv && convTip.tree == tree && o.Kind != KindManual && len(blobs) == 0 {
		if cp := s.cachedCheckpoint(convTip.commit); cp != nil {
			cp.FilesChanged = 0
			cp.Warnings = warnings
			return cp, nil
		}
		cp, err := s.Get(ctx, convTip.commit)
		if err != nil {
			return nil, err
		}
		s.recordTreeCache(ctx, cp)
		cp.FilesChanged = 0
		cp.Warnings = warnings
		return cp, nil
	}
	parent, parentTree := "", emptyTreeOID
	switch {
	case hasConv:
		parent, parentTree = convTip.commit, convTip.tree
	case hasAll:
		parent, parentTree = allTip.commit, allTip.tree
	}
	files, err := s.countChanges(ctx, parentTree, tree)
	if err != nil {
		return nil, err
	}
	created := s.now().UTC()
	meta := &checkpointMeta{
		V: 1, Kind: o.Kind, Label: o.Label, Conversation: o.ConversationID,
		Turn: o.TurnIndex, CreatedAt: created, FilesChanged: files,
	}
	for _, b := range blobs {
		meta.Blobs = append(meta.Blobs, metaBlob(b))
	}
	msg, err := buildMessage(meta)
	if err != nil {
		return nil, err
	}
	var blobsTree string
	if len(blobs) > 0 {
		oids := make([]string, len(blobs))
		for i, b := range blobs {
			oids[i] = b.OID
		}
		if blobsTree, err = s.mkAnchorTree(ctx, oids); err != nil {
			return nil, err
		}
	}
	args := []string{"commit-tree", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	args = append(args, "-F", "-")
	date := fmt.Sprintf("@%d +0000", created.Unix())
	out, err := s.runEnv(ctx, []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}, strings.NewReader(msg), args...)
	if err != nil {
		return nil, fmt.Errorf("vcs: commit checkpoint: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if !isHexOID(id) {
		return nil, fmt.Errorf("vcs: commit-tree returned %q", id)
	}
	ups := []refUpdate{
		{ref: ref, newOID: id, oldOID: orZero(convTip.commit, hasConv)},
		{ref: refAll, newOID: id, oldOID: orZero(allTip.commit, hasAll)},
	}
	if blobsTree != "" {
		ups = append(ups, refUpdate{ref: refBlobsPrefix + id, newOID: blobsTree})
	}
	if err := s.updateRefs(ctx, ups); err != nil {
		return nil, err
	}
	cp := meta.checkpoint(id, tree, parent)
	s.recordTreeCache(ctx, cp)
	cp.Warnings = warnings
	return cp, nil
}

const maxCachedTreeOIDs = 16384

// PruneGen returns the shadow repository's on-disk prune generation token
// ("" before any Prune has run) and whether it was read reliably. ok is false
// on non-ErrNotExist read failures (for example transient sharing locks) so
// callers fail closed rather than mistaking an unreadable marker for "".
func (s *Shadow) PruneGen() (string, bool) {
	if s.pruneGen == "" {
		return "", true
	}
	b, err := os.ReadFile(s.pruneGen)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", true
		}
		return "", false
	}
	return string(b), true
}

func (s *Shadow) bumpPruneGen() error {
	if s.pruneGen == "" {
		return nil
	}
	token := strconv.FormatInt(s.now().UnixNano(), 10) + "-" + randomSuffix()
	f, err := os.CreateTemp(s.dir, ".prune-gen-")
	if err != nil {
		return fmt.Errorf("vcs: prune generation: %w", err)
	}
	tmp := f.Name()
	if _, err := f.WriteString(token); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("vcs: prune generation: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: prune generation: %w", err)
	}
	if err := os.Rename(tmp, s.pruneGen); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("vcs: prune generation: %w", err)
	}
	return nil
}

func (s *Shadow) hasTreeOID(commitID, oid string) bool {
	if s.cache == nil || commitID == "" || oid == "" {
		return false
	}
	gen, ok := s.PruneGen()
	if !ok {
		return false
	}
	s.cache.mu.RLock()
	hit := s.cache.commit == commitID && s.cache.pruneGen == gen && s.cache.oids[oid]
	s.cache.mu.RUnlock()
	return hit
}

func (s *Shadow) cachedCheckpoint(commitID string) *Checkpoint {
	if s.cache == nil || commitID == "" {
		return nil
	}
	gen, ok := s.PruneGen()
	if !ok {
		return nil
	}
	s.cache.mu.RLock()
	defer s.cache.mu.RUnlock()
	if s.cache.commit != commitID || s.cache.pruneGen != gen || s.cache.cp == nil {
		return nil
	}
	cp := *s.cache.cp
	if len(s.cache.cp.Blobs) > 0 {
		cp.Blobs = append([]PathBlob(nil), s.cache.cp.Blobs...)
	}
	cp.Warnings = nil
	return &cp
}

func (s *Shadow) clearTreeCache() {
	if s.cache == nil {
		return
	}
	s.cache.mu.Lock()
	s.cache.pruneGen = ""
	s.cache.commit = ""
	s.cache.oids = nil
	s.cache.cp = nil
	s.cache.mu.Unlock()
}

// recordTreeCache (lock held) caches cp and indexes cp.Tree's blob OIDs so
// identical-tree turns avoid git cat-file and pre-write captures for cp can
// skip loose-object writes and capture journaling for blobs already in cp.
func (s *Shadow) recordTreeCache(ctx context.Context, cp *Checkpoint) {
	if s.cache == nil || cp == nil || cp.ID == "" || cp.Tree == "" {
		return
	}
	gen, ok := s.PruneGen()
	if !ok {
		return
	}
	s.cache.mu.RLock()
	same := s.cache.commit == cp.ID && s.cache.pruneGen == gen
	s.cache.mu.RUnlock()
	if same {
		return
	}
	oids := s.listTreeBlobs(ctx, cp.Tree)
	saved := *cp
	if len(cp.Blobs) > 0 {
		saved.Blobs = append([]PathBlob(nil), cp.Blobs...)
	}
	saved.Warnings = nil
	s.cache.mu.Lock()
	s.cache.pruneGen = gen
	s.cache.commit = cp.ID
	s.cache.oids = oids
	s.cache.cp = &saved
	s.cache.mu.Unlock()
}

func (s *Shadow) listTreeBlobs(ctx context.Context, tree string) map[string]bool {
	oids := map[string]bool{}
	exceeded := false
	err := s.stream(ctx, []string{"ls-tree", "-r", "-z", tree}, func(r *bufio.Reader) error {
		for {
			entry, err := readNulToken(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			meta, _, ok := strings.Cut(entry, "\t")
			if !ok {
				continue
			}
			sp1 := strings.IndexByte(meta, ' ')
			if sp1 < 0 {
				continue
			}
			rest := meta[sp1+1:]
			sp2 := strings.IndexByte(rest, ' ')
			if sp2 < 0 || rest[:sp2] != "blob" {
				continue
			}
			oid := rest[sp2+1:]
			if !isHexOID(oid) {
				continue
			}
			oids[oid] = true
			if len(oids) > maxCachedTreeOIDs {
				exceeded = true
				return errStopStream
			}
		}
	})
	if err != nil || exceeded {
		return nil
	}
	return oids
}

func orZero(oid string, ok bool) string {
	if ok {
		return oid
	}
	return zeroOID
}

// countChanges counts paths that differ between two trees.
func (s *Shadow) countChanges(ctx context.Context, a, b string) (int, error) {
	if a == b {
		return 0, nil
	}
	out, err := s.run(ctx, nil, "diff-tree", "-r", "--no-renames", "--name-only", "-z", a, b)
	if err != nil {
		return 0, fmt.Errorf("vcs: count changes: %w", err)
	}
	return len(splitNul(out)), nil
}

type refUpdate struct {
	ref    string
	newOID string // "" deletes the ref
	oldOID string // "" = no check; zeroOID = must not exist
}

// updateRefs applies all updates atomically with compare-and-swap.
func (s *Shadow) updateRefs(ctx context.Context, ups []refUpdate) error {
	if len(ups) == 0 {
		return nil
	}
	var b strings.Builder
	for _, u := range ups {
		if u.newOID == "" {
			fmt.Fprintf(&b, "delete %s\x00%s\x00", u.ref, u.oldOID)
		} else {
			fmt.Fprintf(&b, "update %s\x00%s\x00%s\x00", u.ref, u.newOID, u.oldOID)
		}
	}
	if _, err := s.run(ctx, strings.NewReader(b.String()), "update-ref", "--stdin", "-z"); err != nil {
		return fmt.Errorf("vcs: update refs: %w", err)
	}
	return nil
}

const logFormat = "--format=%H%x00%T%x00%P%x00%B"

type logEntry struct {
	id, tree, parent string
	meta             *checkpointMeta
}

// readLogEntry reads one record of `git log -z` with logFormat.
func readLogEntry(r *bufio.Reader) (*logEntry, error) {
	id, err := readNulToken(r)
	if err != nil {
		return nil, err
	}
	id = strings.TrimLeft(id, "\n")
	var f [3]string
	for i := range f {
		if f[i], err = readNulToken(r); err != nil {
			if err == io.EOF {
				err = fmt.Errorf("vcs: truncated git log output")
			}
			return nil, err
		}
	}
	e := &logEntry{id: id, tree: f[0]}
	if parents := strings.Fields(f[1]); len(parents) > 0 {
		e.parent = parents[0]
	}
	m, err := parseMeta(f[2])
	if err == nil {
		e.meta = m
	} else if !errors.Is(err, ErrNotCheckpoint) {
		return nil, err
	}
	return e, nil
}

// Get returns the checkpoint with the given (possibly abbreviated) ID.
func (s *Shadow) Get(ctx context.Context, id string) (*Checkpoint, error) {
	if len(id) < 4 || len(id) > 40 || !isHex(id) {
		return nil, fmt.Errorf("%w: invalid id %q", ErrCheckpointNotFound, id)
	}
	out, err := s.run(ctx, nil, "log", "-z", "-1", "--no-walk", logFormat, id, "--")
	if err != nil {
		if isExit(err, 128) {
			return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
		}
		return nil, err
	}
	e, err := readLogEntry(bufio.NewReader(bytes.NewReader(out)))
	if err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("%w: %s", ErrCheckpointNotFound, id)
		}
		return nil, err
	}
	if e.meta == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotCheckpoint, id)
	}
	return e.meta.checkpoint(e.id, e.tree, e.parent), nil
}

// List returns checkpoints newest first; conversationID "" lists all
// conversations. limit <= 0 means no limit.
func (s *Shadow) List(ctx context.Context, conversationID string, limit int) ([]Checkpoint, error) {
	if conversationID != "" {
		ref := convRef(conversationID)
		tips, err := s.readTips(ctx, ref)
		if err != nil {
			return nil, err
		}
		if _, ok := tips[ref]; !ok {
			return nil, nil
		}
		args := []string{"log", "-z", "--first-parent", logFormat}
		if limit > 0 {
			args = append(args, fmt.Sprintf("-n%d", limit))
		}
		args = append(args, ref, "--")
		var list []Checkpoint
		err = s.stream(ctx, args, func(r *bufio.Reader) error {
			for {
				e, err := readLogEntry(r)
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				// The chain continues into the checkpoint the conversation
				// branched from; stop at the first foreign commit.
				if e.meta == nil || e.meta.Conversation != conversationID {
					return errStopStream
				}
				list = append(list, *e.meta.checkpoint(e.id, e.tree, e.parent))
			}
		})
		return list, err
	}
	all, err := s.listAll(ctx)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// listAll returns every checkpoint reachable from a conversation ref, newest
// first by CreatedAt.
func (s *Shadow) listAll(ctx context.Context) ([]Checkpoint, error) {
	out, err := s.run(ctx, nil, "for-each-ref", "--count=1", "--format=%(refname)", strings.TrimSuffix(refCheckpoints, "/"))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil, nil
	}
	var list []Checkpoint
	err = s.stream(ctx, []string{"log", "-z", "--date-order", logFormat, "--glob=" + refCheckpointsGlob, "--"}, func(r *bufio.Reader) error {
		for {
			e, err := readLogEntry(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if e.meta != nil {
				list = append(list, *e.meta.checkpoint(e.id, e.tree, e.parent))
			}
		}
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	return list, nil
}
