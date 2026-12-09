package transcript

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	maxSummaryBytes = 240
	maxRowError     = 1 << 10
	maxRowUserInput = 4 << 10
	maxRowTarget    = 1 << 10
)

// SaveCursor upserts the tail position of a transcript file.
func SaveCursor(tx *sql.Tx, conv string, c Cursor) error {
	_, err := tx.Exec(`INSERT INTO transcript_cursors(path, conversation_id, inode, offset, size, last_step, updated_at)
VALUES(?,?,?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET conversation_id=excluded.conversation_id, inode=excluded.inode, offset=excluded.offset,
  size=excluded.size, last_step=excluded.last_step, updated_at=excluded.updated_at`,
		c.Path, conv, c.Inode, c.Offset, c.Size, c.LastStep, store.Now())
	if err != nil {
		return fmt.Errorf("transcript: save cursor: %w", err)
	}
	return nil
}

// LoadCursor reads the saved cursor for path. When none is saved it returns
// the fresh cursor Cursor{Path: path, LastStep: -1} and false.
func LoadCursor(db *sql.DB, path string) (Cursor, bool, error) {
	c := Cursor{Path: path, LastStep: -1}
	err := db.QueryRow(`SELECT inode, offset, size, last_step FROM transcript_cursors WHERE path=?`, path).
		Scan(&c.Inode, &c.Offset, &c.Size, &c.LastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return Cursor{Path: path, LastStep: -1}, false, fmt.Errorf("transcript: load cursor: %w", err)
	}
	return c, true, nil
}

// rowCall is the tool data persisted for one call.
type rowCall struct{ name, target, server string }

// SaveSteps upserts steps into transcript_steps (keyed by conversation and
// step index, so re-saving after a restart or replay is idempotent).
// turnOf maps a step index to its turn (pass Ledger.TurnOf; nil stores 0).
//
// Row encoding: content_bytes is the step's payload as the model saw it
// (content, thinking and tool-call arguments, elided bytes included).
// GENERIC rows carry the answered call's tool_name, tool_target and
// tool_server, its exit_code (NULL when the output has none) and a one-line
// summary. PLANNER_RESPONSE rows carry the comma-joined call names in
// tool_name, a JSON array of their targets in tool_target and, when any call
// is an MCP call, the comma-joined servers in tool_server; SaveSteps reads
// these back to pair GENERIC steps whose response was saved by an earlier
// call.
func SaveSteps(tx *sql.Tx, conv string, turnOf func(stepIdx int) int, steps []Step) error {
	if len(steps) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(`INSERT INTO transcript_steps(conversation_id, step_index, turn_index, type, source, status, created_at,
  model, input_tokens, cache_read_tokens, output_tokens, content_bytes, tool_name, tool_target, tool_server, exit_code, error,
  truncated, summary)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(conversation_id, step_index) DO UPDATE SET turn_index=excluded.turn_index, type=excluded.type,
  source=excluded.source, status=excluded.status, created_at=excluded.created_at, model=excluded.model,
  input_tokens=excluded.input_tokens, cache_read_tokens=excluded.cache_read_tokens, output_tokens=excluded.output_tokens,
  content_bytes=excluded.content_bytes, tool_name=excluded.tool_name, tool_target=excluded.tool_target,
  tool_server=excluded.tool_server, exit_code=excluded.exit_code, error=excluded.error, truncated=excluded.truncated,
  summary=excluded.summary`)
	if err != nil {
		return fmt.Errorf("transcript: prepare steps: %w", err)
	}
	defer stmt.Close()

	var pending []rowCall // calls of the latest response not yet answered
	known := false        // pending reflects the response preceding the current step
	for i := range steps {
		s := &steps[i]
		var call rowCall
		switch s.Type {
		case TypePlannerResponse:
			pending = pending[:0]
			for _, c := range s.ToolCalls {
				pending = append(pending, rowCall{name: c.Name, target: clip(c.Target(), maxRowTarget), server: c.Server()})
			}
			known = true
		case TypeGeneric:
			if !known {
				if pending, err = pendingFromDB(tx, conv, s.Index); err != nil {
					return err
				}
				known = true
			}
			if len(pending) > 0 {
				call, pending = pending[0], pending[1:]
			}
		case TypeUserInput, TypeCheckpoint:
			pending, known = pending[:0], true
		}
		if err := saveStep(stmt, conv, turnOf, s, call); err != nil {
			return err
		}
	}
	return nil
}

