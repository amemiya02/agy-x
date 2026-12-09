# Phase 1 package contracts

These are the exported APIs the daemon (`internal/daemon`) and hook client
(`internal/hook`) are written against. Implementations may add unexported
helpers and extra exported helpers, but must not change these signatures.
Module path: `github.com/amemiya02/agy-x`. Go 1.26, `CGO_ENABLED=0`, must build for
`darwin`, `linux`, `windows` × `amd64`, `arm64`.

Shared rules for every package:

* No placeholders, TODOs, stubbed checks or "not implemented" paths. If a
  platform genuinely cannot provide a capability, report it through the
  package's capability/probe API and document it in the package doc comment.
* Do not run `go mod tidy` or `go get` (dependencies are pre-pinned in
  `go.mod`: `mvdan.cc/sh/v3`, `github.com/landlock-lsm/go-landlock`,
  `github.com/bmatcuk/doublestar/v4`, `golang.org/x/sys`,
  `github.com/Microsoft/go-winio`). Ask if something else is needed.
* Only edit files inside your own package directories (listed per package).
* Tests: `go test -race ./internal/<pkg>/...` must pass on macOS; code must
  vet cleanly with `GOOS=linux go vet` and `GOOS=windows go vet`.
* Existing packages you may use: `internal/config` (schema, defaults, managed
  rules), `internal/paths` (`ExpandHome`, `ExpandVars`, `IsWithin`,
  `CanonicalDir`), `internal/protocol` (decision constants, `SandboxReportParams`),
  `internal/textutil` (`ShortHash`, `NormalizeForHash`, `Truncate`), `internal/ipc`
  (`CallOnce`), `internal/proc` (`Start`, `Group`, `Detach`, `Alive`).

---

## internal/policy (+ internal/approval)

Files: `internal/policy/**`, `internal/approval/**`.

```go
package policy

type Class string
const (
    ClassRead    Class = "read"     // view_file, read_file, grep_search, find, list_directory, codebase_search...
    ClassWrite   Class = "write"    // write_file, edit_file, replace_file_content, delete_*, move, code_action...
    ClassCommand Class = "command"  // run_command, shell_exec, send_command_input
    ClassMCP     Class = "mcp"      // mcp_tool and names containing "mcp"
    ClassBrowser Class = "browser"  // browser_*
    ClassNetwork Class = "network"  // read_url_content, search_web, ...
    ClassOther   Class = "other"
)
func ClassifyTool(name string) Class

// Subject is what a tool call touches, extracted from its args.
type Subject struct {
    Tool       string
    Class      Class
    Command    string   // raw command line for command tools
    Paths      []string // absolute, cleaned (relative args resolved against Cwd)
    WritePaths []string // subset of Paths that are created/modified/deleted/moved
    Bypass     bool     // BypassSandbox (or equivalent) requested by the agent
    Cwd        string
}
// ExtractSubject reads known arg keys case-insensitively: CommandLine,
// Command, Cmd; Path, AbsolutePath, TargetFile, File, FilePath, Directory,
// DirectoryPath, SearchPath, SearchDirectory, Source, Destination, From, To,
// Cwd; Edits[].Path. Unknown args are ignored.
func ExtractSubject(tool string, args map[string]any, cwd string) Subject

// Analyze parses a shell command line (POSIX via mvdan.cc/sh/v3; when that
// fails or the line is PowerShell/cmd, a conservative tokenizer) and flattens
// pipelines, lists, subshells, command/process substitutions, and wrappers
// (sudo, doas, env VAR=x, command, builtin, exec, nohup, time, nice, timeout,
// xargs, sh/bash/zsh/dash -c '...', eval, cmd /c, powershell -Command,
// pwsh -c) into simple commands. Global git options (-C, -c k=v,
// --git-dir=, --work-tree=, --no-pager, --exec-path) are stripped from git argv.
func Analyze(line string) Analysis
type Analysis struct {
    Commands        []SimpleCommand
    Redirects       []Redirect // output redirections (>, >>, &>, >|, tee targets)
    PipeToShell     bool       // ... | sh/bash/zsh/python/node/pwsh, curl ... | sudo bash, etc.
    HasSubstitution bool       // $(...), `...`, <(...)
    Unparseable     bool
}
type SimpleCommand struct {
    Argv     []string // unwrapped; Argv[0] is the basename of the program, aliases mapped via config.Executables
    Wrappers []string // e.g. ["sudo", "env"]
    Dynamic  bool     // argv contains expansions that cannot be resolved statically ($VAR, globs in program position)
}
type Redirect struct{ Op, Target string }

type Request struct {
    Tool             string
    Args             map[string]any
    Workspace        string // absolute workspace root
    Worktree         string // non-empty when the conversation is bound to an agy-x worktree
    Cwd              string
    Profile          string // "" = cfg.Profile
    ConversationID   string
    SandboxAvailable bool        // sandbox.Probe().Available for this platform
    Escalation       *Escalation // pending sandbox failure for this command hash (from approval.Tracker)
}
type Escalation struct {
    Kind   string // fs_write | fs_read | network | unknown
    Detail string
    At     time.Time
}

type Result struct {
    Decision    string // protocol.DecisionAllow | DecisionAsk | DecisionForceAsk | DecisionDeny
    RuleID      string // winning rule (config.Rule* constants or user rule id)
    Reason      string // one or two sentences for the agent / approval dialog
    Profile     string
    SandboxMode string
    Network     bool
    Wrap        bool   // command must run through `agy-x sbx` (PreToolUse overwrite)
    Unsandboxed bool   // escalated retry: run without the OS sandbox after approval
    CommandHash string // textutil.ShortHash(textutil.NormalizeForHash(command)); "" for non-commands
    Subject     Subject
    Trace       []TraceStep // ordered explanation for x_policy_explain
}
type TraceStep struct{ Stage, RuleID, Decision, Note string }

func New(cfg *config.Config) (*Engine, error)
func (e *Engine) Evaluate(req Request) Result // pure apart from filesystem symlink resolution; < 1 ms typical
func CommandHash(command string) string
```

