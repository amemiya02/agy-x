# Phase 2 package contracts

Same ground rules as `docs/contracts/phase1.md` (no placeholders, no
`go mod tidy`/`go get` unless agreed, own directories only, `-race` tests,
vet clean for darwin/linux/windows). The daemon wires these packages; the
store schema is `internal/store/migrations/0001_init.sql` (add a new
migration file `0002_*.sql` only if a package genuinely needs schema changes,
and say so).

Shared types you may use: `internal/store` (`*store.Store`: `DB()` reader
pool, `Write(ctx, fn(*sql.Tx) error)`, `WriteAsync`, `Now()` ms),
`internal/config`, `internal/textutil` (`ModelCap` 32 KiB, `Truncate`,
`ErrorLines`, `NormalizeForHash`, `ShortHash`, `EstimateTokens`),
`internal/protocol` (`InjectStep`, `SystemStep`, `UserMarkdownStep`),
`internal/paths`, `internal/vcs` (`Git.Run`, `ChangedFiles`).

---

## internal/transcript

Antigravity writes one JSON object per line to `transcriptPath`
(`.../brain/<conv>/.system_generated/logs/transcript.jsonl`); schema in
`docs/ARCHITECTURE.md` §1.3. PostToolUse does not carry tool output, so the
daemon tails this file (inode + offset) to observe outputs.

```go
package transcript

type ToolCall struct{ Name string; Args map[string]any }
type Step struct {
    Index           int
    Source          string // SYSTEM | MODEL | USER_EXPLICIT
    Type            string // USER_INPUT | PLANNER_RESPONSE | GENERIC | SYSTEM_MESSAGE | CHECKPOINT | ERROR_MESSAGE | ...
    Status          string
    CreatedAt       time.Time
    Content         string
    Model           string
    InputTokens, CacheReadTokens, OutputTokens int
    ToolCalls       []ToolCall
    Thinking        string
    TruncatedFields []string
    Error           string
    RawBytes        int // size of the JSON line
}
// ParseLine decodes one transcript line (unknown fields ignored, numeric
// fields accepted as numbers or numeric strings, timestamps RFC3339/epoch).
func ParseLine(b []byte) (Step, error)

type Cursor struct {
    Path     string
    Inode    string // platform file identity (dev:ino on POSIX, volume:index on Windows)
    Offset   int64  // byte offset of the next unread line start
    Size     int64
    LastStep int    // -1 = none
}
// Tail reads complete lines after cur. A partially written last line is left
// for the next call. Rotation/truncation (identity change or size < offset)
// restarts from 0 and sets reset=true. Malformed lines are skipped and
// counted. Reads at most maxBytes (0 = 8 MiB) per call.
func Tail(cur Cursor, maxBytes int64) (steps []Step, next Cursor, reset bool, skipped int, err error)
func FileIdentity(path string) (string, error)

// Ledger aggregates steps for one conversation.
type Ledger struct { /* ... */ }
func NewLedger(conversationID string, cfg config.TranscriptConfig) *Ledger
func (l *Ledger) Add(steps ...Step)
func (l *Ledger) Turns() []Turn
type Turn struct {
    Index         int
    UserInput     string
    StartedAt, EndedAt time.Time
    InputTokens, CacheReadTokens, OutputTokens int
    Steps, ToolCalls int
    ModelLatency  time.Duration // sum of PLANNER_RESPONSE gaps
    ToolLatency   time.Duration
}
// XRay builds the context report used by /ctx, x_context_xray and the side panel.
func (l *Ledger) XRay(opts XRayOptions) Report
type XRayOptions struct {
    ContextWindow int            // tokens
    MCPSchemas    []MCPSchemaCost // optional probe results (server, tools, bytes)
    TopN          int            // offenders (default 10)
}
type Report struct {
    ConversationID   string
    Steps            int
    Turns            int
    LastInputTokens  int     // most recent PLANNER_RESPONSE input_tokens = current context size
    ContextWindow    int
    UsedPct          float64
    CacheHitRatio    float64 // cache_read / input over the last 10 responses
    CacheBusts       []CacheBust
    Composition      []Slice // category → est. tokens (user, model, thinking, tool:<name>, file reads, system/injected, compaction)
    Waterfall        []WaterfallItem // per step: start offset, duration, kind, tool, tokens (for the UI waterfall)
    Offenders        []Offender      // largest tool outputs / repeated reads / verbose commands
    Repeats          []Repeat        // same file read N times, same command run N times
    Compactions      []int           // CHECKPOINT step indexes
    Suggestions      []string        // actionable, e.g. "x_context_compact", "use x_code_outline instead of reading 3 large files"
    Totals           Totals
}
// Text renders a compact model-facing summary (≤ textutil.ModelCap).
func (r Report) Text() string
// CompactBrief builds the /compact handoff brief: goal (first user input +
// latest user inputs), decisions, files touched (from tool args), open
// errors (last failing tool outputs via textutil.ErrorLines), next steps —
// focused by intent when given. ≤ 6 KiB.
func (l *Ledger) CompactBrief(intent string) string
// ToolOutputFor returns the output text recorded for a tool call (the
// GENERIC step following the PLANNER_RESPONSE that issued it), matched by
// tool name and arguments; used to recover PostToolUse output.
func (l *Ledger) ToolOutputFor(name string, args map[string]any) (string, bool)
// Persist helpers for the daemon (schema tables transcript_cursors, transcript_steps, turns).
func SaveCursor(tx *sql.Tx, conv string, c Cursor) error
func LoadCursor(db *sql.DB, path string) (Cursor, bool, error)
func SaveSteps(tx *sql.Tx, conv string, turnOf func(stepIdx int) int, steps []Step) error
func SaveTurns(tx *sql.Tx, conv string, turns []Turn) error
```

