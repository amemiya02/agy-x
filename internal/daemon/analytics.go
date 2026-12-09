package daemon

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/amemiya02/agy-x/internal/protocol"
)

// Cross-session analytics for the dashboard: token usage per day, model,
// workspace and conversation (from the persisted transcript ledger), hook
// latency percentiles, policy decisions and quality-gate outcomes.

type tokenTotals struct {
	Turns           int     `json:"turns"`
	Conversations   int     `json:"conversations"`
	InputTokens     int64   `json:"inputTokens"`
	CacheReadTokens int64   `json:"cacheReadTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	CacheHitRatio   float64 `json:"cacheHitRatio"`
}

func (t *tokenTotals) ratio() {
	if t.InputTokens > 0 {
		t.CacheHitRatio = float64(t.CacheReadTokens) / float64(t.InputTokens)
	}
}

type latencyStats struct {
	Event string  `json:"event"`
	Count int     `json:"count"`
	P50   float64 `json:"p50Ms"`
	P95   float64 `json:"p95Ms"`
	P99   float64 `json:"p99Ms"`
	Max   float64 `json:"maxMs"`
}

func (d *Daemon) toolAppAnalytics(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Days int `json:"days"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	days := clampLimit(a.Days, 14, 365)
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	ws := t.Workspace
	db := d.store.DB()
	data := map[string]any{"days": days, "since": since, "workspace": ws}

	wsFilter := ""
	args := []any{since}
	if ws != "" {
		wsFilter = " AND c.workspace_root = ?"
		args = append(args, ws)
	}

	// Totals and per day.
	var total tokenTotals
	type dayRow struct {
		Day string `json:"day"`
		tokenTotals
	}
	var daily []dayRow
	rows, err := db.QueryContext(ctx, `SELECT date(t.started_at/1000, 'unixepoch', 'localtime') AS day, COUNT(*), COUNT(DISTINCT t.conversation_id),
  COALESCE(SUM(t.input_tokens),0), COALESCE(SUM(t.cache_read_tokens),0), COALESCE(SUM(t.output_tokens),0)
FROM turns t JOIN conversations c ON c.id = t.conversation_id
WHERE t.started_at >= ?`+wsFilter+` GROUP BY day ORDER BY day`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r dayRow
		if err := rows.Scan(&r.Day, &r.Turns, &r.Conversations, &r.InputTokens, &r.CacheReadTokens, &r.OutputTokens); err != nil {
			rows.Close()
			return nil, err
		}
		r.ratio()
		daily = append(daily, r)
		total.Turns += r.Turns
		total.InputTokens += r.InputTokens
		total.CacheReadTokens += r.CacheReadTokens
		total.OutputTokens += r.OutputTokens
	}
	rows.Close()
	_ = db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT t.conversation_id) FROM turns t JOIN conversations c ON c.id = t.conversation_id WHERE t.started_at >= ?`+wsFilter, args...).Scan(&total.Conversations)
	total.ratio()
	data["totals"] = total
	data["daily"] = daily

	// Per model (planner responses carry the usage).
	type modelRow struct {
		Model string `json:"model"`
		tokenTotals
	}
	var models []modelRow
	rows, err = db.QueryContext(ctx, `SELECT s.model, COUNT(*), COUNT(DISTINCT s.conversation_id),
  COALESCE(SUM(s.input_tokens),0), COALESCE(SUM(s.cache_read_tokens),0), COALESCE(SUM(s.output_tokens),0)
FROM transcript_steps s JOIN conversations c ON c.id = s.conversation_id
WHERE s.created_at >= ? AND s.model <> ''`+wsFilter+` GROUP BY s.model ORDER BY 4 DESC`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r modelRow
		if err := rows.Scan(&r.Model, &r.Turns, &r.Conversations, &r.InputTokens, &r.CacheReadTokens, &r.OutputTokens); err != nil {
			rows.Close()
			return nil, err
		}
		r.ratio()
		models = append(models, r)
	}
	rows.Close()
	data["models"] = models

	// Per workspace (all workspaces, for the global dashboard).
	type wsRow struct {
		Workspace string `json:"workspace"`
		tokenTotals
	}
	var workspaces []wsRow
	rows, err = db.QueryContext(ctx, `SELECT c.workspace_root, COUNT(*), COUNT(DISTINCT t.conversation_id),
  COALESCE(SUM(t.input_tokens),0), COALESCE(SUM(t.cache_read_tokens),0), COALESCE(SUM(t.output_tokens),0)
