package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
)

// Retention keeps the database and Shadow Git bounded. Append-only records
// are dropped after a window; per-conversation transcript data goes once the
// conversation has been idle for convIdleRetention (it is rebuilt from the
// transcript file if the conversation resumes); Shadow Git keeps the newest
// checkpointKeep checkpoints per conversation and anything younger than
// checkpointMaxAge. The sweep runs at most once per retentionEvery; `agy-x
// ctl gc` runs it at once.
const (
	retentionEvery         = 24 * time.Hour
	hookEventRetention     = 14 * 24 * time.Hour
	policyAuditRetention   = 90 * 24 * time.Hour
	escalationRetention    = 30 * 24 * time.Hour
	memoryAuditRetention   = 180 * 24 * time.Hour
	convIdleRetention      = 30 * 24 * time.Hour
	turnRetention          = 400 * 24 * time.Hour // cost analytics reaches back 365 days
	checkpointKeep         = 200
	checkpointMaxAge       = 14 * 24 * time.Hour
	shadowWorkspacesPerRun = 16
	retentionKVKey         = "retention.last_run"
)

// gcReport is what one retention run removed.
type gcReport struct {
	Rows        map[string]int64 `json:"rows"`
	Checkpoints map[string]int   `json:"checkpoints"` // workspace → pruned
	Errors      []string         `json:"errors,omitempty"`
	// Repaired lists derived data that failed its check and was rebuilt.
	Repaired []string `json:"repaired,omitempty"`
	Duration string   `json:"duration"`
}

var retentionRunning atomic.Bool

// maybeRetention starts a retention run in the background when the last one
// is older than retentionEvery.
func (d *Daemon) maybeRetention(now time.Time) {
	last, ok, err := d.store.GetKV(d.ctx, retentionKVKey)
	if err != nil {
		return
	}
	if ok {
		if ms, err := strconv.ParseInt(last, 10, 64); err == nil && now.Sub(time.UnixMilli(ms)) < retentionEvery {
			return
		}
	}
	if !retentionRunning.CompareAndSwap(false, true) {
		return
	}
	d.goJob("retention", func(ctx context.Context) {
		defer retentionRunning.Store(false)
		rep := d.runRetention(ctx, "", now)
		d.log.Info("retention", "rows", rep.Rows, "checkpoints", rep.Checkpoints, "errors", rep.Errors, "took", rep.Duration)
	})
}

// runRetention deletes expired rows and prunes Shadow Git for ws ("" = every
// workspace active within convIdleRetention, up to shadowWorkspacesPerRun).
func (d *Daemon) runRetention(ctx context.Context, ws string, now time.Time) gcReport {
	start := time.Now()
	rep := gcReport{Rows: map[string]int64{}, Checkpoints: map[string]int{}}
	ms := func(age time.Duration) int64 { return now.Add(-age).UnixMilli() }
	idleConvs := `SELECT id FROM conversations WHERE last_seen_at < ?`
	stmts := []struct {
		name string
		q    string
		arg  any
	}{
		{"hook_events", `DELETE FROM hook_events WHERE created_at < ?`, ms(hookEventRetention)},
		{"policy_audit", `DELETE FROM policy_audit WHERE created_at < ?`, ms(policyAuditRetention)},
		{"escalations", `DELETE FROM escalations WHERE state <> 'requested' AND updated_at < ?`, ms(escalationRetention)},
		{"memory_audit", `DELETE FROM memory_audit WHERE created_at < ?`, ms(memoryAuditRetention)},
		{"gate_runs", `DELETE FROM gate_runs WHERE created_at < ?`, ms(gateRetention)},
		{"injections", `DELETE FROM injections WHERE conversation_id IN (` + idleConvs + `)`, ms(convIdleRetention)},
		{"compactions", `DELETE FROM compactions WHERE conversation_id IN (` + idleConvs + `)`, ms(convIdleRetention)},
		{"transcript_steps", `DELETE FROM transcript_steps WHERE conversation_id IN (` + idleConvs + `)`, ms(convIdleRetention)},
		{"transcript_cursors", `DELETE FROM transcript_cursors WHERE conversation_id IN (` + idleConvs + `)`, ms(convIdleRetention)},
		{"circuit_state", `DELETE FROM circuit_state WHERE conversation_id IN (` + idleConvs + `)`, ms(convIdleRetention)},
		{"turns", `DELETE FROM turns WHERE ended_at > 0 AND ended_at < ?`, ms(turnRetention)},
	}
	for _, s := range stmts {
		var n int64
		err := d.store.Write(ctx, func(tx storeTx) error {
			res, err := tx.Exec(s.q, s.arg)
			if err != nil {
				return err
			}
			n, _ = res.RowsAffected()
			return nil
		})
		if err != nil {
			if !errors.Is(err, store.ErrClosed) && ctx.Err() == nil {
				rep.Errors = append(rep.Errors, s.name+": "+err.Error())
			}
			continue
		}
		if n > 0 {
			rep.Rows[s.name] = n
		}
	}
	if n, err := d.trimGateRuns(ctx); err != nil {
		rep.Errors = append(rep.Errors, "gate_runs: "+err.Error())
	} else if n > 0 {
		rep.Rows["gate_runs"] += n
	}
	for _, w := range d.retentionWorkspaces(ctx, ws, now) {
		if ctx.Err() != nil {
			break
		}
		n, err := d.pruneShadow(ctx, w, now)
		if err != nil {
			rep.Errors = append(rep.Errors, "shadow "+w+": "+err.Error())
			continue
		}
		if n > 0 {
			rep.Checkpoints[w] = n
		}
	}
	rebuilt, err := d.store.Optimize(ctx)
	if rebuilt {
		d.log.Warn("retention: the memory search index failed its integrity check and was rebuilt from the memories table")
		rep.Repaired = append(rep.Repaired, "memory search index (rebuilt from the memories table)")
	}
	if err != nil && ctx.Err() == nil {
		rep.Errors = append(rep.Errors, "optimize: "+err.Error())
	}
	_ = d.store.SetKV(ctx, retentionKVKey, strconv.FormatInt(now.UnixMilli(), 10))
	rep.Duration = time.Since(start).Round(time.Millisecond).String()
	return rep
}

