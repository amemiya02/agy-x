package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
)

// Govern is Stage 2 for one workspace ("" = global memories). In order:
//
//  1. decay: utilities of non-pinned live memories are multiplied by
//     2^(-Δt/DecayHalfLife), Δt being the time since the workspace's
//     previous decay (a kv anchor), so repeated runs never double-decay;
//  2. consolidate: pending staging rows are folded into memories (exact
//     fingerprint, then FTS5 candidates + Jaccard ≥ MergeJaccard, else a new
//     memory — pending when require_approval is set or confidence is low);
//  3. prune: active/pending memories whose utility fell below min_utility
//     are deleted (pinned memories never are);
//  4. staleness: evidence files are checked with os.Stat (and git for
//     renames), evidence symbols are searched in their files; missing
//     evidence first marks the memory suspect (stale_reason), and after
//     stale_after the memory becomes stale; returning evidence clears the
//     suspicion or restores a stale memory;
//  5. archive: memories stale for archive_after are archived;
//  6. processed staging rows older than StagingRetention are dropped.
//
// Every change to a memory writes memory_audit (utility decay, a continuous
// function of time, is the one bulk recomputation that is not audited per
// memory). Govern is idempotent — a second run at the same instant changes
// nothing — and safe to run concurrently with Stage, Inject and other Govern
// calls: database work happens in short write transactions whose updates are
// guarded by the state they were decided on, and runs for one workspace are
// serialised. Slow work (stat, git) runs outside transactions.
func (s *Service) Govern(ctx context.Context, cfg config.MemoryConfig, ws string) (GovernReport, error) {
	var rep GovernReport
	if !cfg.Enabled {
		return rep, nil
	}
	ws = cleanWS(ws)
	unlock, err := s.wsLock(ctx, ws)
	if err != nil {
		return rep, err
	}
	defer unlock()
	now := s.nowMS()
	steps := []struct {
		name string
		fn   func() error
	}{
		{"decay", func() error { return s.decay(ctx, ws, now) }},
		{"consolidate", func() error { return s.consolidateStaging(ctx, cfg, ws, now, &rep) }},
		{"prune", func() error { return s.prune(ctx, cfg, ws, now, &rep) }},
		{"staleness", func() error { return s.checkStaleness(ctx, cfg, ws, now, &rep) }},
		{"archive", func() error { return s.archiveStale(ctx, cfg, ws, now, &rep) }},
		{"staging cleanup", func() error { return s.cleanupStaging(ctx, ws, now) }},
	}
	for _, st := range steps {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if err := st.fn(); err != nil {
			return rep, fmt.Errorf("memory: govern %s: %w", st.name, err)
		}
	}
	if rep != (GovernReport{}) {
		s.log.Info("memory: governed", "workspace", ws, "promoted", rep.Promoted, "merged", rep.Merged, "pruned", rep.Pruned,
			"stale", rep.MarkedStale, "archived", rep.Archived, "restored", rep.Restored)
	}
	return rep, nil
}

func decayKey(ws string) string { return "memory.decay_at:" + ws }

// DecayFactor is the utility multiplier for an elapsed duration.
func DecayFactor(elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 1
	}
	return math.Exp2(-float64(elapsed) / float64(DecayHalfLife))
}

