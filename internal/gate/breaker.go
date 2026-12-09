package gate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/store"
)

const (
	// historyDefault and historyMax bound History's limit.
	historyDefault = 20
	historyMax     = 200
	// runStatusReleased is the gate_runs status of the run that opened the
	// circuit and produced the blocker report (its gate result was a fail).
	runStatusReleased = CircuitReleased
	// priorAttemptsShown bounds the earlier attempts listed in a blocker report.
	priorAttemptsShown = 10
)

// Breaker implements the Stop decision with the error-hash circuit breaker.
// The circuit of each conversation lives in circuit_state; every decision is
// recorded in gate_runs. All writes go through the store's single writer, and
// each Decide reads and updates the circuit in one transaction, so concurrent
// decisions for different conversations never interfere and decisions for
// the same conversation are serialized.
//
// States: closed (normal; failures count attempts), released (a blocker
// report was issued; every Stop is allowed until ResetTurn). The open state
// exists only for the instant the circuit trips: the Decision that carries
// the blocker report has State open, and the stored state is already
// released.
//
// gate_runs.status is the gate result's status (pass, fail, skipped, error),
// except for the run that tripped the circuit, which is recorded as released.
// gate_runs.attempt is the attempt number within the current circuit: the
// new count for a fail or a trip, the attempt that passed for a pass (the
// counter then resets), and the unchanged count for skipped and error runs,
// which do not consume an attempt. Decision.Attempt is the counter after the
// decision.
type Breaker struct {
	st  *store.Store
	log *slog.Logger
}

// NewBreaker returns a Breaker on st. log may be nil.
func NewBreaker(st *store.Store, log *slog.Logger) *Breaker {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Breaker{st: st, log: log}
}

// circuit is one circuit_state row.
type circuit struct {
	attempts    int
	lastHash    string
	repeatCount int
	state       string
}

func loadCircuit(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, conv string) (circuit, bool, error) {
	c := circuit{state: CircuitClosed}
	err := q.QueryRowContext(ctx, `SELECT attempts, last_hash, repeat_count, state FROM circuit_state WHERE conversation_id = ?`, conv).
		Scan(&c.attempts, &c.lastHash, &c.repeatCount, &c.state)
	if errors.Is(err, sql.ErrNoRows) {
		return circuit{state: CircuitClosed}, false, nil
	}
	if err != nil {
		return circuit{}, false, err
	}
	if c.state == "" {
		c.state = CircuitClosed
	}
	return c, true, nil
}