FROM turns t JOIN conversations c ON c.id = t.conversation_id
WHERE t.started_at >= ? GROUP BY c.workspace_root ORDER BY 4 DESC LIMIT 50`, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r wsRow
		if err := rows.Scan(&r.Workspace, &r.Turns, &r.Conversations, &r.InputTokens, &r.CacheReadTokens, &r.OutputTokens); err != nil {
			rows.Close()
			return nil, err
		}
		r.ratio()
		workspaces = append(workspaces, r)
	}
	rows.Close()
	data["workspaces"] = workspaces

	// Heaviest conversations.
	type convRow struct {
		ID        string `json:"id"`
		Workspace string `json:"workspace"`
		Model     string `json:"model"`
		Title     string `json:"title"`
		LastSeen  int64  `json:"lastSeen"`
		tokenTotals
	}
	var convs []convRow
	rows, err = db.QueryContext(ctx, `SELECT c.id, c.workspace_root, c.model, c.last_user_input, c.last_seen_at, COUNT(*),
  COALESCE(SUM(t.input_tokens),0), COALESCE(SUM(t.cache_read_tokens),0), COALESCE(SUM(t.output_tokens),0)
FROM turns t JOIN conversations c ON c.id = t.conversation_id
WHERE t.started_at >= ?`+wsFilter+` GROUP BY c.id ORDER BY 7 DESC LIMIT 15`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r convRow
		if err := rows.Scan(&r.ID, &r.Workspace, &r.Model, &r.Title, &r.LastSeen, &r.Turns, &r.InputTokens, &r.CacheReadTokens, &r.OutputTokens); err != nil {
			rows.Close()
			return nil, err
		}
		r.Title = truncateRunes(r.Title, 120)
		r.Conversations = 1
		r.ratio()
		convs = append(convs, r)
	}
	rows.Close()
	data["conversations"] = convs

	lat, err := hookLatencies(ctx, db, since)
	if err != nil {
		return nil, err
	}
	data["hookLatency"] = lat

	decisions := map[string]int{}
	pargs := []any{since}
	pf := ""
	if ws != "" {
		pf = " AND workspace_root = ?"
		pargs = append(pargs, ws)
	}
	rows, err = db.QueryContext(ctx, `SELECT decision, COUNT(*) FROM policy_audit WHERE created_at >= ?`+pf+` GROUP BY decision`, pargs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var dec string
		var n int
		if rows.Scan(&dec, &n) == nil {
			if dec == "" {
				dec = "pass-through"
			}
			decisions[dec] = n
		}
	}
	rows.Close()
	data["policyDecisions"] = decisions

	gates := map[string]int{}
	rows, err = db.QueryContext(ctx, `SELECT status, COUNT(*) FROM gate_runs WHERE created_at >= ?`+pf+` GROUP BY status`, pargs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var st string
		var n int
		if rows.Scan(&st, &n) == nil {
			gates[st] = n
		}
	}
	rows.Close()
	data["gateRuns"] = gates
	return result("", "analytics", ws, data), nil
}

// hookLatencies computes per-event percentiles over the newest 200k events.
func hookLatencies(ctx context.Context, db *sql.DB, since int64) ([]latencyStats, error) {
	rows, err := db.QueryContext(ctx, `SELECT event, latency_us FROM hook_events WHERE created_at >= ? ORDER BY id DESC LIMIT 200000`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byEvent := map[string][]int64{}
	for rows.Next() {
		var ev string
		var us int64
		if err := rows.Scan(&ev, &us); err != nil {
			return nil, err
		}
		byEvent[ev] = append(byEvent[ev], us)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]latencyStats, 0, len(byEvent))
	for _, ev := range sortedKeys(byEvent) {
		v := byEvent[ev]
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		pct := func(p float64) float64 {
			i := int(p*float64(len(v)-1) + 0.5)
			return float64(v[i]) / 1000
		}
		out = append(out, latencyStats{Event: ev, Count: len(v), P50: pct(0.50), P95: pct(0.95), P99: pct(0.99), Max: float64(v[len(v)-1]) / 1000})
	}
	return out, nil
}
