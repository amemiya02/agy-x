package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/textutil"
)

// Database helpers shared by the service, governance and injection code.

const memCols = "id, workspace_root, kind, content, scope_path, fingerprint, evidence_json, status, utility, hits, injections, stale_reason, created_at, updated_at, last_used_at"

// memColsM is memCols qualified with the "m." alias.
var memColsM = "m." + strings.ReplaceAll(memCols, ", ", ", m.")

// row is a memory plus the columns Memory does not expose.
type row struct {
	Memory
	fp string
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type scanner interface{ Scan(dest ...any) error }

func msTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func scanMemory(sc scanner, extra ...any) (row, error) {
	var r row
	var kind, status, ev string
	var created, updated int64
	var lastUsed sql.NullInt64
	dest := []any{&r.ID, &r.Workspace, &kind, &r.Content, &r.ScopePath, &r.fp, &ev, &status,
		&r.Utility, &r.Hits, &r.Injections, &r.StaleReason, &created, &updated, &lastUsed}
	if err := sc.Scan(append(dest, extra...)...); err != nil {
		return r, err
	}
	r.Kind, r.Status = Kind(kind), Status(status)
	r.Evidence = decodeEvidence(ev)
	r.CreatedAt, r.UpdatedAt = msTime(created), msTime(updated)
	if lastUsed.Valid {
		t := msTime(lastUsed.Int64)
		r.LastUsedAt = &t
	}
	return r, nil
}

func queryMemories(ctx context.Context, q querier, query string, args ...any) ([]row, error) {
	rs, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		r, err := scanMemory(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

func getMemory(ctx context.Context, q querier, id int64) (row, error) {
	r, err := scanMemory(q.QueryRowContext(ctx, "SELECT "+memCols+" FROM memories WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func decodeEvidence(s string) Evidence {
	var ev Evidence
	if s == "" || s == "{}" {
		return ev
	}
	if json.Unmarshal([]byte(s), &ev) != nil {
		return Evidence{}
	}
	return ev
}

func encodeEvidence(ev Evidence) string {
	b, err := json.Marshal(ev)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// audit appends one memory_audit row. detail is marshalled to JSON.
func audit(ctx context.Context, tx execer, memoryID int64, action, actor string, detail map[string]any, now int64) error {
	if actor == "" {
		actor = "system"
	}
	d := "{}"
	if len(detail) > 0 {
		if b, err := json.Marshal(detail); err == nil {
			d = string(b)
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO memory_audit(memory_id, action, actor, detail, created_at) VALUES(?,?,?,?,?)", memoryID, action, actor, d, now)
	return err
}

// --- evidence normalisation ---------------------------------------------------

const (
	maxEvidenceFiles    = 16
	maxEvidenceSymbols  = 16
	maxEvidenceCommands = 8
	maxEvidenceSteps    = 64
)

// normalizeEvidence makes evidence safe and bounded: workspace-relative
// slash paths only, valid identifiers, sanitised commands, sorted unique
// steps.
func normalizeEvidence(ws string, ev Evidence) Evidence {
	out := Evidence{Conversation: Sanitize(ev.Conversation, 128), Source: Sanitize(ev.Source, 64)}
	out.Conversation = strings.ReplaceAll(out.Conversation, "\n", " ")
	out.Steps = uniqueInts(ev.Steps, maxEvidenceSteps)
	for _, f := range ev.Files {
		if r, ok := relPath(ws, f); ok && r != "" && !containsStr(out.Files, r) && len(out.Files) < maxEvidenceFiles {
			out.Files = append(out.Files, r)
		}
	}
	for _, s := range ev.Symbols {
		s = strings.TrimSpace(s)
		if identRE.MatchString(s) && !containsStr(out.Symbols, s) && len(out.Symbols) < maxEvidenceSymbols {
			out.Symbols = append(out.Symbols, s)
		}
	}
	for _, c := range ev.Commands {
		c = flatten(Sanitize(c, 300))
		if c != "" && !containsStr(out.Commands, c) && len(out.Commands) < maxEvidenceCommands {
			out.Commands = append(out.Commands, c)
		}
	}
	return out
}

func uniqueInts(in []int, max int) []int {
	if len(in) == 0 {
		return nil
	}
	s := append([]int(nil), in...)
	sort.Ints(s)
	out := s[:0]
	for i, v := range s {
		if v < 0 || (i > 0 && v == s[i-1]) {
			continue
		}
		out = append(out, v)
	}
	if len(out) > max {
		out = out[len(out)-max:]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func unionStrs(a, b []string, max int) []string {
	out := append([]string(nil), a...)
	for _, s := range b {
		if len(out) >= max {
			break
		}
		if !containsStr(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// mergeEvidence folds new evidence into old: the most recent conversation
// (with its steps) wins, files/symbols/commands are unioned (bounded).
func mergeEvidence(old, nw Evidence) Evidence {
	out := old
	switch {
	case nw.Conversation == old.Conversation:
		out.Steps = uniqueInts(append(append([]int(nil), old.Steps...), nw.Steps...), maxEvidenceSteps)
	case nw.Conversation != "":
		out.Conversation = nw.Conversation
		out.Steps = uniqueInts(nw.Steps, maxEvidenceSteps)
	}
	out.Files = unionStrs(old.Files, nw.Files, maxEvidenceFiles)
	out.Symbols = unionStrs(old.Symbols, nw.Symbols, maxEvidenceSymbols)
	out.Commands = unionStrs(old.Commands, nw.Commands, maxEvidenceCommands)
	if out.Source == "" {
		out.Source = nw.Source
	}
	return out
}

func isExplicitSource(src string) bool { return src == SourceUser || src == SourceRemember }

// --- tombstones ---------------------------------------------------------------

// A deleted memory leaves a tombstone (kv) so the same content is not
// re-learned from later transcripts; an explicit Remember clears it.

func tombstoneKey(ws, fp string) string {
	return "memory.tombstone:" + textutil.ShortHash(ws) + ":" + fp
}

func tombstoned(ctx context.Context, q querier, ws, fp string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM kv WHERE key=?", tombstoneKey(ws, fp)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func setTombstone(ctx context.Context, tx execer, ws, fp, content string, now int64) error {
	b, _ := json.Marshal(map[string]any{"workspace": ws, "content": capBytes(content, 200), "at": now})
	_, err := tx.ExecContext(ctx, "INSERT INTO kv(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at", tombstoneKey(ws, fp), string(b), now)
	return err
}

func clearTombstone(ctx context.Context, tx execer, ws, fp string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM kv WHERE key=?", tombstoneKey(ws, fp))
	return err
}

// lastAudit returns the actor and time of a memory's latest audit entry with
// the given action (ok=false when there is none).
func lastAudit(ctx context.Context, q querier, id int64, action string) (actor string, at int64, ok bool, err error) {
	err = q.QueryRowContext(ctx, "SELECT actor, created_at FROM memory_audit WHERE memory_id=? AND action=? ORDER BY created_at DESC, id DESC LIMIT 1", id, action).Scan(&actor, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return actor, at, true, nil
}

func clamp01(v float64) float64 {
	switch {
	case v < 0:
		return 0
	case v > 1:
		return 1
	}
	return v
}