func saveStep(stmt *sql.Stmt, conv string, turnOf func(int) int, s *Step, call rowCall) error {
	turn := 0
	if turnOf != nil {
		turn = turnOf(s.Index)
	}
	var created int64
	if !s.CreatedAt.IsZero() {
		created = s.CreatedAt.UnixMilli()
	}
	bytes := s.ContentBytes() + s.ThinkingBytes() + s.ArgsElided
	toolName, toolTarget, toolServer := call.name, call.target, call.server
	var exit any
	summary := ""
	switch s.Type {
	case TypePlannerResponse:
		if len(s.ToolCalls) > 0 {
			names := make([]string, len(s.ToolCalls))
			targets := make([]string, len(s.ToolCalls))
			servers := make([]string, len(s.ToolCalls))
			anyServer := false
			for i, c := range s.ToolCalls {
				names[i] = c.Name
				targets[i] = clip(c.Target(), maxRowTarget)
				servers[i] = c.Server()
				anyServer = anyServer || servers[i] != ""
				bytes += valueBytes(c.Args)
			}
			toolName = strings.Join(names, ",")
			if anyServer {
				toolServer = strings.Join(servers, ",")
			}
			raw, err := json.Marshal(targets)
			if err != nil {
				return fmt.Errorf("transcript: encode targets: %w", err)
			}
			toolTarget = string(raw)
		}
		summary = plannerSummary(s)
	case TypeGeneric:
		out := ParseToolOutput(s.Content)
		if out.ExitCode != nil {
			exit = *out.ExitCode
		}
		summary = outputSummary(out, s)
	case TypeUserInput:
		summary = firstLine(UserText(s.Content), maxSummaryBytes)
	case TypeCheckpoint:
		summary = "compaction: " + firstLine(s.Content, maxSummaryBytes-12)
	case TypeErrorMessage:
		summary = firstLine(s.Error+"\n"+s.Content, maxSummaryBytes)
	default:
		summary = firstLine(s.Content, maxSummaryBytes)
	}
	truncated := 0
	if len(s.TruncatedFields) > 0 {
		truncated = 1
	}
	_, err := stmt.Exec(conv, s.Index, turn, s.Type, s.Source, s.Status, created, s.Model, s.InputTokens, s.CacheReadTokens,
		s.OutputTokens, bytes, toolName, toolTarget, toolServer, exit, clip(s.Error, maxRowError), truncated, summary)
	if err != nil {
		return fmt.Errorf("transcript: save step %d: %w", s.Index, err)
	}
	return nil
}

func plannerSummary(s *Step) string {
	if t := firstLine(s.Content, maxSummaryBytes); t != "" {
		return t
	}
	parts := make([]string, 0, len(s.ToolCalls))
	for _, c := range s.ToolCalls {
		p := c.Name
		if t := c.Target(); t != "" {
			p += " " + shortPath(oneLine(t), 60)
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return firstLine(s.Thinking, maxSummaryBytes)
	}
	return clip("→ "+strings.Join(parts, "; "), maxSummaryBytes)
}

func outputSummary(out ToolOutput, s *Step) string {
	if s.Error != "" {
		return firstLine(s.Error, maxSummaryBytes)
	}
	body := out.Body
	if out.ExitCode != nil && *out.ExitCode != 0 {
		if ls := errorHead(body); ls != "" {
			return clip(fmt.Sprintf("exit %d: %s", *out.ExitCode, ls), maxSummaryBytes)
		}
		return fmt.Sprintf("exit %d", *out.ExitCode)
	}
	for body != "" {
		line, rest, _ := strings.Cut(body, "\n")
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "Command exited with code") && t != "Command output:" && t != "Log output:" {
			return clip(t, maxSummaryBytes)
		}
		body = rest
	}
	if out.ExitCode != nil {
		return fmt.Sprintf("exit %d", *out.ExitCode)
	}
	return ""
}