Tests: fixture transcripts (write realistic JSONL with every step type),
partial last line, truncation + rotation (new inode), malformed lines, very
long lines (> 1 MiB content), UTF-8 boundaries, ledger math, X-Ray offenders
and suggestions, CompactBrief size cap, concurrency of Tail vs a writer
appending in parallel (-race, chaos-style: random partial writes).

---

## internal/memory

Two-stage memory with governance.

```go
package memory

type Kind string // fix | preference | convention | command | fact | warning
type Status string // pending | active | pinned | stale | archived
type Memory struct {
    ID        int64
    Workspace string // "" = global
    Kind      Kind
    Content   string
    ScopePath string // workspace-relative dir/file it applies to ("" = whole workspace)
    Status    Status
    Utility   float64
    Hits, Injections int
    Evidence  Evidence
    StaleReason string
    CreatedAt, UpdatedAt time.Time
    LastUsedAt *time.Time
}
type Evidence struct {
    Conversation string   `json:"conversation,omitempty"`
    Steps        []int    `json:"steps,omitempty"`
    Files        []string `json:"files,omitempty"`   // workspace-relative
    Symbols      []string `json:"symbols,omitempty"`
    Commands     []string `json:"commands,omitempty"`
    Source       string   `json:"source,omitempty"` // extractor id or "user"
}
type Candidate struct {
    Workspace, Kind, Content, ScopePath string
    Evidence   Evidence
    Confidence float64
}

type Service struct{ /* ... */ }
func New(st *store.Store, git *vcs.Git, log *slog.Logger) *Service

// Stage 1 — extraction (pure, deterministic; called async after Stop with
// the turn's steps). Heuristics: error→fix pairs (failing command/tool then
// edits then the same command succeeding), user corrections/preferences
// ("don't", "always", "never", "instead", "prefer", "use X not Y", "from
// now on"), stable project commands (repeated successful build/test/lint
// invocations), explicit x_memory_remember. No LLM calls.
func Extract(ws string, steps []transcript.Step) []Candidate
func (s *Service) Stage(ctx context.Context, cands []Candidate) (int, error) // → memory_staging (fingerprint dedupe)

// Stage 2 — governance: consolidate staging → memories (exact fingerprint,
// then FTS5 candidates + Jaccard ≥ 0.82 merge), utility update with time
// decay, pruning below min_utility (never pinned), git-aware staleness
// (evidence files deleted/renamed per `git ls-files`/os.Stat, symbols no
// longer present in their files), archive stale after archive_after.
// Every change writes memory_audit. Idempotent; safe to run concurrently
// with Stage (single writer serialises).
func (s *Service) Govern(ctx context.Context, cfg config.MemoryConfig, ws string) (GovernReport, error)
type GovernReport struct{ Promoted, Merged, Pruned, MarkedStale, Archived, Restored int }

// Injection: Top-K for a workspace scoped by cwd/files, ranked by BM25 on
// the query (last user input) × utility × recency × scope match, excluding
// memories already injected into this conversation (injections table),
// within max_inject_bytes. Returns the inject step (nil when nothing new).
func (s *Service) Inject(ctx context.Context, cfg config.MemoryConfig, q InjectQuery) (*protocol.InjectStep, []Memory, error)
type InjectQuery struct{ ConversationID, Workspace, Cwd, Query string; Files []string }

func (s *Service) Search(ctx context.Context, ws, query string, limit int) ([]Memory, error)
func (s *Service) Remember(ctx context.Context, cfg config.MemoryConfig, ws string, kind Kind, content, scope string) (Memory, error)
func (s *Service) List(ctx context.Context, ws string, status string, query string, offset, limit int) ([]Memory, error)
func (s *Service) Act(ctx context.Context, id int64, action, content, note, actor string) (Memory, error) // approve|pin|unpin|archive|restore|delete|edit
func (s *Service) Audit(ctx context.Context, id int64) ([]AuditEntry, error)
```

