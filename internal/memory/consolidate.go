package memory

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/amemiya02/agy-x/internal/config"
)

// Consolidation folds one candidate into the memories table inside a write
// transaction: tombstone check, exact fingerprint match, then FTS5 candidates
// of the same kind compared by token Jaccard (≥ MergeJaccard), otherwise a
// new memory. Shared by Govern (staging rows) and Remember (explicit facts).

type consolidateInput struct {
	ws, content, scope string
	kind               Kind
	ev                 Evidence
	conf               float64
	stagingID          int64
	explicit           bool   // Remember or an x_memory_remember call
	actor              string // audit actor
}

type consolidateOutcome int

const (
	outcomeCreated consolidateOutcome = iota + 1
	outcomeMerged
	outcomeSkipped
)

type consolidateResult struct {
	id      int64
	outcome consolidateOutcome
}

// initialUtility maps extraction confidence to a starting utility in
// [0.25, 0.75]; explicit facts start at RememberUtility.
func initialUtility(conf float64, explicit bool) float64 {
	if explicit {
		return RememberUtility
	}
	return 0.25 + 0.5*clamp01(conf)
}

func initialStatus(cfg config.MemoryConfig, utility float64, explicit bool) Status {
	switch {
	case cfg.RequireApproval:
		return StatusPending
	case explicit || utility >= ActivationUtility:
		return StatusActive
	}
	return StatusPending
}