func errorHead(body string) string {
	for _, ln := range textutil.ErrorLines(body, 3, 600) {
		if t := strings.TrimSpace(ln); t != "" && !strings.HasPrefix(t, "Command exited with code") {
			return t
		}
	}
	return ""
}

// pendingFromDB reconstructs the unanswered calls of the response preceding
// a GENERIC step saved by an earlier SaveSteps call.
func pendingFromDB(tx *sql.Tx, conv string, idx int) ([]rowCall, error) {
	var prIdx int
	var typ, names, targets, servers string
	err := tx.QueryRow(`SELECT step_index, type, tool_name, tool_target, tool_server FROM transcript_steps
WHERE conversation_id=? AND step_index<? AND type IN (?,?,?) ORDER BY step_index DESC LIMIT 1`,
		conv, idx, TypePlannerResponse, TypeUserInput, TypeCheckpoint).Scan(&prIdx, &typ, &names, &targets, &servers)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("transcript: pair step %d: %w", idx, err)
	}
	if typ != TypePlannerResponse || names == "" {
		return nil, nil
	}
	var answered int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM transcript_steps WHERE conversation_id=? AND type=? AND step_index>? AND step_index<?`,
		conv, TypeGeneric, prIdx, idx).Scan(&answered); err != nil {
		return nil, fmt.Errorf("transcript: pair step %d: %w", idx, err)
	}
	ns := strings.Split(names, ",")
	var ts []string
	if targets != "" {
		if err := json.Unmarshal([]byte(targets), &ts); err != nil {
			ts = nil
		}
	}
	var ss []string
	if servers != "" {
		ss = strings.Split(servers, ",")
	}
	var calls []rowCall
	for i := answered; i < len(ns); i++ {
		c := rowCall{name: ns[i]}
		if i < len(ts) {
			c.target = ts[i]
		}
		if i < len(ss) {
			c.server = ss[i]
		}
		calls = append(calls, c)
	}
	return calls, nil
}

// SaveTurns upserts turn aggregates into turns. extracted_at (owned by the
// memory extractor) is preserved.
func SaveTurns(tx *sql.Tx, conv string, turns []Turn) error {
	if len(turns) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(`INSERT INTO turns(conversation_id, turn_index, started_at, ended_at, user_input, input_tokens,
  cache_read_tokens, output_tokens, steps, tool_calls)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(conversation_id, turn_index) DO UPDATE SET started_at=excluded.started_at, ended_at=excluded.ended_at,
  user_input=excluded.user_input, input_tokens=excluded.input_tokens, cache_read_tokens=excluded.cache_read_tokens,
  output_tokens=excluded.output_tokens, steps=excluded.steps, tool_calls=excluded.tool_calls`)
	if err != nil {
		return fmt.Errorf("transcript: prepare turns: %w", err)
	}
	defer stmt.Close()
	for _, t := range turns {
		var started, ended int64
		if !t.StartedAt.IsZero() {
			started = t.StartedAt.UnixMilli()
		}
		if !t.EndedAt.IsZero() {
			ended = t.EndedAt.UnixMilli()
		}
		if _, err := stmt.Exec(conv, t.Index, started, ended, clip(t.UserInput, maxRowUserInput), t.InputTokens,
			t.CacheReadTokens, t.OutputTokens, t.Steps, t.ToolCalls); err != nil {
			return fmt.Errorf("transcript: save turn %d: %w", t.Index, err)
		}
	}
	return nil
}