Tests: each extractor on fixture step sequences (positive + negative), FTS
dedupe/merge, decay & pruning math with an injected clock, git-aware
staleness in a real temp repo (delete file → stale; restore → restored),
injection ranking/scoping/budget/no-repeat, governance idempotency, -race
with concurrent Stage + Govern + Inject.

---

## internal/codeintel

```go
package codeintel

type Pool struct{ /* ... */ }
func NewPool(cfg config.CodeIntelConfig, log *slog.Logger) *Pool
func (p *Pool) Close() error
func (p *Pool) Sweep(now time.Time) int        // evict servers idle > idle_ttl (shutdown/exit, tree-kill on timeout)
func (p *Pool) Status() []ServerStatus
type ServerStatus struct{ Language, Root, Command string; PID int; State string; StartedAt, LastUsed time.Time; OpenDocs, Diagnostics int }

type Location struct{ Path string; Line, Column, EndLine, EndColumn int } // 1-based lines/cols (UTF-8 columns in output; LSP UTF-16 converted)
type Symbol struct{ Name, Kind, Detail string; Range Location; Children []Symbol }
type Diagnostic struct{ Path string; Range Location; Severity, Source, Code, Message string }

func (p *Pool) Outline(ctx context.Context, ws, path string) ([]Symbol, string /*engine: lsp|treesitter*/, error)
func (p *Pool) Definition(ctx context.Context, ws string, q Query) ([]Location, error)
func (p *Pool) References(ctx context.Context, ws string, q Query, includeDecl bool) ([]Location, error)
// Diagnostics returns, for each file, diagnostics the server published for
// its current content. Files with no such publication within the freshness
// cap (4·settle + 1 s) are left out and named in a *PendingDiagnosticsError
// (errors.Is(err, ErrDiagnosticsPending)) returned with the other files'
// diagnostics: an earlier publication is never reported as current.
func (p *Pool) Diagnostics(ctx context.Context, ws string, paths []string, settle time.Duration) ([]Diagnostic, error)
// Rename returns a unified diff (git-style, a/ b/ prefixes, workspace-relative)
// for the WorkspaceEdit; the daemon applies it through internal/patcher.
func (p *Pool) Rename(ctx context.Context, ws string, q Query, newName string) (diff string, files int, err error)
// NotifyChanged tells open documents their file changed on disk (after a
// patch/rewind) → incremental didChange (minimal line-range edit) or didClose.
func (p *Pool) NotifyChanged(ws string, paths []string)
type Query struct {
    Path   string // absolute or workspace-relative
    Line, Column int // 1-based; 0 = resolve Symbol
    Symbol string     // name to locate (first declaration via tree-sitter, else workspace/symbol)
}
```

