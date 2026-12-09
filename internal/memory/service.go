package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/vcs"
)

// Service is the memory engine. It is safe for concurrent use; every
// mutation goes through the store's single writer, and Govern runs for one
// workspace are serialised in-process.
type Service struct {
	st  *store.Store
	git *vcs.Git // nil: staleness falls back to os.Stat-only checks
	log *slog.Logger

	clockMu sync.Mutex
	now     func() time.Time

	locks sync.Map // workspace → chan struct{} (Govern serialisation)
}

// New builds a Service. git may be nil (git not installed): evidence checks
// then use os.Stat only (no rename detection, no symbol search outside the
// evidence files).
func New(st *store.Store, git *vcs.Git, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, git: git, log: log.With("component", "memory"), now: time.Now}
}

// SetClock replaces the time source (tests; nil restores time.Now).
func (s *Service) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.clockMu.Lock()
	s.now = now
	s.clockMu.Unlock()
}

func (s *Service) nowMS() int64 {
	s.clockMu.Lock()
	f := s.now
	s.clockMu.Unlock()
	return f().UnixMilli()
}

// wsLock acquires the per-workspace Govern lock, honouring ctx.
func (s *Service) wsLock(ctx context.Context, ws string) (func(), error) {
	v, _ := s.locks.LoadOrStore(ws, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// --- Stage ------------------------------------------------------------------

type prepared struct {
	ws, kind, content, scope, fp string
	ev                           Evidence
	conf                         float64
}

func prepareCandidate(c Candidate) (prepared, error) {
	k, err := ParseKind(c.Kind)
	if err != nil {
		return prepared{}, err
	}
	ws := cleanWS(c.Workspace)
	content := Sanitize(c.Content, MaxContentBytes)
	if content == "" {
		return prepared{}, ErrEmptyContent
	}
	conf := c.Confidence
	if conf <= 0 {
		conf = 0.5
	}
	return prepared{
		ws: ws, kind: string(k), content: content, scope: normScope(ws, c.ScopePath),
		fp: Fingerprint(k, content), ev: normalizeEvidence(ws, c.Evidence), conf: clamp01(conf),
	}, nil
}

const stageChunk = 256

// Stage writes candidates to memory_staging and returns how many rows were
// added. A candidate is a duplicate (and skipped) when the same workspace,
// fingerprint and conversation was already staged from the same steps (a
// re-extraction of the same transcript), or — for candidates without step
// evidence — when an identical candidate is still waiting for Govern.
// Invalid candidates (unknown kind, empty content) are skipped.
func (s *Service) Stage(ctx context.Context, cands []Candidate) (int, error) {
	var ps []prepared
	for _, c := range cands {
		p, err := prepareCandidate(c)
		if err != nil {
			s.log.Debug("memory: skipping candidate", "err", err)
			continue
		}
		ps = append(ps, p)
	}
	total := 0
	for start := 0; start < len(ps); start += stageChunk {
		chunk := ps[start:min(start+stageChunk, len(ps))]
		now := s.nowMS()
		n := 0
		err := s.st.Write(ctx, func(tx *sql.Tx) error {
			n = 0
			seen := make(map[string]bool, len(chunk))
			for _, p := range chunk {
				key := p.ws + "\x00" + p.fp + "\x00" + p.ev.Conversation + "\x00" + fmt.Sprint(p.ev.Steps)
				if seen[key] {
					continue
				}
				seen[key] = true
				dup, err := stagingDuplicate(ctx, tx, p)
				if err != nil {
					return err
				}
				if dup {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO memory_staging(conversation_id, workspace_root, kind, content, scope_path, evidence_json, fingerprint, confidence, created_at)
					VALUES(?,?,?,?,?,?,?,?,?)`, p.ev.Conversation, p.ws, p.kind, p.content, p.scope, encodeEvidence(p.ev), p.fp, p.conf, now); err != nil {
					return err
				}
				n++
			}
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("memory: stage: %w", err)
		}
		total += n
	}
	return total, nil
}

func stagingDuplicate(ctx context.Context, tx *sql.Tx, p prepared) (bool, error) {
	rs, err := tx.QueryContext(ctx, "SELECT evidence_json, processed_at IS NULL FROM memory_staging WHERE workspace_root=? AND fingerprint=? AND conversation_id=?", p.ws, p.fp, p.ev.Conversation)
	if err != nil {
		return false, err
	}
	defer rs.Close()
	byStep := p.ev.Conversation != "" && len(p.ev.Steps) > 0
	for rs.Next() {
		var ev string
		var pending bool
		if err := rs.Scan(&ev, &pending); err != nil {
			return false, err
		}
		if byStep {
			if equalInts(decodeEvidence(ev).Steps, p.ev.Steps) {
				return true, nil
			}
		} else if pending {
			return true, nil
		}
	}
	return false, rs.Err()
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// PendingStaged counts staging rows of a workspace that Govern has not
// processed yet (compare with MemoryConfig.StagingThreshold).
func (s *Service) PendingStaged(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memory_staging WHERE processed_at IS NULL AND workspace_root=?", cleanWS(ws)).Scan(&n)
	return n, err
}

// ShouldGovern is the cadence rule: run when pending staging rows reach
// staging_threshold, or when govern_interval elapsed since the last run.
func ShouldGovern(cfg config.MemoryConfig, pending int, lastRun, now time.Time) bool {
	if !cfg.Enabled {
		return false
	}
	if cfg.StagingThreshold > 0 && pending >= cfg.StagingThreshold {
		return true
	}
	if lastRun.IsZero() {
		return true
	}
	iv := cfg.GovernInterval.Duration
	if iv <= 0 {
		iv = 30 * time.Minute
	}
	return now.Sub(lastRun) >= iv
}

// --- Remember -----------------------------------------------------------------

// Remember stores a fact the user explicitly asked to remember. Unknown kinds
// are rejected (ErrInvalidKind); "" means fact. scope is workspace-relative
// (or absolute inside ws). The memory is active immediately unless
// require_approval is set (then pending). Remembering existing content (same
// fingerprint, or a near duplicate) re-asserts that memory instead of adding
// a new one; explicit re-assertions do not count as extra hits.
func (s *Service) Remember(ctx context.Context, cfg config.MemoryConfig, ws string, kind Kind, content, scope string) (Memory, error) {
	if !cfg.Enabled {
		return Memory{}, ErrDisabled
	}
	k, err := ParseKind(string(kind))
	if err != nil {
		return Memory{}, err
	}
	ws = cleanWS(ws)
	c := Sanitize(content, MaxContentBytes)
	if c == "" {
		return Memory{}, ErrEmptyContent
	}
	sc := ""
	if strings.TrimSpace(scope) != "" {
		r, ok := relPath(ws, scope)
		if !ok {
			return Memory{}, fmt.Errorf("memory: scope %q is outside the workspace", scope)
		}
		sc = strings.TrimSuffix(r, "/")
	}
	now := s.nowMS()
	var out row
	err = s.st.Write(ctx, func(tx *sql.Tx) error {
		res, err := consolidate(ctx, tx, cfg, consolidateInput{
			ws: ws, kind: k, content: c, scope: sc, ev: Evidence{Source: SourceUser},
			conf: 1, explicit: true, actor: "user",
		}, now)
		if err != nil {
			return err
		}
		out, err = getMemory(ctx, tx, res.id)
		return err
	})
	if err != nil {
		return Memory{}, fmt.Errorf("memory: remember: %w", err)
	}
	return out.Memory, nil
}

// --- List / Search ------------------------------------------------------------

func wsFilter(ws string) (string, []any) {
	switch ws = strings.TrimSpace(ws); ws {
	case "*":
		return "1=1", nil
	case "":
		return "m.workspace_root = ''", nil
	}
	return "m.workspace_root IN (?, '')", []any{cleanWS(ws)}
}

// List pages memories for governance UIs. ws selects a workspace (its
// memories plus global ones), "" only global memories and "*" every
// workspace. status is a Status or ""/"all". A non-empty query ranks by
// BM25; otherwise the newest changes come first. limit defaults to 50 (max
// 500).
func (s *Service) List(ctx context.Context, ws string, status string, query string, offset, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	offset = max(offset, 0)
	where, args := wsFilter(ws)
	if st := strings.TrimSpace(status); st != "" && !strings.EqualFold(st, "all") {
		v, err := ParseStatus(st)
		if err != nil {
			return nil, err
		}
		where += " AND m.status = ?"
		args = append(args, string(v))
	}
	var rows []row
	var err error
	if q := ftsQuery(query, 32); q != "" {
		rows, err = queryMemories(ctx, s.st.DB(), "SELECT "+memColsM+` FROM memories_fts JOIN memories m ON m.id = memories_fts.rowid
			WHERE memories_fts MATCH ? AND `+where+` ORDER BY bm25(memories_fts, 1.0, 0.25, 0.5), m.id LIMIT ? OFFSET ?`,
			append(append([]any{q}, args...), limit, offset)...)
	} else {
		rows, err = queryMemories(ctx, s.st.DB(), "SELECT "+memColsM+" FROM memories m WHERE "+where+" ORDER BY m.updated_at DESC, m.id DESC LIMIT ? OFFSET ?",
			append(args, limit, offset)...)
	}
	if err != nil {
		return nil, fmt.Errorf("memory: list: %w", err)
	}
	return memoriesOf(rows), nil
}

func memoriesOf(rows []row) []Memory {
	out := make([]Memory, len(rows))
	for i, r := range rows {
		out[i] = r.Memory
	}
	return out
}

// Search is the model-facing full-text search over injectable (active and
// pinned) memories of ws plus global ones, ranked by BM25 weighted by
// utility. An empty query returns the most useful memories. limit defaults
// to 8 (max 50).
func (s *Service) Search(ctx context.Context, ws, query string, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 8
	}
	limit = min(limit, 50)
	where, args := wsFilter(ws)
	where += " AND m.status IN ('active','pinned')"
	q := ftsQuery(query, 32)
	if q == "" {
		rows, err := queryMemories(ctx, s.st.DB(), "SELECT "+memColsM+" FROM memories m WHERE "+where+
			" ORDER BY (m.status = 'pinned') DESC, m.utility DESC, m.updated_at DESC, m.id LIMIT ?", append(args, limit)...)
		if err != nil {
			return nil, fmt.Errorf("memory: search: %w", err)
		}
		return memoriesOf(rows), nil
	}
	type scored struct {
		r     row
		score float64
	}
	rs, err := s.st.DB().QueryContext(ctx, "SELECT "+memColsM+`, bm25(memories_fts, 1.0, 0.25, 0.5) AS bm FROM memories_fts JOIN memories m ON m.id = memories_fts.rowid
		WHERE memories_fts MATCH ? AND `+where+` ORDER BY bm, m.id LIMIT 200`, append([]any{q}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("memory: search: %w", err)
	}
	defer rs.Close()
	var all []scored
	for rs.Next() {
		var bm float64
		r, err := scanMemory(rs, &bm)
		if err != nil {
			return nil, err
		}
		score := -bm * (0.5 + clamp01(r.Utility))
		if r.Status == StatusPinned {
			score *= 1.2
		}
		all = append(all, scored{r, score})
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return all[i].r.ID < all[j].r.ID
	})
	out := make([]Memory, 0, min(limit, len(all)))
	for _, sc := range all {
		if len(out) == limit {
			break
		}
		out = append(out, sc.r.Memory)
	}
	return out, nil
}

// --- Act / Audit --------------------------------------------------------------

// Act applies a governance action: approve (pending → active), pin, unpin
// (pinned → active), archive, restore (stale/archived → active), delete
// (permanent; leaves a tombstone so the content is not re-learned) or edit
// (replace content). Re-applying an action whose target state already holds
// is a no-op. Every change is audited with actor ("" = "user") and note. For
// delete the returned Memory is the removed one.
func (s *Service) Act(ctx context.Context, id int64, action, content, note, actor string) (Memory, error) {
	action = strings.ToLower(strings.TrimSpace(action))
	if actor = strings.TrimSpace(actor); actor == "" {
		actor = "user"
	}
	actor = capBytes(flatten(Sanitize(actor, 64)), 64)
	note = Sanitize(note, 500)
	switch action {
	case ActionApprove, ActionPin, ActionUnpin, ActionArchive, ActionRestore, ActionDelete, ActionEdit:
	default:
		return Memory{}, fmt.Errorf("%w %q (want approve, pin, unpin, archive, restore, delete or edit)", ErrInvalidAction, action)
	}
	var newContent string
	if action == ActionEdit {
		if newContent = Sanitize(content, MaxContentBytes); newContent == "" {
			return Memory{}, ErrEmptyContent
		}
	}
	now := s.nowMS()
	var out Memory
	err := s.st.Write(ctx, func(tx *sql.Tx) error {
		cur, err := getMemory(ctx, tx, id)
		if err != nil {
			return err
		}
		out = cur.Memory
		detail := map[string]any{"from": string(cur.Status)}
		if note != "" {
			detail["note"] = note
		}
		setStatus := func(to Status, clearReason bool) error {
			reason := cur.StaleReason
			if clearReason {
				reason = ""
			}
			detail["to"] = string(to)
			if _, err := tx.ExecContext(ctx, "UPDATE memories SET status=?, stale_reason=?, updated_at=? WHERE id=?", string(to), reason, now, id); err != nil {
				return err
			}
			return audit(ctx, tx, id, action, actor, detail, now)
		}
		invalid := func() error {
			return fmt.Errorf("%w: cannot %s a %s memory", ErrInvalidTransition, action, cur.Status)
		}
		switch action {
		case ActionApprove:
			switch cur.Status {
			case StatusActive, StatusPinned:
				return nil
			case StatusPending:
				err = setStatus(StatusActive, false)
			default:
				return invalid()
			}
		case ActionPin:
			switch cur.Status {
			case StatusPinned:
				return nil
			case StatusArchived:
				return invalid()
			default:
				err = setStatus(StatusPinned, true)
			}
		case ActionUnpin:
			switch cur.Status {
			case StatusPinned:
				err = setStatus(StatusActive, false)
			case StatusActive:
				return nil
			default:
				return invalid()
			}
		case ActionArchive:
			if cur.Status == StatusArchived {
				return nil
			}
			err = setStatus(StatusArchived, false)
		case ActionRestore:
			switch cur.Status {
			case StatusActive, StatusPinned:
				return nil
			case StatusStale, StatusArchived:
				err = setStatus(StatusActive, true)
			default:
				return invalid()
			}
		case ActionDelete:
			detail["kind"] = string(cur.Kind)
			detail["content"] = cur.Content
			if _, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id=?", id); err != nil {
				return err
			}
			if err := setTombstone(ctx, tx, cur.Workspace, cur.fp, cur.Content, now); err != nil {
				return err
			}
			return audit(ctx, tx, id, action, actor, detail, now)
		case ActionEdit:
			if newContent == cur.Content {
				return nil
			}
			fp := Fingerprint(cur.Kind, newContent)
			if fp != cur.fp {
				var other int64
				qerr := tx.QueryRowContext(ctx, "SELECT id FROM memories WHERE workspace_root=? AND fingerprint=? AND id<>?", cur.Workspace, fp, id).Scan(&other)
				if qerr == nil {
					return fmt.Errorf("%w: memory #%d already has this content", ErrDuplicate, other)
				}
				if !errors.Is(qerr, sql.ErrNoRows) {
					return qerr
				}
			}
			detail["old"] = cur.Content
			if _, err := tx.ExecContext(ctx, "UPDATE memories SET content=?, fingerprint=?, updated_at=? WHERE id=?", newContent, fp, now, id); err != nil {
				return err
			}
			err = audit(ctx, tx, id, action, actor, detail, now)
		}
		if err != nil {
			return err
		}
		r, err := getMemory(ctx, tx, id)
		if err != nil {
			return err
		}
		out = r.Memory
		return nil
	})
	if err != nil {
		return Memory{}, fmt.Errorf("memory: %s #%d: %w", action, id, err)
	}
	return out, nil
}

// Audit returns a memory's audit trail, oldest first. It also works for
// deleted and pruned memories; ErrNotFound when the id never existed.
func (s *Service) Audit(ctx context.Context, id int64) ([]AuditEntry, error) {
	rs, err := s.st.DB().QueryContext(ctx, "SELECT id, memory_id, action, actor, detail, created_at FROM memory_audit WHERE memory_id=? ORDER BY created_at, id", id)
	if err != nil {
		return nil, fmt.Errorf("memory: audit: %w", err)
	}
	defer rs.Close()
	var out []AuditEntry
	for rs.Next() {
		var e AuditEntry
		var at int64
		if err := rs.Scan(&e.ID, &e.MemoryID, &e.Action, &e.Actor, &e.Detail, &at); err != nil {
			return nil, err
		}
		e.CreatedAt = msTime(at)
		out = append(out, e)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		if _, err := getMemory(ctx, s.st.DB(), id); err != nil {
			return nil, fmt.Errorf("memory: audit #%d: %w", id, err)
		}
	}
	return out, nil
}