Decision semantics (normative):

1. **Managed rules** (`config.ManagedRules()`, already appended to
   `cfg.Rules` with `Managed=true`) set a floor that nothing can lower.
   `force_ask` from a managed rule can only become `deny`.
2. **Path boundary**: write-class subjects (and command redirect targets)
   outside writable roots (workspace or bound worktree, `sandbox.writable_roots`,
   `sandbox.extra_writable`) → `ask` (`config.RuleOutsideWritable`); inside a
   bound worktree, writes into the parent workspace → `ask`
   (`config.RuleWorktreeBoundary`). `sandbox.deny_write` paths (relative ones
   resolved against each writable root) → `deny` for write tools.
   Paths are resolved with `filepath.EvalSymlinks` on the deepest existing
   ancestor, so symlinks and `..` cannot escape. Comparisons via `paths.IsWithin`.
3. **User rules** (non-managed, not disabled, profile-filtered): the most
   specific matching user rule overrides the profile default and path-boundary
   `ask` (but never a managed floor or a `deny_write` deny).
4. **Profile default** for commands: `full-access` sandbox → allow unwrapped.
   Otherwise by approval mode:
   * `on-failure`: allow + Wrap; with a pending Escalation → `ask` with
     `Unsandboxed=true` (reason explains the recorded failure).
   * `on-request`: allow + Wrap; `Bypass` → `ask` + Unsandboxed.
   * `untrusted`: safe commands allow + Wrap; anything else `ask` (Wrap stays
     true when `wrap_on_ask`); Bypass/Escalation → `force_ask` + Unsandboxed.
   * `never`: allow + Wrap; any `ask`/`force_ask` outcome → `deny`.
   Read-only profile: write-class tools → `deny` (`config.RuleReadOnlyProfile`);
   commands run wrapped in a read-only sandbox.
   Safe commands (`cfg.SafeCommands`, positional prefixes) with dangerous
   flags lose safe status (`find -exec/-execdir/-delete/-fprint*`, `git branch
   -d/-D/-m/-M`, `git config` writes, `sed -i`, `sort -o`, `xargs`, any output
   redirect, `tee`, command substitution).
   When `SandboxAvailable` is false and the sandbox mode is not full-access:
   commands that would be wrapped become `ask` (fail-open profiles) or `deny`
   (fail-closed profiles), reason "OS sandbox unavailable".
   Non-command tools: read/mcp/browser/network/other → allow unless a rule
   matches; write → allow inside writable roots.
