package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
)

func write(t *testing.T, s *store.Store, fn func(*sql.Tx) error) {
	t.Helper()
	if err := s.Write(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	s := openStore(t)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")

	c, ok, err := LoadCursor(s.DB(), path)
	if err != nil || ok || c != (Cursor{Path: path, LastStep: -1}) {
		t.Fatalf("missing cursor: %+v %v %v", c, ok, err)
	}

	want := Cursor{Path: path, Inode: "16777232:4194304", Offset: 9_876_543_210, Size: 9_876_543_299, LastStep: 50_000}
	before := store.Now()
	write(t, s, func(tx *sql.Tx) error { return SaveCursor(tx, "conv-a", want) })
	got, ok, err := LoadCursor(s.DB(), path)
	if err != nil || !ok || got != want {
		t.Fatalf("round trip: %+v %v %v, want %+v", got, ok, err, want)
	}
	var conv string
	var updated int64
	if err := s.DB().QueryRow(`SELECT conversation_id, updated_at FROM transcript_cursors WHERE path=?`, path).Scan(&conv, &updated); err != nil {
		t.Fatal(err)
	}
	if conv != "conv-a" || updated < before {
		t.Fatalf("conversation %q updated_at %d (before %d)", conv, updated, before)
	}

	// Upsert after a rotation replaces every field.
	want = Cursor{Path: path, Inode: "16777232:4194399", Offset: 120, Size: 120, LastStep: 3}
	write(t, s, func(tx *sql.Tx) error { return SaveCursor(tx, "conv-b", want) })
	if got, _, _ := LoadCursor(s.DB(), path); got != want {
		t.Fatalf("after upsert: %+v, want %+v", got, want)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM transcript_cursors`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows %d %v", n, err)
	}
}

func TestLoadCursorError(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "closed.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	db := st.DB()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	c, ok, err := LoadCursor(db, "/x/transcript.jsonl")
	if err == nil || ok || c != (Cursor{Path: "/x/transcript.jsonl", LastStep: -1}) {
		t.Fatalf("closed db: %+v %v %v", c, ok, err)
	}
}

type stepRow struct {
	Turn                  int
	Type, Source, Status  string
	CreatedAt             int64
	Model                 string
	In, Cache, Out, Bytes int
	ToolName, ToolTarget  string
	ToolServer            string
	Exit                  sql.NullInt64
	Error                 string
	Truncated             int
	Summary               string
}

func loadRows(t *testing.T, db *sql.DB, conv string) map[int]stepRow {
	t.Helper()
	rows, err := db.Query(`SELECT step_index, turn_index, type, source, status, created_at, model, input_tokens, cache_read_tokens,
  output_tokens, content_bytes, tool_name, tool_target, tool_server, exit_code, error, truncated, summary
FROM transcript_steps WHERE conversation_id=? ORDER BY step_index`, conv)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int]stepRow{}
	for rows.Next() {
		var idx int
		var r stepRow
		if err := rows.Scan(&idx, &r.Turn, &r.Type, &r.Source, &r.Status, &r.CreatedAt, &r.Model, &r.In, &r.Cache, &r.Out,
			&r.Bytes, &r.ToolName, &r.ToolTarget, &r.ToolServer, &r.Exit, &r.Error, &r.Truncated, &r.Summary); err != nil {
			t.Fatal(err)
		}
		out[idx] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func saveInBatches(t *testing.T, s *store.Store, conv string, l *Ledger, steps []Step, size int) {
	t.Helper()
	for i := 0; i < len(steps); i += size {
		batch := steps[i:min(i+size, len(steps))]
		write(t, s, func(tx *sql.Tx) error { return SaveSteps(tx, conv, l.TurnOf, batch) })
	}
}

func TestSaveStepsFixture(t *testing.T) {
	s := openStore(t)
	steps := fixtureSteps(t)
	l := fixtureLedger(t)

	// The daemon saves right after Add in bounded batches; batches of 5 and
	// of 1 split responses from their outputs (steps 5, 10, 15, 20, 25 open
	// a batch) and must pair exactly like a single batch does.
	saveInBatches(t, s, "conv-one", l, steps, len(steps))
	saveInBatches(t, s, "conv-five", l, steps, 5)
	saveInBatches(t, s, "conv-single", l, steps, 1)
	one := loadRows(t, s.DB(), "conv-one")
	if len(one) != len(steps) {
		t.Fatalf("%d rows for %d steps", len(one), len(steps))
	}
	for _, conv := range []string{"conv-five", "conv-single"} {
		if got := loadRows(t, s.DB(), conv); !reflect.DeepEqual(got, one) {
			for idx := range one {
				if got[idx] != one[idx] {
					t.Errorf("%s step %d:\n got %+v\nwant %+v", conv, idx, got[idx], one[idx])
				}
			}
		}
	}

	for _, st := range steps {
		r := one[st.Index]
		if r.Type != st.Type || r.Source != st.Source || r.Status != st.Status || r.Model != st.Model ||
			r.In != st.InputTokens || r.Cache != st.CacheReadTokens || r.Out != st.OutputTokens {
			t.Errorf("step %d: row %+v", st.Index, r)
		}
		if r.Turn != l.TurnOf(st.Index) {
			t.Errorf("step %d: turn_index %d, ledger %d", st.Index, r.Turn, l.TurnOf(st.Index))
		}
		if r.CreatedAt != st.CreatedAt.UnixMilli() {
			t.Errorf("step %d: created_at %d, want %d", st.Index, r.CreatedAt, st.CreatedAt.UnixMilli())
		}
		if want := len(st.TruncatedFields) > 0; (r.Truncated == 1) != want {
			t.Errorf("step %d: truncated %d", st.Index, r.Truncated)
		}
		if r.Summary == "" || strings.Contains(r.Summary, "\n") || len(r.Summary) > maxSummaryBytes {
			t.Errorf("step %d: summary %q", st.Index, r.Summary)
		}
		switch st.Type {
		case TypeGeneric:
			rec, ok := l.ToolAt(st.Index)
			if !ok || r.ToolName != rec.Name || r.ToolTarget != rec.Target {
				t.Errorf("step %d: row tool %q %q, ledger %q %q", st.Index, r.ToolName, r.ToolTarget, rec.Name, rec.Target)
			}
			if out := ParseToolOutput(st.Content); (out.ExitCode == nil) != !r.Exit.Valid || (r.Exit.Valid && int(r.Exit.Int64) != *out.ExitCode) {
				t.Errorf("step %d: exit_code %+v", st.Index, r.Exit)
			}
		case TypePlannerResponse:
			if r.Exit.Valid {
				t.Errorf("step %d: response with an exit code", st.Index)
			}
			if len(st.ToolCalls) == 0 {
				if r.ToolName != "" || r.ToolTarget != "" {
					t.Errorf("step %d: text-only response with tool columns %+v", st.Index, r)
				}
				continue
			}
			var names, targets []string
			for _, c := range st.ToolCalls {
				names = append(names, c.Name)
				targets = append(targets, c.Target())
			}
			var got []string
			if err := json.Unmarshal([]byte(r.ToolTarget), &got); err != nil || r.ToolName != strings.Join(names, ",") || !reflect.DeepEqual(got, targets) {
				t.Errorf("step %d: tool_name %q tool_target %q (%v)", st.Index, r.ToolName, r.ToolTarget, err)
			}
		}
	}

	// Spot checks against the fixture's story.
	if r := one[5]; r.ToolName != "run_command" || !strings.Contains(r.ToolTarget, "internal/billing") || !r.Exit.Valid || r.Exit.Int64 != 1 ||
		!strings.HasPrefix(r.Summary, "exit 1: ") {
		t.Errorf("step 5: %+v", r)
	}
	if r := one[10]; r.ToolName != "run_command" || !r.Exit.Valid || r.Exit.Int64 != 0 {
		t.Errorf("step 10: %+v", r)
	}
	if r := one[13]; r.ToolName != "update_steps,run_command" || r.ToolTarget != `["","go test ./..."]` {
		t.Errorf("step 13: %+v", r)
	}
	if r := one[15]; r.ToolTarget != "go test ./..." || r.Exit.Int64 != 1 || r.Bytes < 18342 || r.Truncated != 1 ||
		!strings.Contains(r.Summary, "FAIL: TestCreateOrder") {
		t.Errorf("step 15: %+v", r)
	}
	if r := one[19]; r.ToolName != "read_file,write_file" || r.Bytes < 28013 || r.Model != "gemini-test-flash" {
		t.Errorf("step 19: %+v", r)
	}
	if r := one[20]; r.ToolName != "read_file" || r.ToolTarget != native("/work/shop/internal/api/handler.go") || r.Exit.Valid || r.Bytes < 17000 {
		t.Errorf("step 20: %+v", r)
	}
	if r := one[21]; r.ToolName != "write_file" || r.ToolTarget != native("/work/shop/internal/api/memstore.go") {
		t.Errorf("step 21: %+v", r)
	}
	if r := one[23]; r.Status != StatusRunning || r.ToolName != "run_command" {
		t.Errorf("step 23: %+v", r)
	}
	if r := one[17]; r.Type != TypeErrorMessage || !strings.Contains(r.Error, "RESOURCE_EXHAUSTED") || !strings.Contains(r.Summary, "RESOURCE_EXHAUSTED") {
		t.Errorf("step 17: %+v", r)
	}
	if r := one[18]; !strings.HasPrefix(r.Summary, "compaction: ") || r.Truncated != 1 {
		t.Errorf("step 18: %+v", r)
	}
	if r := one[1]; r.Summary != "Fix the failing TestInvoiceTotals in internal/billing and keep the rounding rules unchanged." || r.Turn != 1 {
		t.Errorf("step 1: %+v", r)
	}
	if r := one[0]; r.Turn != 0 {
		t.Errorf("preamble step in turn %d", r.Turn)
	}

	// Re-saving (a replay after a restart) is idempotent, whatever the
	// batch boundaries.
	saveInBatches(t, s, "conv-five", l, steps, 7)
	saveInBatches(t, s, "conv-five", l, steps[20:], 3)
	if got := loadRows(t, s.DB(), "conv-five"); !reflect.DeepEqual(got, one) {
		t.Fatal("re-save changed rows")
	}
}

func TestSaveStepsEdgeCases(t *testing.T) {
	s := openStore(t)
	write(t, s, func(tx *sql.Tx) error { return SaveSteps(tx, "c", nil, nil) })

	b := newBuilder()
	b.user("Find the open issues about flaky tests.")
	b.planner("m", 100, 0, 20, "", call("mcp_tool", "ServerName", "github", "ToolName", "search_issues", "Arguments", map[string]any{"q": "flaky"}),
		call("mcp_tool", "ServerName", "linear", "ToolName", "list_issues", "Arguments", map[string]any{"team": "core"}))
	b.output(time.Second, `{"items": 3}`)
	b.output(time.Second, `{"issues": []}`)
	b.user("Now summarise them.")
	// An output whose response was never written.
	b.emit(map[string]any{"source": SourceModel, "type": TypeGeneric, "content": "orphan"})
	steps := b.steps(t)

	write(t, s, func(tx *sql.Tx) error { return SaveSteps(tx, "mcp-one", nil, steps) })
	for i := range steps {
		write(t, s, func(tx *sql.Tx) error { return SaveSteps(tx, "mcp-split", nil, steps[i:i+1]) })
	}
	one, split := loadRows(t, s.DB(), "mcp-one"), loadRows(t, s.DB(), "mcp-split")
	if !reflect.DeepEqual(one, split) {
		t.Fatalf("split save differs:\n%+v\n%+v", one, split)
	}
	if r := one[1]; r.ToolName != "mcp_tool,mcp_tool" || r.ToolServer != "github,linear" || r.ToolTarget != `["github/search_issues","linear/list_issues"]` {
		t.Errorf("response row: %+v", r)
	}
	if r := one[2]; r.ToolServer != "github" || r.ToolTarget != "github/search_issues" {
		t.Errorf("first MCP output: %+v", r)
	}
	if r := one[3]; r.ToolServer != "linear" || r.ToolTarget != "linear/list_issues" {
		t.Errorf("second MCP output: %+v", r)
	}
	if r := one[5]; r.ToolName != "" || r.ToolTarget != "" || r.ToolServer != "" {
		t.Errorf("orphan output: %+v", r)
	}
}

func TestSaveTurnsRoundTrip(t *testing.T) {
	s := openStore(t)
	write(t, s, func(tx *sql.Tx) error { return SaveTurns(tx, "c", nil) })

	l := fixtureLedger(t)
	turns := l.Turns()
	write(t, s, func(tx *sql.Tx) error { return SaveTurns(tx, "conv-fixture", turns) })

	type turnRow struct {
		Started, Ended int64
		User           string
		In, Cache, Out int
		Steps, Calls   int
		Extracted      sql.NullInt64
	}
	load := func() map[int]turnRow {
		rows, err := s.DB().Query(`SELECT turn_index, started_at, ended_at, user_input, input_tokens, cache_read_tokens, output_tokens,
  steps, tool_calls, extracted_at FROM turns WHERE conversation_id=?`, "conv-fixture")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int]turnRow{}
		for rows.Next() {
			var i int
			var r turnRow
			if err := rows.Scan(&i, &r.Started, &r.Ended, &r.User, &r.In, &r.Cache, &r.Out, &r.Steps, &r.Calls, &r.Extracted); err != nil {
				t.Fatal(err)
			}
			out[i] = r
		}
		return out
	}
	got := load()
	if len(got) != len(turns) {
		t.Fatalf("%d rows for %d turns", len(got), len(turns))
	}
	for _, tn := range turns {
		r := got[tn.Index]
		ms := func(at time.Time) int64 {
			if at.IsZero() {
				return 0
			}
			return at.UnixMilli()
		}
		if r.Started != ms(tn.StartedAt) || r.Ended != ms(tn.EndedAt) || r.User != tn.UserInput || r.In != tn.InputTokens ||
			r.Cache != tn.CacheReadTokens || r.Out != tn.OutputTokens || r.Steps != tn.Steps || r.Calls != tn.ToolCalls || r.Extracted.Valid {
			t.Errorf("turn %d: row %+v, turn %+v", tn.Index, r, tn)
		}
	}
	if r := got[2]; r.In != 20310 || r.Cache != 40600 || r.Out != 3800 || r.Steps != 15 || r.Calls != 6 {
		t.Errorf("turn 2: %+v", r)
	}

	// The memory extractor marks turn 1; later saves keep the mark while
	// refreshing the aggregates.
	write(t, s, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE turns SET extracted_at=? WHERE conversation_id=? AND turn_index=1`, int64(1234), "conv-fixture")
		return err
	})
	b := newBuilder()
	b.clock = time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	b.idx = 27
	b.planner("m", 10, 20, 30, "", call("read_file", "Path", "/work/shop/README.md"))
	b.output(time.Second, "# shop")
	l.Add(b.steps(t)...)
	turns = l.Turns()
	write(t, s, func(tx *sql.Tx) error { return SaveTurns(tx, "conv-fixture", turns) })
	got = load()
	if r := got[1]; !r.Extracted.Valid || r.Extracted.Int64 != 1234 {
		t.Errorf("extracted_at lost: %+v", r)
	}
	if r := got[2]; r.Steps != 17 || r.Calls != 7 || r.Out != 3830 {
		t.Errorf("turn 2 not refreshed: %+v", r)
	}

	// Long inputs are clipped to the row budget on a rune boundary.
	long := NewLedger("conv-long", config.TranscriptConfig{})
	lb := newBuilder()
	lb.user(strings.Repeat("长", 3000))
	long.Add(lb.steps(t)...)
	write(t, s, func(tx *sql.Tx) error { return SaveTurns(tx, "conv-long", long.Turns()) })
	var user string
	if err := s.DB().QueryRow(`SELECT user_input FROM turns WHERE conversation_id='conv-long' AND turn_index=1`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if len(user) > maxRowUserInput || !strings.HasSuffix(user, "长…") {
		t.Errorf("user_input %d bytes, suffix %q", len(user), user[max(0, len(user)-9):])
	}
}