// Decide records r for the conversation and decides whether the agent may
// stop.
//
//   - pass: the circuit resets (attempts 0, closed); Continue is false.
//   - fail with the circuit released: Continue is false (a blocker report
//     was already issued this turn).
//   - fail otherwise: the attempt counter increments. When r.ErrorHash equals
//     the previous failure's hash, or the counter exceeds maxAttempts, the
//     circuit trips: Continue is true one last time with a Reason starting
//     "BLOCKER REPORT" that tells the model to stop retrying and summarise the
//     blocker for the user, and the circuit is stored as released together
//     with that report. Otherwise Continue is true and Reason is the gate
//     report with an instruction to fix the listed failures.
//   - skipped or error: Continue is false and Reason tells the user what did
//     not run and why; the gate never traps the agent on infrastructure
//     problems. The circuit is unchanged.
//
// maxAttempts below 1 counts as 1.
func (b *Breaker) Decide(ctx context.Context, conv, ws string, maxAttempts int, r Result) (Decision, error) {
	if b == nil || b.st == nil {
		return Decision{}, errors.New("gate: breaker has no store")
	}
	if strings.TrimSpace(conv) == "" {
		return Decision{}, errors.New("gate: conversation id is required")
	}
	switch r.Status {
	case StatusPass, StatusFail, StatusSkipped, StatusError:
	default:
		return Decision{}, fmt.Errorf("gate: unknown result status %q", r.Status)
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	checksJSON, err := json.Marshal(nonNilChecks(r.Checks))
	if err != nil {
		return Decision{}, fmt.Errorf("gate: encode checks: %w", err)
	}
	filesJSON, err := json.Marshal(nonNilFiles(r.Files))
	if err != nil {
		return Decision{}, fmt.Errorf("gate: encode files: %w", err)
	}
	var d Decision
	err = b.st.Write(ctx, func(tx *sql.Tx) error {
		// The store may re-run this function in isolation; derive everything
		// from the transaction.
		d = Decision{}
		cur, _, err := loadCircuit(ctx, tx, conv)
		if err != nil {
			return err
		}
		next := cur
		runStatus := r.Status
		runAttempt := cur.attempts
		blocker := ""
		switch r.Status {
		case StatusPass:
			runAttempt = cur.attempts + 1
			next = circuit{state: CircuitClosed}
			d = Decision{Continue: false, State: CircuitClosed, Attempt: 0, Reason: passReason(r)}
		case StatusSkipped, StatusError:
			d = Decision{Continue: false, State: cur.state, Attempt: cur.attempts, Reason: allowReason(r)}
		case StatusFail:
			if cur.state == CircuitReleased {
				d = Decision{Continue: false, State: CircuitReleased, Attempt: cur.attempts, Reason: releasedReason(r)}
				break
			}
			attempt := cur.attempts + 1
			runAttempt = attempt
			repeated := cur.lastHash != "" && r.ErrorHash != "" && r.ErrorHash == cur.lastHash
			next.attempts = attempt
			next.lastHash = r.ErrorHash
			if repeated {
				next.repeatCount = cur.repeatCount + 1
			} else {
				next.repeatCount = 1
			}
			if repeated || attempt > maxAttempts {
				prior, err := priorAttempts(ctx, tx, conv, attempt)
				if err != nil {
					return err
				}
				blocker = blockerReason(r, attempt, maxAttempts, repeated, prior)
				next.state = CircuitReleased
				runStatus = runStatusReleased
				d = Decision{Continue: true, State: CircuitOpen, Attempt: attempt, Reason: blocker}
			} else {
				next.state = CircuitClosed
				d = Decision{Continue: true, State: CircuitClosed, Attempt: attempt, Reason: retryReason(r, attempt, maxAttempts)}
			}
		}
		now := store.Now()
		if next != cur || blocker != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO circuit_state (conversation_id, attempts, last_hash, repeat_count, state, blocker_report, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(conversation_id) DO UPDATE SET attempts = excluded.attempts, last_hash = excluded.last_hash,
  repeat_count = excluded.repeat_count, state = excluded.state, blocker_report = excluded.blocker_report, updated_at = excluded.updated_at`,
				conv, next.attempts, next.lastHash, next.repeatCount, next.state, blocker, now); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO gate_runs (conversation_id, workspace_root, attempt, status, error_hash, summary, report, checks_json, files_json, duration_ms, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			conv, ws, runAttempt, runStatus, r.ErrorHash, summaryLine(r), r.Report, string(checksJSON), string(filesJSON), r.Duration.Milliseconds(), now)
		return err
	})
	if err != nil {
		return Decision{}, fmt.Errorf("gate: record decision: %w", err)
	}
	b.log.Debug("gate decision", "conversation", conv, "status", r.Status, "continue", d.Continue, "state", d.State, "attempt", d.Attempt)
	return d, nil
}

// ResetTurn closes the conversation's circuit (attempts 0) at the start of a
// new user turn. A conversation without a circuit is left without one.
func (b *Breaker) ResetTurn(ctx context.Context, conv string) error {
	if b == nil || b.st == nil {
		return errors.New("gate: breaker has no store")
	}
	err := b.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE circuit_state SET attempts = 0, last_hash = '', repeat_count = 0, state = ?, blocker_report = '', updated_at = ?
WHERE conversation_id = ?`, CircuitClosed, store.Now(), conv)
		return err
	})
	if err != nil {
		return fmt.Errorf("gate: reset circuit: %w", err)
	}
	return nil
}

// State returns the conversation's circuit state and attempt counter:
// CircuitClosed and 0 when the conversation has no circuit yet. The daemon
// checks it before running the gate so a released circuit skips the run.
func (b *Breaker) State(ctx context.Context, conv string) (string, int, error) {
	if b == nil || b.st == nil {
		return "", 0, errors.New("gate: breaker has no store")
	}
	c, _, err := loadCircuit(ctx, b.st.DB(), conv)
	if err != nil {
		return "", 0, fmt.Errorf("gate: circuit state: %w", err)
	}
	return c.state, c.attempts, nil
}

// History returns the conversation's newest gate runs, newest first. limit
// defaults to 20 and is capped at 200.
func (b *Breaker) History(ctx context.Context, conv string, limit int) ([]RunRecord, error) {
	if b == nil || b.st == nil {
		return nil, errors.New("gate: breaker has no store")
	}
	if limit <= 0 {
		limit = historyDefault
	}
	if limit > historyMax {
		limit = historyMax
	}
	rows, err := b.st.DB().QueryContext(ctx, `SELECT id, conversation_id, workspace_root, attempt, status, error_hash, summary, report, checks_json, files_json, duration_ms, created_at
FROM gate_runs WHERE conversation_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, conv, limit)
	if err != nil {
		return nil, fmt.Errorf("gate: history: %w", err)
	}
	defer rows.Close()
	var out []RunRecord
	for rows.Next() {
		var rr RunRecord
		var checksJSON, filesJSON string
		var created int64
		if err := rows.Scan(&rr.ID, &rr.Conversation, &rr.Workspace, &rr.Attempt, &rr.Status, &rr.ErrorHash, &rr.Summary, &rr.Report, &checksJSON, &filesJSON, &rr.DurationMS, &created); err != nil {
			return nil, fmt.Errorf("gate: history: %w", err)
		}
		if err := json.Unmarshal([]byte(checksJSON), &rr.Checks); err != nil {
			return nil, fmt.Errorf("gate: history: run %d checks: %w", rr.ID, err)
		}
		if err := json.Unmarshal([]byte(filesJSON), &rr.Files); err != nil {
			return nil, fmt.Errorf("gate: history: run %d files: %w", rr.ID, err)
		}
		rr.Checks = nonNilChecks(rr.Checks)
		rr.Files = nonNilFiles(rr.Files)
		rr.CreatedAt = time.UnixMilli(created)
		out = append(out, rr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gate: history: %w", err)
	}
	return out, nil
}

// priorAttempts returns the summaries of the earlier failed attempts of the
// current circuit (attempt numbers below attempt, newest first, stopping at
// the previous circuit's runs), oldest first.
func priorAttempts(ctx context.Context, tx *sql.Tx, conv string, attempt int) ([]string, error) {
	if attempt <= 1 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT attempt, summary, error_hash FROM gate_runs
WHERE conversation_id = ? AND status = ? ORDER BY id DESC LIMIT ?`, conv, StatusFail, priorAttemptsShown)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	want := attempt - 1
	for rows.Next() {
		var n int
		var summary, hash string
		if err := rows.Scan(&n, &summary, &hash); err != nil {
			return nil, err
		}
		if n != want || want < 1 {
			break
		}
		out = append([]string{fmt.Sprintf("attempt %d: %s (error hash %s)", n, summary, hash)}, out...)
		want--
	}
	return out, rows.Err()
}

func retryReason(r Result, attempt, maxAttempts int) string {
	return fmt.Sprintf("The agy-x quality gate failed on attempt %d of %d. Fix the failures listed below, then finish your turn again; the gate re-runs when you stop. Do not disable or skip the checks.\n\n%s", attempt, maxAttempts, r.Report)
}

func blockerReason(r Result, attempt, maxAttempts int, repeated bool, prior []string) string {
	var why string
	if repeated {
		why = fmt.Sprintf("the same failure (error hash %s) occurred twice in a row", r.ErrorHash)
	} else {
		why = fmt.Sprintf("the gate still fails after %d attempts (limit %d)", attempt, maxAttempts)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "BLOCKER REPORT: %s. Stop retrying: do not edit more code for this and do not disable the checks. End your turn with a blocker summary for the user that covers:\n", why)
	b.WriteString("1. The failing checks and their exact commands.\n")
	b.WriteString("2. Each failing location (file:line) and the error message.\n")
	b.WriteString("3. What you tried in each attempt and why it did not work.\n")
	b.WriteString("4. What you believe is needed to unblock it (a decision, information or access from the user).\n")
	b.WriteString("The gate will not block your next stop in this turn.\n")
	if len(prior) > 0 {
		b.WriteString("\nEarlier attempts this turn:\n")
		for _, p := range prior {
			b.WriteString("- " + p + "\n")
		}
	}
	b.WriteString("\nLatest gate report:\n")
	b.WriteString(r.Report)
	return b.String()
}

func passReason(r Result) string {
	return firstLine(r.Report)
}

func releasedReason(r Result) string {
	return "The agy-x quality gate still fails, but a blocker report was already issued in this turn, so stopping is allowed until the next user message. " + firstLine(r.Report)
}

// allowReason explains to the user why a skipped or errored gate let the
// agent stop: one line per check that did not pass, with its reason.
func allowReason(r Result) string {
	var b strings.Builder
	if r.Status == StatusError {
		b.WriteString("The agy-x quality gate could not verify this turn's changes, so stopping is allowed:")
	} else {
		b.WriteString("The agy-x quality gate ran no checks for this turn's changes, so stopping is allowed:")
	}
	n := 0
	for _, c := range r.Checks {
		if c.Status != StatusSkipped && c.Status != StatusError {
			continue
		}
		n++
		reason := c.Reason
		if reason == "" {
			reason = "no reason recorded"
		}
		fmt.Fprintf(&b, "\n- %s %s: %s", c.Name, c.Status, oneLine(reason, 400))
	}
	if n == 0 {
		fmt.Fprintf(&b, " no configured check matches the %d changed file(s).", len(r.Files))
	}
	return b.String()
}

func nonNilChecks(c []CheckResult) []CheckResult {
	if c == nil {
		return []CheckResult{}
	}
	return c
}

func nonNilFiles(f []string) []string {
	if f == nil {
		return []string{}
	}
	return f
}