5. `BypassSandbox` in strict → `force_ask`; ci → `deny`.
6. Final combination: highest `protocol.DecisionRank` of managed floor and the
   (user rule | default ∪ path) outcome. `ci`/`never` maps ask/force_ask → deny.

Rule matching:

* `tools`: exact tool names or class selectors `*`, `read`, `write`,
  `command`, `mcp`, `browser`, `network`, `other`.
* `commands`: space-separated pattern words. Word 0 matches the program
  (after unwrapping and executable aliasing). For **restrictive** rules
  (ask/force_ask/deny) the remaining non-flag words must appear as an ordered
  subsequence of the positional args and flag words anywhere (a short flag
  `-f` also matches a combined cluster like `-uf`; `--force` matches
  `--force` and `--force=x` but not `--force-with-lease` unless written as a
  prefix glob `--force*`). For **allow** rules the pattern is a strict
  positional word prefix. `*` matches one word; trailing `**` matches the rest.
  A rule matches a command line if any flattened simple command matches.
  `git push` with a `+refspec`, `--mirror`, `--delete`/`:ref`, `-f`,
  `--force*` counts as a force push even without the flag pattern (semantic
  analyzer). `PipeToShell` triggers `config.RulePipeToShell` semantics.
* `paths`/`except_paths`: doublestar globs, matched against absolute paths
  and workspace-relative paths; `~` expanded.
* Unparseable or Dynamic program position: treat as non-safe; restrictive
  rules are matched against the conservative token stream as well.

```go
package approval

type State string // failed | requested | consumed | expired
type Record struct {
    ConversationID, Workspace, CommandHash, Command, Kind, Detail string
    State      State
    ToolCallID string
    CreatedAt, UpdatedAt time.Time
}
type Persister interface{ SaveEscalation(Record) } // optional (nil ok), called on every transition
func NewTracker(ttl time.Duration, p Persister) *Tracker
func (t *Tracker) ReportFailure(r Record)                         // from sandbox.report → failed (replaces older record for same conv+hash)
func (t *Tracker) Pending(conv, hash string, now time.Time) (Record, bool) // failed|requested within ttl
func (t *Tracker) MarkRequested(conv, hash, toolCallID string, now time.Time)
func (t *Tracker) Complete(conv, toolCallID string, now time.Time) // PostToolUse of that call → consumed (one-shot)
func (t *Tracker) Sweep(now time.Time) int                        // expire old records; returns removed count
func (t *Tracker) Snapshot() []Record
```
Concurrency-safe. Escalations are one-shot: after `Complete` the next identical
command is sandboxed again.

---

## internal/sandbox

Files: `internal/sandbox/**` (plus a `cmd`-free entry `sandbox.Main` used by
`agy-x sbx`).