func (s *Service) decay(ctx context.Context, ws string, now int64) error {
	return s.st.Write(ctx, func(tx *sql.Tx) error {
		var v string
		err := tx.QueryRowContext(ctx, "SELECT value FROM kv WHERE key=?", decayKey(ws)).Scan(&v)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			last, perr := strconv.ParseInt(v, 10, 64)
			if perr == nil && now <= last {
				return nil // same instant (idempotent) or clock moved back
			}
			if perr == nil {
				f := DecayFactor(time.Duration(now-last) * time.Millisecond)
				if _, err := tx.ExecContext(ctx, "UPDATE memories SET utility = utility * ? WHERE workspace_root=? AND status IN ('active','pending','stale')", f, ws); err != nil {
					return err
				}
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO kv(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
			decayKey(ws), strconv.FormatInt(now, 10), now)
		return err
	})
}

const (
	stagingBatch      = 200
	maxStagingBatches = 100
)

type stagingRow struct {
	id                                int64
	conv, kind, content, scope, evRaw string
	conf                              float64
}

func (s *Service) consolidateStaging(ctx context.Context, cfg config.MemoryConfig, ws string, now int64, rep *GovernReport) error {
	for batch := 0; batch < maxStagingBatches; batch++ {
		rows, err := s.pendingStaging(ctx, ws)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		var promoted, merged int
		err = s.st.Write(ctx, func(tx *sql.Tx) error {
			promoted, merged = 0, 0
			for _, r := range rows {
				res, err := tx.ExecContext(ctx, "UPDATE memory_staging SET processed_at=? WHERE id=? AND processed_at IS NULL", now, r.id)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					continue // another Govern took it
				}
				kind, err := ParseKind(r.kind)
				if err != nil {
					s.log.Warn("memory: dropping staging row with invalid kind", "id", r.id, "kind", r.kind)
					continue
				}
				content := Sanitize(r.content, MaxContentBytes)
				if content == "" {
					continue
				}
				ev := decodeEvidence(r.evRaw)
				if ev.Conversation == "" {
					ev.Conversation = r.conv
				}
				out, err := consolidate(ctx, tx, cfg, consolidateInput{
					ws: ws, kind: kind, content: content, scope: normScope(ws, r.scope), ev: normalizeEvidence(ws, ev),
					conf: r.conf, stagingID: r.id, explicit: ev.Source == SourceRemember, actor: "system",
				}, now)
				if err != nil {
					return err
				}
				switch out.outcome {
				case outcomeCreated:
					promoted++
				case outcomeMerged:
					merged++
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		rep.Promoted += promoted
		rep.Merged += merged
		if len(rows) < stagingBatch {
			return nil
		}
	}
	return nil
}

func (s *Service) pendingStaging(ctx context.Context, ws string) ([]stagingRow, error) {
	rs, err := s.st.DB().QueryContext(ctx, `SELECT id, conversation_id, kind, content, scope_path, evidence_json, confidence
		FROM memory_staging WHERE processed_at IS NULL AND workspace_root=? ORDER BY id LIMIT ?`, ws, stagingBatch)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []stagingRow
	for rs.Next() {
		var r stagingRow
		if err := rs.Scan(&r.id, &r.conv, &r.kind, &r.content, &r.scope, &r.evRaw, &r.conf); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

func (s *Service) prune(ctx context.Context, cfg config.MemoryConfig, ws string, now int64, rep *GovernReport) error {
	if cfg.MinUtility <= 0 {
		return nil
	}
	var pruned int
	err := s.st.Write(ctx, func(tx *sql.Tx) error {
		pruned = 0
		victims, err := queryMemories(ctx, tx, "SELECT "+memCols+" FROM memories WHERE workspace_root=? AND status IN ('active','pending') AND utility < ? ORDER BY id", ws, cfg.MinUtility)
		if err != nil {
			return err
		}
		for _, v := range victims {
			res, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id=? AND status IN ('active','pending') AND utility < ?", v.ID, cfg.MinUtility)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			if err := audit(ctx, tx, v.ID, AuditPrune, "system", map[string]any{
				"utility": round3(v.Utility), "min_utility": cfg.MinUtility, "status": string(v.Status),
				"kind": string(v.Kind), "content": v.Content, "hits": v.Hits,
			}, now); err != nil {
				return err
			}
			pruned++
		}
		return nil
	})
	if err != nil {
		return err
	}
	rep.Pruned += pruned
	return nil
}

func (s *Service) archiveStale(ctx context.Context, cfg config.MemoryConfig, ws string, now int64, rep *GovernReport) error {
	after := max(cfg.ArchiveAfter.Duration, 0)
	cutoff := now - after.Milliseconds()
	var archived int
	err := s.st.Write(ctx, func(tx *sql.Tx) error {
		archived = 0
		rows, err := queryMemories(ctx, tx, "SELECT "+memCols+" FROM memories WHERE workspace_root=? AND status='stale' AND updated_at <= ? ORDER BY id", ws, cutoff)
		if err != nil {
			return err
		}
		for _, r := range rows {
			res, err := tx.ExecContext(ctx, "UPDATE memories SET status='archived', updated_at=? WHERE id=? AND status='stale'", now, r.ID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			if err := audit(ctx, tx, r.ID, ActionArchive, "system", map[string]any{
				"from": string(StatusStale), "to": string(StatusArchived), "stale_reason": r.StaleReason,
				"stale_for": (time.Duration(now-r.UpdatedAt.UnixMilli()) * time.Millisecond).Round(time.Second).String(),
			}, now); err != nil {
				return err
			}
			archived++
		}
		return nil
	})
	if err != nil {
		return err
	}
	rep.Archived += archived
	return nil
}

func (s *Service) cleanupStaging(ctx context.Context, ws string, now int64) error {
	cutoff := now - StagingRetention.Milliseconds()
	return s.st.Exec(ctx, "DELETE FROM memory_staging WHERE workspace_root=? AND processed_at IS NOT NULL AND processed_at < ?", ws, cutoff)
}
