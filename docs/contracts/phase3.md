# Phase 3 package contracts

Ground rules as in `phase1.md`. Packages here build on Phase 1/2:
`internal/vcs` (Shadow, Git, worktree primitives), `internal/sandbox`
(SpecFor, Command, Classify, ShellArgv), `internal/proc`, `internal/config`
(GateConfig, GateCheck, WorktreeConfig), `internal/textutil` (ErrorLines,
NormalizeForHash, ShortHash, Truncate), `internal/store`.

---

## internal/gate — Stop quality gate + circuit breaker

```go
package gate

type Input struct {
    ConversationID string
    Workspace      string   // config/workspace root
    Root           string   // directory checks run in (worktree or workspace)
    Profile        string
    Config         *config.Config
    Changed        []string // root-relative files changed this turn (diff-scoped); nil → git ChangedFiles(Root)
    Spec           sandbox.Spec // checks run inside the OS sandbox (agent-written code)
    Only           []string // run only these check names (x_worktree_verify)
    All            bool     // ignore diff scoping (x_gate_run all=true)
}
type CheckResult struct {
    Name, Command string
    Files         []string
    ExitCode      int
    Duration      time.Duration
    Status        string // pass | fail | skipped | error | timeout
    Reason        string // skip/error reason (the shell naming the check's program as not found, require_file absent, sandbox denial)
    Output        string // textutil.ErrorLines of combined output, ≤ 4 KiB per check
}
type Result struct {
    Status    string // pass | fail | skipped | error
    Checks    []CheckResult
    Files     []string
    ErrorHash string // textutil.ShortHash over normalized failing ErrorLines (stable across runs)
    Report    string // ≤ cfg.Gate.MaxReportBytes, model-facing, file:line first
    Duration  time.Duration
}
// Run selects checks whose `match` globs hit the changed files (and whose
// `languages`/`profiles`/`require_file`/`disabled` allow it), expands
// {files} (shell-quoted, root-relative), {dirs}, {packages} (Go: ./dir/...
// deduped per module), {root}; runs them concurrently (≤ GOMAXPROCS/2, min 1)
// via sandbox.Command(ShellArgv(...)) in a process group with per-check and
// overall timeouts (tree kill); the shell's "command not found" for the check's own program → skipped;
// a failure sandbox.Classify attributes to the sandbox → error (not fail).
func Run(ctx context.Context, in Input) (Result, error)

// Breaker implements the Stop decision with the error-hash circuit breaker,
// persisted in circuit_state + gate_runs.
type Breaker struct{ /* ... */ }
func NewBreaker(st *store.Store, log *slog.Logger) *Breaker
type Decision struct {
    Continue bool   // block the stop (Stop output decision "continue")
    Reason   string // fed back to the model
    State    string // closed | open | released
    Attempt  int
}
// Decide records a gate result and decides. Rules: pass → reset circuit,
// allow stop. fail → attempt++; if the same ErrorHash failed on the previous
// attempt (twice consecutively) OR attempt > max_attempts → open the circuit:
// return one final Continue with a "BLOCKER REPORT" reason instructing the
// model to stop retrying and summarise the blocker for the user (file:line,
// what was tried), then state released — every later Stop in the same
// conversation is allowed until a new turn resets it. skipped/error → allow
// stop (gate never traps the agent on infrastructure problems), with Reason
// for the user.
func (b *Breaker) Decide(ctx context.Context, conv, ws string, maxAttempts int, r Result) (Decision, error)
func (b *Breaker) ResetTurn(ctx context.Context, conv string) error // new user turn
func (b *Breaker) History(ctx context.Context, conv string, limit int) ([]RunRecord, error)
type RunRecord struct{ ID int64; Conversation, Workspace string; Attempt int; Status, ErrorHash, Summary, Report string; Checks []CheckResult; Files []string; DurationMS int64; CreatedAt time.Time }
```

The daemon calls Run + Decide from the Stop hook only when
`terminationReason == "NO_TOOL_CALL"` (or empty), the profile has `gate =
true`, `[gate] enabled`, files changed this turn, and the circuit is not
released.

---

## internal/worktree — isolated worktrees

```go
package worktree

type Worktree struct {
    Name, Path, Branch, BaseRef, BaseOID, Task, Status, Conversation string
    Ahead, Behind int
    Dirty        []string // uncommitted changes in the worktree
    LastVerify   *gate.Result
    CreatedAt, UpdatedAt time.Time
}
type Manager struct{ /* ... */ }
func New(st *store.Store, g *vcs.Git, log *slog.Logger) *Manager
func (m *Manager) Create(ctx context.Context, cfg *config.Config, ws, name, base, task, conv string) (Worktree, error)
func (m *Manager) List(ctx context.Context, ws string) ([]Worktree, error)
func (m *Manager) Get(ctx context.Context, ws, name string) (Worktree, error)
func (m *Manager) Diff(ctx context.Context, ws, name string, statOnly bool, path string) (string, error) // vs merge-base, includes uncommitted
func (m *Manager) Verify(ctx context.Context, cfg *config.Config, ws, name string, checks []string, spec sandbox.Spec) (gate.Result, error)
func (m *Manager) Preflight(ctx context.Context, ws, name string) (Preflight, error)
type Preflight struct{ Clean bool; Conflicts []string; Target, TargetOID, MergeBase string; Commits int }
func (m *Manager) Merge(ctx context.Context, ws, name string, o MergeOpts) (MergeResult, error)
type MergeOpts struct{ Strategy string /* merge|squash */; Message string; SkipVerify, DryRun bool; Checkpoint func(ctx context.Context) (string, error) }
type MergeResult struct{ Merged bool; Commit string; Conflicts []string; CheckpointID string; Summary string }
func (m *Manager) Cleanup(ctx context.Context, ws, name string, force bool) error
func (m *Manager) CleanupMerged(ctx context.Context, ws string) ([]string, error)
func (m *Manager) Orphans(ctx context.Context, ws string) ([]string, error) // doctor: dirs/branches without a live record
```

Rules: names `[a-z0-9][a-z0-9._-]{0,48}`; paths under `cfg.Worktree.Dir`
(default `.agy-x/worktrees/<name>`), branch `cfg.Worktree.BranchPrefix+name`;
max_active enforced; uncommitted worktree changes are auto-committed on the
worktree branch (author agy-x, message "agy-x: <task>") before
diff/verify/preflight/merge; Merge requires the last Verify to have passed on
the current worktree HEAD unless SkipVerify; preflight uses `git merge-tree
--write-tree` (no worktree mutation) and refuses on conflicts; the target
(the main worktree's current branch) must be clean in paths touched by the
merge; Checkpoint (shadow) is taken first; after merge the record becomes
`merged`. Cleanup refuses unmerged branches without force. All git calls go
through `vcs.Git` with per-repo serialisation (git index.lock contention);
operations on different worktrees run concurrently. Stress test: 8
worktrees created, edited, verified and merged concurrently under -race.