```go
package sandbox

type Spec struct {
    Mode          string   // config.SandboxReadOnly | SandboxWorkspaceWrite | SandboxFullAccess
    Workspace     string
    Cwd           string
    WritableRoots []string // absolute, symlink-resolved: workspace (or worktree) + writable_roots + extra_writable
    ReadOnly      []string // protected subpaths inside writable roots (deny_write resolved per root)
    DenyRead      []string // absolute, existing paths only
    Network       bool
    Env           []string // nil = os.Environ()
    Timeout       time.Duration
}
// SpecFor derives the spec for a workspace from config + profile name
// ("" = cfg.Profile). worktree != "" replaces the workspace as primary root.
func SpecFor(cfg *config.Config, profile, workspace, worktree, cwd string) (Spec, error)

type Capabilities struct {
    Platform  string // darwin | linux | windows
    Mechanism string // seatbelt | bwrap | landlock | restricted-token+job | none
    Available bool
    Network   bool   // can isolate network
    ReadDeny  bool   // can hide deny_read paths
    Detail    string // human-readable diagnostics (for doctor)
}
func Probe() Capabilities // cached after first call; cheap

// Command builds a sandboxed *exec.Cmd running argv under spec. cleanup
// must be called after the process exits (temp profiles, handles).
func Command(ctx context.Context, spec Spec, argv []string) (cmd *exec.Cmd, cleanup func(), err error)

// ShellArgv returns argv that runs commandLine with the platform shell:
// POSIX: $SHELL if it is a POSIX shell (sh, bash, zsh, dash, ksh), else /bin/sh, with -c.
// Windows: powershell -NoProfile -NonInteractive -Command / pwsh / cmd /d /s /c per cfg windows_shell.
func ShellArgv(commandLine, windowsShell string) []string

type Failure struct {
    Kind   string // fs_write | fs_read | network | unknown
    Detail string // offending path or host when known
}
// Classify inspects a failed run (exit != 0) and reports whether the failure
// was likely caused by the sandbox.
func Classify(spec Spec, exitCode int, stderrTail []byte) (Failure, bool)

// WrapParams/WrapperCommandLine produce the deterministic, side-effect-free
// command line injected by PreToolUse overwrite.
type WrapParams struct {
    Exe            string // absolute path to agy-x
    Profile        string
    Workspace      string
    Worktree       string
    Cwd            string
    ConversationID string
    CommandHash    string
    Command        string // original command line
    GOOS           string // target OS (runtime.GOOS in production)
    WindowsShell   string
}
// POSIX: '<exe>' sbx --profile P --ws '<ws>' [--wt '<wt>'] --conv C --hash H -c '<command>'
//        (single-quote escaping: ' → '\'' ; exe and paths quoted the same way).
// Windows (PowerShell/cmd): & '<exe>' sbx ... --cmd-b64 <base64(UTF-8 command)>
//        (cmd: "<exe>" sbx ... --cmd-b64 ...). Must round-trip any command exactly.
func WrapperCommandLine(p WrapParams) string
// ParseWrapper is the inverse (used by tests and PostToolUse to recover the original).
func ParseWrapper(line string) (WrapParams, bool)

// Main implements `agy-x sbx <flags> (-c <cmd> | --cmd-b64 <b64>)`: loads
// config.Load(ws), builds SpecFor, runs ShellArgv(command) under Command with
// proc.Start (tree kill on timeout/signal), streams stdio unchanged, keeps a
// 64 KiB stderr tail, and on a classified sandbox failure prints one hint line
// to stderr ("agy-x: blocked by sandbox (<kind>: <detail>). Re-run the same
// command to request approval to run it outside the sandbox.") and reports
// protocol.SandboxReportParams via ipc.CallOnce(protocol.MethodSandboxReport)
// with a 300 ms budget (failure to report is non-fatal). Exit code = child's.
// Also implements the internal re-exec helper `agy-x sbx --landlock-exec ...`
// on Linux.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int
```

Platform requirements:

* **macOS**: `/usr/bin/sandbox-exec -p <SBPL> -D KEY=VALUE…` with `(deny
  default)`, explicit allows for process exec/fork, signals to own group,
  sysctl-read, mach-lookup needed by common toolchains, `file-read*` everywhere
  except DenyRead subpaths, `file-write*` only for WritableRoots minus
  ReadOnly subpaths plus `/dev/null`, `/dev/tty`, `/dev/fd`, `/dev/dtracehelper`,
  PTYs; network outbound/inbound only when Network (always allow unix sockets
  under writable roots / tmp). Paths passed as `-D` params, never spliced into
  the profile text.
* **Linux**: bubblewrap when present and user namespaces work (`--ro-bind / /
  --dev /dev --proc /proc --bind <root> <root>` per writable root, `--ro-bind`
  for ReadOnly, `--tmpfs`/`--ro-bind /dev/null` over DenyRead, `--unshare-net`
  when !Network, `--unshare-pid --die-with-parent --new-session`), otherwise
  Landlock (go-landlock, best-available ABI: read everywhere, write only roots;
  network via ABI ≥ 4 TCP restrictions) through the `--landlock-exec` re-exec
  helper. Probe tests both for real (spawn `true`).