func consolidate(ctx context.Context, tx *sql.Tx, cfg config.MemoryConfig, in consolidateInput, now int64) (consolidateResult, error) {
	fp := Fingerprint(in.kind, in.content)
	if in.explicit {
		if err := clearTombstone(ctx, tx, in.ws, fp); err != nil {
			return consolidateResult{}, err
		}
	} else if dead, err := tombstoned(ctx, tx, in.ws, fp); err != nil {
		return consolidateResult{}, err
	} else if dead {
		return consolidateResult{outcome: outcomeSkipped}, nil
	}

	ex, err := scanMemory(tx.QueryRowContext(ctx, "SELECT "+memCols+" FROM memories WHERE workspace_root=? AND fingerprint=?", in.ws, fp))
	switch {
	case err == nil:
		if ex.Status == StatusArchived && !in.explicit {
			actor, _, ok, err := lastAudit(ctx, tx, ex.ID, ActionArchive)
			if err != nil {
				return consolidateResult{}, err
			}
			if ok && actor != "system" {
				// A person archived it: do not resurrect it from transcripts.
				return consolidateResult{id: ex.ID, outcome: outcomeSkipped}, nil
			}
		}
		return mergeInto(ctx, tx, cfg, ex, in, "exact", 1, now)
	case !errors.Is(err, sql.ErrNoRows):
		return consolidateResult{}, err
	}

	if q := ftsQuery(in.content, 24); q != "" {
		cands, err := queryMemories(ctx, tx, "SELECT "+memColsM+` FROM memories_fts JOIN memories m ON m.id = memories_fts.rowid
			WHERE memories_fts MATCH ? AND m.workspace_root = ? AND m.kind = ? AND m.status <> 'archived'
			ORDER BY bm25(memories_fts, 1.0, 0.25, 0.5), m.id LIMIT 20`, q, in.ws, string(in.kind))
		if err != nil {
			return consolidateResult{}, err
		}
		want := tokenSet(in.content)
		var best *row
		bestJ := 0.0
		for i := range cands {
			if j := jaccard(want, tokenSet(cands[i].Content)); j > bestJ {
				best, bestJ = &cands[i], j
			}
		}
		if best != nil && bestJ >= MergeJaccard {
			return mergeInto(ctx, tx, cfg, *best, in, "similar", bestJ, now)
		}
	}

	u := initialUtility(in.conf, in.explicit)
	status := initialStatus(cfg, u, in.explicit)
	res, err := tx.ExecContext(ctx, `INSERT INTO memories(workspace_root, kind, content, scope_path, fingerprint, evidence_json, status, utility, hits, injections, stale_reason, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,1,0,'',?,?)`, in.ws, string(in.kind), in.content, in.scope, fp, encodeEvidence(in.ev), string(status), u, now, now)
	if err != nil {
		return consolidateResult{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return consolidateResult{}, err
	}
	action := AuditPromote
	if in.explicit {
		action = AuditRemember
	}
	detail := map[string]any{"status": string(status), "utility": round3(u), "confidence": round3(in.conf), "source": in.ev.Source}
	if in.stagingID > 0 {
		detail["staging"] = in.stagingID
	}
	if in.ev.Conversation != "" {
		detail["conversation"] = in.ev.Conversation
	}
	if err := audit(ctx, tx, id, action, in.actor, detail, now); err != nil {
		return consolidateResult{}, err
	}
	return consolidateResult{id: id, outcome: outcomeCreated}, nil
}

// mergeInto reinforces ex with the candidate: one more hit, utility pulled
// towards 1 by the candidate's confidence (u += (1−u)·confidence), evidence unioned,
// scope widened to the common ancestor. Explicit re-assertions of an
// explicit memory are idempotent (no extra hit).
func mergeInto(ctx context.Context, tx *sql.Tx, cfg config.MemoryConfig, ex row, in consolidateInput, match string, sim float64, now int64) (consolidateResult, error) {
	reinforce := !(in.explicit && isExplicitSource(ex.Evidence.Source))
	u, hits := clamp01(ex.Utility), ex.Hits
	if reinforce {
		hits++
		u += (1 - u) * clamp01(in.conf)
	}
	if in.explicit {
		u = math.Max(u, RememberUtility)
	}
	u = clamp01(u)
	ev := mergeEvidence(ex.Evidence, in.ev)
	if ex.Status == StatusStale && len(in.ev.Files) > 0 {
		// Fresh evidence supersedes the files that vanished; the staleness
		// pass re-checks it.
		ev.Files, ev.Symbols = in.ev.Files, in.ev.Symbols
	}
	scope := commonScope(ex.ScopePath, in.scope)
	status, reason := ex.Status, ex.StaleReason
	action := AuditMerge
	if in.explicit {
		action = AuditRemember
	}
	activated := false
	switch ex.Status {
	case StatusPending:
		if !cfg.RequireApproval && (in.explicit || u >= ActivationUtility) {
			status, activated = StatusActive, true
		}
	case StatusStale:
		if in.explicit {
			status, reason = initialStatus(cfg, u, true), ""
		}
	case StatusArchived:
		status, reason = initialStatus(cfg, u, in.explicit), ""
		if !in.explicit {
			action = AuditRevive
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE memories SET utility=?, hits=?, evidence_json=?, scope_path=?, status=?, stale_reason=?, updated_at=? WHERE id=?",
		u, hits, encodeEvidence(ev), scope, string(status), reason, now, ex.ID); err != nil {
		return consolidateResult{}, err
	}
	detail := map[string]any{"match": match, "hits": hits, "utility": round3(u), "source": in.ev.Source}
	if match == "similar" {
		detail["jaccard"] = round3(sim)
	}
	if in.stagingID > 0 {
		detail["staging"] = in.stagingID
	}
	if in.ev.Conversation != "" {
		detail["conversation"] = in.ev.Conversation
	}
	if status != ex.Status {
		detail["from"], detail["to"] = string(ex.Status), string(status)
	}
	if err := audit(ctx, tx, ex.ID, action, in.actor, detail, now); err != nil {
		return consolidateResult{}, err
	}
	if activated {
		if err := audit(ctx, tx, ex.ID, AuditActivate, "system", map[string]any{"utility": round3(u)}, now); err != nil {
			return consolidateResult{}, err
		}
	}
	return consolidateResult{id: ex.ID, outcome: outcomeMerged}, nil
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