// trimGateRuns keeps the newest gateKeepPerConv runs of each conversation.
func (d *Daemon) trimGateRuns(ctx context.Context) (int64, error) {
	var n int64
	err := d.store.Write(ctx, func(tx storeTx) error {
		res, err := tx.Exec(`DELETE FROM gate_runs WHERE id IN (
  SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY conversation_id ORDER BY id DESC) AS rn FROM gate_runs) WHERE rn > ?)`, gateKeepPerConv)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

func (d *Daemon) retentionWorkspaces(ctx context.Context, ws string, now time.Time) []string {
	if ws != "" {
		return []string{ws}
	}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT workspace_root, MAX(last_seen_at) AS seen FROM conversations
WHERE workspace_root <> '' GROUP BY workspace_root HAVING seen >= ? ORDER BY seen DESC LIMIT ?`,
		now.Add(-convIdleRetention).UnixMilli(), shadowWorkspacesPerRun)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var w string
		var seen int64
		if rows.Scan(&w, &seen) == nil {
			out = append(out, w)
		}
	}
	return out
}

// pruneShadow prunes a workspace's Shadow Git and drops the index rows of
// checkpoints that no longer exist there.
func (d *Daemon) pruneShadow(ctx context.Context, ws string, now time.Time) (int, error) {
	// Worktree branch pins live in the user's repository and expire on
	// their own clock (a day after the archive they back), with or without
	// Shadow Git.
	if err := d.pruneWorktreeArchiveRefs(ctx, ws, now); err != nil {
		d.log.Warn("retention: worktree archive pins", "workspace", ws, "err", err)
	}
	sh := d.shadow(ctx, ws)
	if sh == nil {
		return 0, nil
	}
	n, err := sh.Prune(ctx, checkpointKeep, checkpointMaxAge)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	live, err := sh.List(ctx, "", 0)
	if err != nil {
		return n, err
	}
	keep := make(map[string]bool, len(live))
	for _, c := range live {
		keep[c.ID] = true
	}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT id FROM checkpoints WHERE workspace_root=?`, ws)
	if err != nil {
		return n, err
	}
	var gone []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && !keep[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	if len(gone) == 0 {
		return n, nil
	}
	return n, d.store.Write(ctx, func(tx storeTx) error {
		for _, id := range gone {
			if _, err := tx.Exec(`DELETE FROM checkpoint_blobs WHERE checkpoint_id=?`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM checkpoints WHERE id=?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// rpcCtlGC runs retention now (`agy-x ctl gc`), for one workspace or all.
func (d *Daemon) rpcCtlGC(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Workspace string `json:"workspace"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, "ctl.gc: %v", err)
		}
	}
	if !retentionRunning.CompareAndSwap(false, true) {
		return nil, protocol.Errorf(protocol.CodeUnavailable, "a retention run is already in progress")
	}
	defer retentionRunning.Store(false)
	rep := d.runRetention(ctx, p.Workspace, time.Now())
	if len(rep.Errors) > 0 {
		d.log.Warn("ctl gc finished with errors", "errors", rep.Errors)
	}
	return rep, nil
}

// String renders the report for `agy-x ctl gc`.
func (r gcReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "gc finished in %s\n", r.Duration)
	for _, k := range slices.Sorted(maps.Keys(r.Rows)) {
		fmt.Fprintf(&b, "  %-20s %d row(s) removed\n", k, r.Rows[k])
	}
	for _, k := range slices.Sorted(maps.Keys(r.Checkpoints)) {
		fmt.Fprintf(&b, "  checkpoints %s: %d pruned\n", k, r.Checkpoints[k])
	}
	for _, e := range r.Errors {
		b.WriteString("  error: " + e + "\n")
	}
	return b.String()
}
