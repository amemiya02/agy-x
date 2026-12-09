// Package gate runs the diff-scoped Stop quality gate and decides, with an
// error-hash circuit breaker, whether the agent may stop.
package gate

import (
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

// Check and result statuses.
const (
	StatusPass    = "pass"
	StatusFail    = "fail"
	StatusSkipped = "skipped"
	StatusError   = "error"
	StatusTimeout = "timeout"
)

// Circuit states.
const (
	CircuitClosed   = "closed"
	CircuitOpen     = "open"
	CircuitReleased = "released"
)

// Input describes one gate run.
type Input struct {
	ConversationID string
	Workspace      string // config/workspace root
	Root           string // directory checks run in (worktree or workspace)
	Profile        string
	Config         *config.Config
	// Changed lists root-relative files changed this turn (diff scope). Nil
	// means: ask git for the changed files under Root.
	Changed []string
	Spec    sandbox.Spec // checks run inside the OS sandbox (agent-written code)
	Only    []string     // run only these check names (x_worktree_verify)
	All     bool         // ignore diff scoping (x_gate_run all=true)
}

// CheckResult is the outcome of one check.
type CheckResult struct {
	Name     string        `json:"name"`
	Command  string        `json:"command"`
	Files    []string      `json:"files,omitempty"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
	Status   string        `json:"status"`           // pass | fail | skipped | error | timeout
	Reason   string        `json:"reason,omitempty"` // why skipped or error
	Output   string        `json:"output,omitempty"` // error lines, ≤ 4 KiB
}

// Result is the outcome of a gate run.
type Result struct {
	Status    string        `json:"status"` // pass | fail | skipped | error
	Checks    []CheckResult `json:"checks"`
	Files     []string      `json:"files"`
	ErrorHash string        `json:"error_hash,omitempty"`
	Report    string        `json:"report,omitempty"` // model-facing, ≤ max_report_bytes
	Duration  time.Duration `json:"duration"`
}

// Decision is the Stop verdict.
type Decision struct {
	Continue bool   // block the stop (Stop output decision "continue")
	Reason   string // fed back to the model
	State    string // closed | open | released
	Attempt  int
}

// RunRecord is one recorded gate run (a gate_runs row).
type RunRecord struct {
	ID           int64         `json:"id"`
	Conversation string        `json:"conversation"`
	Workspace    string        `json:"workspace"`
	Attempt      int           `json:"attempt"`
	Status       string        `json:"status"`
	ErrorHash    string        `json:"error_hash,omitempty"`
	Summary      string        `json:"summary,omitempty"`
	Report       string        `json:"report,omitempty"`
	Checks       []CheckResult `json:"checks"`
	Files        []string      `json:"files"`
	DurationMS   int64         `json:"duration_ms"`
	CreatedAt    time.Time     `json:"created_at"`
}