Requirements: LSP over stdio with Content-Length framing, request ids,
cancellation ($/cancelRequest on ctx done), server→client requests answered
(workspace/configuration → init options or null, window/workDoneProgress/create,
client/registerCapability → ok), publishDiagnostics cache per URI with
version, lazy spawn per (language, root) where root = nearest root marker up
to the workspace, initialize/initialized/shutdown/exit lifecycle, process
group tree kill (internal/proc), restart with backoff on crash (max 3 per
10 min, then marked failed), max_servers LRU, UTF-16 ↔ UTF-8 position
conversion, `file://` URI handling on Windows (drive letters, escaping).
Tree-sitter outline fallback via `github.com/odvcencio/gotreesitter`
(v0.59.0) for go, typescript, tsx, javascript, python, rust only. It runs in
the daemon's RSS budget: sources up to 1 MiB, a 32 MiB per-parse memory
budget, one parse at a time, a 3 s parse timeout; a parse that stops early
(Tree.ParseStoppedEarly) is an error, never a partial outline, and larger
files or stopped parses go to the language server when one is configured — use its
grammar-subset build tags / per-language packages so the binary does not
embed 200+ grammars, and grammar loading must be lazy (zero package-init
cost: `agy-x version` startup must not regress measurably; report binary
size delta). Tests: framing/codec unit tests, a fake LSP server (a test
helper process speaking LSP) for lifecycle/restart/eviction/diagnostics
settle/cancellation, real gopls integration test when `gopls` is on PATH
(skip otherwise), tree-sitter outlines for all six languages, UTF-16 tests.

---

## internal/bridge

```go
package bridge

type Source struct {
    Path    string // absolute
    Kind    string // agents | agents-override | claude | claude-local | claude-rule | claude-skill | antigravity-rule | global
    Scope   string // workspace-relative dir it applies to ("" = root)
    Bytes   int
    Hash    string
    Globs   []string // .claude/rules frontmatter paths: (conditional rules)
    Skipped string   // reason when not injected (native, budget, duplicate, conditional-miss)
}
type Bundle struct {
    Sources []Source
    Text    string // the composed instruction block (≤ MaxBytes)
    Hash    string
}
// Discover walks global → repo root → each directory down to cwd and
// composes instructions the host does not load natively. AGENTS.md is
// native to Antigravity (skip but list it); AGENTS.override.md replaces
// AGENTS.md at its level; CLAUDE.md, CLAUDE.local.md, .claude/rules/*.md
// (frontmatter `paths:` globs: include only when cwd/files match),
// .claude/skills/*/SKILL.md (index: name + description + path only), global
// ~/.claude/CLAUDE.md and ~/.codex/AGENTS.md when include_global. Supports
// `@path` imports (relative to the importing file, ~ allowed, depth ≤ 5,
// cycles detected, must stay inside the repo or the user's home), strips
// HTML comments, dedupes identical content, enforces MaxBytes with
// nearest-scope-first priority and an explicit truncation note.
func Discover(cfg config.BridgeConfig, workspace, cwd string, files []string) (Bundle, error)
// Delta returns sources newly applicable when moving from prev to cur
// (e.g. cwd entered a subdirectory with its own CLAUDE.md).
func Delta(prev, cur Bundle) Bundle
// Step renders the bundle as an inject step (user_markdown lists the sources).
func (b Bundle) Step() *protocol.InjectStep
```

Tests: temp trees covering every source kind, override precedence, imports
(relative, ~, cycles, depth, escape attempts via `../..` and symlinks), conditional rules,
skills index, budget truncation, dedupe, Windows path separators in
globs, Delta.