* **Windows**: process in a kill-on-close Job Object (via `proc.Start`) under a
  WRITE_RESTRICTED token whose restricting SIDs are a per-user agy-x
  capability SID, the logon SID, RESTRICTED and Everyone (as in Windows'
  write-restricted services; Windows PowerShell's .NET runtime does not start
  without it), so objects that grant Everyone write stay writable; the
  capability SID is granted inheritable write ACEs on each writable root once
  and cached (`<datadir>/state/acl-cache.json`, keyed by path + SID, re-applied
  if the path's ACL no longer contains the ACE). ReadOnly subpaths get an
  explicit deny-write ACE for the SID. Network isolation is not available
  (`Capabilities.Network=false`); DenyRead not enforced (`ReadDeny=false`).
  **Not usable today:** the restricting SIDs of a WRITE_RESTRICTED token are
  not consulted for DELETE, so a sandboxed command can delete or rename any
  file its user may (found on the first Windows CI runs). The probe tries a
  delete outside the granted directory and reports the sandbox unavailable
  when it succeeds; profiles then fail as configured. A replacement must
  restrict deletion (low integrity labels or an AppContainer, say).
* full-access mode: run directly (still in a process group for tree kill).

Tests must include real sandbox escape attempts on the host platform (write
outside root, write to ReadOnly subpath, symlink inside root pointing outside,
read DenyRead path, network connect when !Network) and a classification test
per platform, plus WrapperCommandLine/ParseWrapper round-trip fuzz with
quotes, newlines, `$()`, backticks, unicode.

---

## internal/patcher

Files: `internal/patcher/**`.

```go
package patcher

type Op string
const (OpAdd Op = "add"; OpUpdate Op = "update"; OpDelete Op = "delete")

type Hunk struct {
    Context    string   // text after "@@ " (apply_patch) or the unified header
    OldStart   int      // unified diffs only (0 = unknown)
    Lines      []Line
    EndOfFile  bool     // "*** End of File" marker
}
type Line struct{ Kind byte /* ' ', '-', '+' */; Text string }
type FileChange struct {
    Op      Op
    Path    string // as written in the patch (relative or absolute)
    MoveTo  string // rename target for OpUpdate ("" = none)
    Hunks   []Hunk
    Content string // full content for OpAdd
}
type Patch struct {
    Format string // "apply_patch" | "unified"
    Files  []FileChange
}
// Parse accepts the Codex/Antigravity apply_patch envelope (*** Begin Patch /
// *** Add File / *** Update File / *** Move to / *** Delete File / @@ / *** End
// of File / *** End Patch) and git/unified diffs (diff --git, ---/+++ with
// a/ b/ prefixes and /dev/null, @@ -a,b +c,d @@, rename from/to, new/deleted
// file mode, "\ No newline at end of file"). Tolerates CRLF and heredoc
// wrappers (<<'EOF' ... EOF).
func Parse(text string) (*Patch, error)

type Options struct {
    Root          string   // workspace (or worktree) root; relative patch paths resolve here (or Cwd if set)
    Cwd           string
    WritableRoots []string // absolute; default [Root]
    DenyWrite     []string // doublestar globs (relative to Root) or absolute paths
    MaxFileBytes  int64    // default 8 MiB per file
}
type PlannedFile struct {
    Op       Op
    Path     string      // absolute, symlink-resolved target
    MoveTo   string      // absolute, symlink-resolved
    Existed  bool
    Mode     os.FileMode // preserved for updates; 0644 for adds
    Old, New []byte
    OldHash  string      // sha256 of Old (TOCTOU check at Apply)
    Added, Removed int
    Diff     string      // unified diff for this file
}
type Plan struct {
    Files   []PlannedFile
    Added, Removed int
    Diff    string // combined unified diff
}
// Verify resolves every path, enforces boundaries (EvalSymlinks on deepest
// existing ancestor; reject outside WritableRoots, DenyWrite, .git internals,
// paths through symlinks that leave the root, NUL bytes, device files),
// checks existence (add must not exist, update/delete must exist and be a
// regular file), applies all hunks in memory (seek: exact → trailing-whitespace
// → whitespace-insensitive → unicode-punctuation-normalised; ambiguous matches
// are an error), and returns a complete Plan or a *VerifyError listing every
// failing file/hunk with the nearest matching context. Nothing is written.
func Verify(p *Patch, opts Options) (*Plan, error)

type Hooks struct {
    // BeforeApply runs after the TOCTOU re-check and before the first write;
    // the daemon snapshots originals (including deletions) into shadow git.
    BeforeApply func(plan *Plan) error
}
type Result struct {
    Files   []FileResult
    Added, Removed int
    Diff    string
}
type FileResult struct{ Op Op; Path, MoveTo string; Added, Removed int }
// Apply re-checks OldHash and boundaries for every file, calls BeforeApply,
// then writes atomically (temp file in the same dir, fsync, rename, preserve
// mode; delete = remove after all writes succeed). On any failure it rolls
// back already-applied files from the in-memory originals and returns an
// error describing both the failure and the rollback outcome.
func Apply(plan *Plan, opts Options, hooks Hooks) (*Result, error)

var (ErrOutsideRoot, ErrDenied, ErrConflict, ErrStale error)
type VerifyError struct{ Problems []Problem }
type Problem struct{ Path string; Hunk int; Reason string; Nearest string }
```

Security tests (also mirrored in `test/security`): symlink inside root →
outside target; symlinked parent directory; `../` traversal; absolute path
outside; move target outside; `.git/hooks/*` and DenyWrite; TOCTOU (file
changed between Verify and Apply → ErrStale, nothing written); rollback on
mid-apply failure.

---

## internal/vcs

Files: `internal/vcs/**`.

```go
package vcs

type Git struct {
    Bin string   // resolved git executable
    Env []string // base env; GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE etc. from the parent env are always stripped
}
func FindGit() (*Git, error)
func (g *Git) Version(ctx context.Context) (string, error)
func (g *Git) Run(ctx context.Context, dir string, args ...string) (stdout []byte, err error) // err wraps *GitError{Args, Stderr, ExitCode}
func (g *Git) RunEnv(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) ([]byte, error)
func (g *Git) Toplevel(ctx context.Context, dir string) (string, error)
func (g *Git) HeadOID(ctx context.Context, dir string) (string, error)
func (g *Git) CurrentBranch(ctx context.Context, dir string) (string, error)
// ChangedFiles: tracked changes vs HEAD (staged+unstaged) + untracked non-ignored, repo-relative, sorted.
func (g *Git) ChangedFiles(ctx context.Context, dir string) ([]string, error)
func EnsureExcluded(gitDir string, pattern string) error // appends to info/exclude once

// Shadow is the per-workspace shadow repository at <ws>/.agy-x/shadow
// (GIT_DIR=shadow/git, GIT_INDEX_FILE=shadow/index, GIT_WORK_TREE=<ws>).
// It never touches the user's .git (except adding ".agy-x/" to
// .git/info/exclude) and has no alternates, so snapshots are lossless.
func OpenShadow(ctx context.Context, g *Git, workspace string) (*Shadow, error)
func (s *Shadow) Workspace() string

type Kind string // turn | patch | tool | manual | rewind-safety | stop | merge
type PathBlob struct {
    Path   string // workspace-relative, slash-separated
    OID    string
    Mode   string // 100644 | 100755 | 120000
    Size   int64
    Reason string // delete | pre-write | ignored
}
type Checkpoint struct {
    ID             string // commit OID
    Tree           string
    Parent         string
    Kind           Kind
    Label          string
    ConversationID string
    TurnIndex      int
    FilesChanged   int
    CreatedAt      time.Time
    Blobs          []PathBlob // extra blobs captured outside the tree (ignored/deleted files)
}
type CheckpointOpts struct {
    ConversationID string
    TurnIndex      int
    Kind           Kind
    Label          string
    Blobs          []PathBlob // from CaptureFiles, recorded in the commit message trailer
}
// Checkpoint snapshots the whole worktree (respecting .gitignore; .agy-x/
// excluded) into a commit on refs/agy-x/checkpoints/<sanitized conv> and
// refs/agy-x/all. Serialised per Shadow; identical trees still create a
// checkpoint only if Kind is manual (otherwise returns the previous one with
// FilesChanged 0).
func (s *Shadow) Checkpoint(ctx context.Context, o CheckpointOpts) (*Checkpoint, error)
// CaptureFiles writes blobs for the given workspace-relative or absolute
// paths in-process (zlib loose objects, no git subprocess) — used on the
// PreToolUse fast path before a write/delete. Missing paths are skipped.
// Symlinks captured as links (mode 120000). Paths outside the workspace are rejected.
func (s *Shadow) CaptureFiles(paths []string, reason string) ([]PathBlob, error)
func (s *Shadow) Get(ctx context.Context, id string) (*Checkpoint, error)
func (s *Shadow) List(ctx context.Context, conversationID string, limit int) ([]Checkpoint, error) // newest first; "" = all
func (s *Shadow) Diff(ctx context.Context, from, to string, paths []string) (string, error)       // to "" = current worktree
func (s *Shadow) DiffStat(ctx context.Context, from, to string) ([]FileStat, error)
type FileStat struct{ Path string; Added, Removed int; Status string }

type RewindOpts struct {
    Paths  []string // subset (workspace-relative); empty = everything
    DryRun bool
    ConversationID string // attributed safety checkpoint
    // ExtraBlobs were captured (CaptureFiles) after the target checkpoint and
    // recorded against it by the daemon; restored after the tree for paths
    // absent from the target tree, with the same boundary checks.
    ExtraBlobs []PathBlob
}
type RewindResult struct {
    Target       string
    SafetyID     string   // checkpoint taken just before rewinding (rewind is reversible)
    Restored     []string // written from the target tree or captured blobs
    Removed      []string // present now, absent in target (never touches ignored files unless captured)
    Unchanged    int
}
// Rewind restores the workspace to checkpoint id: safety checkpoint first,
// then read-tree into a temporary index + checkout-index into the worktree,
// remove files added since, and restore captured blobs. Every write is
// boundary-checked (EvalSymlinks) against the workspace.
func (s *Shadow) Rewind(ctx context.Context, id string, o RewindOpts) (*RewindResult, error)
func (s *Shadow) Prune(ctx context.Context, keepPerConversation int, olderThan time.Duration) (int, error)
func (s *Shadow) Size() (int64, error)

// Worktree primitives (used by internal/worktree in Phase 3).
type WorktreeInfo struct{ Path, Branch, HEAD string; Detached, Locked, Prunable bool }
func (g *Git) WorktreeAdd(ctx context.Context, repo, path, branch, base string) error
func (g *Git) WorktreeList(ctx context.Context, repo string) ([]WorktreeInfo, error)
func (g *Git) WorktreeRemove(ctx context.Context, repo, path string, force bool) error
func (g *Git) WorktreePrune(ctx context.Context, repo string) error
func (g *Git) MergeBase(ctx context.Context, repo, a, b string) (string, error)
// MergeTree runs `git merge-tree --write-tree --name-only` (git ≥ 2.38) and
// returns the result tree and conflicted paths without touching any worktree.
func (g *Git) MergeTree(ctx context.Context, repo, base, ours, theirs string) (tree string, conflicts []string, err error)
```

Tests use real git in temp dirs: checkpoint/list/diff/rewind round trips,
rewind of deleted + gitignored captured files, added-file removal, rewind
reversibility via SafetyID, symlink escape attempts during rewind (a
checkpointed symlink must not let restoration write outside the workspace),
concurrent checkpoints (-race), large file, unicode/space paths, the user's
`.git` index untouched (compare `git status --porcelain` before/after).
