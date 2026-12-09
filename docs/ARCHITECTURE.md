# agy-x Architecture & Locked Contracts

This document is the single source of truth for cross-package contracts. Every
fact in "Host contract" was verified against the local Antigravity install
(`agy` 1.5.25, bundled docs in `~/.gemini/antigravity-cli/builtin/skills/`,
`agy plugin validate`, and the proto descriptors embedded in the `agy` binary)
on 2026-12-08.

## 1. Host contract (verified)

### 1.1 Plugin layout

`agy plugin validate` reports that when the manifest is
`.antigravity-plugin/plugin.json`, **components are read from the plugin root
(the directory that contains `.antigravity-plugin/`), not from inside
`.antigravity-plugin/`**. Files placed inside `.antigravity-plugin/` other than
`plugin.json` are "never loaded". The repository root is therefore the plugin
root:

```text
agy-x/                       <- plugin root
├── .antigravity-plugin/plugin.json   manifest (name, displayName, version, description, logo, suggestedPrompts, author, homepage, repository, keywords, license)
├── hooks.json               lifecycle hooks (must be at plugin root)
├── mcp_config.json          MCP servers; ${PLUGIN_ROOT}/${PLUGIN_DATA} expand only in args/env/cwd, NOT command
├── rules/agy-x-core.md      needs frontmatter `trigger: always_on|model_decision|glob|manual`
├── agents/*.md              frontmatter: name, description, tools[], mainAgent, subagent, commandExecutionPolicy (no `model: auto`)
├── skills/<name>/SKILL.md   frontmatter: name, description
├── assets/logo.svg
└── bin/agy-x[.exe]          built binary (staged by `make plugin`, shipped in release zips)
```

Subagents use `commandExecutionPolicy: auto` (the host accepts `auto`, `eager`, `off` and
`sandbox`; `agy plugin validate` rejects anything else and the loader skips the agent). agy-x's
PreToolUse hook is the command policy: it allows commands wrapped in the agy-x sandbox, asks,
force-asks or denies. The host's `sandbox` policy would run the agy-x wrapper inside the host
sandbox, where macOS Seatbelt and Landlock cannot layer a second sandbox, so strict and ci
profiles would deny every wrapped command.


`make plugin` stages a clean copy into `dist/agy-x/` (manifests + `bin/`),
which is what gets installed into `~/.gemini/config/plugins/agy-x/` and zipped
by goreleaser.

MCP server: `"command": "./bin/agy-x", "args": ["mcp-server"], "cwd": "${PLUGIN_ROOT}"`.
Plugin MCP servers are namespaced `<plugin>_<server>` (`agy-x_core`).

### 1.2 Hooks (`hooks.json`)

Events: `SessionStart`, `PreToolUse`, `PostToolUse`, `PreInvocation`,
`PostInvocation`, `Stop` (no `SessionEnd`). `PreToolUse`/`PostToolUse` use the
grouped form `{matcher, hooks:[...]}`; the rest are flat handler lists. Handler:
`{type:"command", command, timeout(sec, default 30)}`. Commands run via `sh -c`
(Unix) / `cmd /c` (Windows) with cwd = plugin root and env `PLUGIN_ROOT`,
`PLUGIN_DATA`. JSON keys are camelCase.

Host fails **open** on non-zero exit / timeout / bad JSON for plugin hooks.
Therefore `agy-x hook` always exits 0, enforces its own budget far below the
host timeout, and emits an explicit decision (fail-closed = explicit `deny`).

Common input: `conversationId, workspacePaths[], transcriptPath,
artifactDirectoryPath, modelName, lastUserInput, hookEventName, cwd`.

| Event | Extra input | Output |
|---|---|---|
| PreToolUse | `toolCall{id,name,args}`, `stepIdx` | `decision` allow/deny/ask/force_ask, `reason`, `permissionOverrides[]`, `overwrite{}` (shallow arg merge) |
| PostToolUse | `toolCall`, `stepIdx`, `error` | `{}` or `overwriteResult` |
| SessionStart | common | `injectSteps[]` |
| PreInvocation | `invocationNum`, `initialNumSteps` | `injectSteps[]`, `terminationBehavior` (""/"terminate") |
| PostInvocation | same as PreInvocation | `injectSteps[]`, `terminationBehavior` (""/"force_continue"/"terminate") |
| Stop | `executionNum`, `terminationReason`, `error`, `fullyIdle`, `continuationActive` | `decision:"continue"` + `reason` blocks the stop |

Inject step shapes: `{"systemMessage":{"systemMessage":"...","metadata":{"user_markdown":"..."}}}`,
`{"userMessage":"..."}`, `{"errorMessage":{"userMessage":"..."}}`.

Tool names seen by `PreToolUse` are the lowercased step type
(`CORTEX_STEP_TYPE_RUN_COMMAND` → `run_command`). Observed tool/arg names:
`run_command{CommandLine, Cwd?, WaitMsBeforeAsync, BypassSandbox?}`,
`read_file{Path,StartLine,EndLine}`, `view_file{AbsolutePath}`,
`write_file{Path,Content,Overwrite}`, `edit_file{Path,Target,Replacement,Edits}`,
`code_action`, `grep_search`, `find`, `list_directory`, `delete_directory`,
`move`, `shell_exec`, `send_command_input`, `mcp_tool`, `read_url_content`,
`browser_*`. The policy engine classifies tools by name family and extracts
paths/commands from any of the known arg keys.

### 1.3 Transcript (`transcriptPath`)

JSONL, one step per line: `step_index, source (SYSTEM|MODEL|USER_EXPLICIT),
type (USER_INPUT|PLANNER_RESPONSE|GENERIC|SYSTEM_MESSAGE|CHECKPOINT|ERROR_MESSAGE),
status, created_at, content, model, input_tokens, cache_read_tokens,
output_tokens, tool_calls[{name,args}], thinking, truncated_fields[], media, error`.
`PLANNER_RESPONSE` carries token usage and tool calls; following `GENERIC`
steps carry tool outputs. `CHECKPOINT` marks a host compaction.

### 1.4 MCP Apps

* Resource: `ui://agy-x/<view>`, MIME `text/html;profile=mcp-app`, one
  self-contained HTML document (< 10 MiB), `_meta.ui.prefersBorder`.
* Tool `_meta.ui.resourceUri` (must start with `ui://`), `_meta.ui.visibility`
  (`["model"]`, `["app"]`, both by default).
* `_meta["com.google.antigravity/ui"].entrypoints[]`: `{type, title,
  fileExtensions[]}` with `type ∈ aux_pane | global | file`. `fileExtensions`
  (with leading dot) is required with, and only allowed with, `file`.
  Entrypoint launches call the tool with `{}`.
* Default CSP `default-src 'none'`, inline script/style + data:/blob: allowed;
  no fetch/WebSocket. Browser storage is unavailable/discarded; no
  `ui/resource-teardown`; in-flight calls aborted on close → eager persistence.
* Inline auto-resize: start 150 px, max 800 px. CallToolResult cap 1 MiB.

## 2. Process model

One static binary (`CGO_ENABLED=0`), entry points:

| Command | Role |
|---|---|
| `agy-x daemon [--foreground]` | Resident control plane. Single instance via lock file. Owns SQLite (single writer), all engines, IPC server. |
| `agy-x hook <event>` | Short-lived hook adapter: stdin JSON → IPC → stdout JSON. Hard budgets, fail matrix, auto-spawn. |
| `agy-x mcp-server` | stdio MCP server (go-sdk). Registers the tool catalog + `ui://` resources from `embed.FS`; forwards every call to the daemon. |
| `agy-x sbx ...` | Sandbox exec wrapper injected via `PreToolUse.overwrite` (deterministic, side-effect-free). Applies OS sandbox, classifies sandbox-denial failures. |
| `agy-x doctor [--fix]` | Diagnostics. |
| `agy-x ctl <cmd>` | Control client (status, stop, profile, rewind, checkpoints, gc). |

### 2.1 IPC

* Unix: domain socket `<run>/agy-x.sock` (dir 0700, socket 0600, peer-uid
  check). Windows: named pipe `\\.\pipe\agy-x-<user-sid-hash>` with a DACL
  restricted to the current user.
* Framing: newline-delimited JSON-RPC 2.0 (`{"jsonrpc":"2.0","id",…}`), one
  object per line, max line 8 MiB. Connections may multiplex requests.
* Methods (`internal/protocol/methods.go`): `daemon.ping`, `daemon.status`,
  `daemon.shutdown`, `hook.<Event>`, `tool.call`, `tool.list`,
  `sandbox.report`, `sandbox.spec`, `profile.get`, `profile.set`, `ctl.*`.

### 2.2 Data locations

* Daemon state dir: `$AGYX_DATA_DIR` → `$PLUGIN_DATA` → OS default
  (`~/Library/Application Support/agy-x`, `$XDG_STATE_HOME/agy-x`,
  `%LOCALAPPDATA%\agy-x`). Contains `agy-x.db`, `run/`, `logs/`, `state/`.
* Per-workspace state: `<workspace>/.agy-x/` (added to `.git/info/exclude`):
  `shadow/git` (shadow GIT_DIR), `shadow/index` (GIT_INDEX_FILE),
  `worktrees/<name>`, `artifacts/`.

### 2.3 Daemon lifecycle and recovery

* One daemon per data dir: a lock file decides, and the loser exits. Any
  hook, MCP call or `ctl` command starts it detached when the endpoint
  does not answer. Clients decide under `<run>/spawn.lock`, and
  `<run>/spawn.stamp` lets them share a spawn that is still starting. A
  daemon that died after it came up is replaced at once; one that dies
  during start is respawned at most once per 100 ms. A hook waits for the
  daemon it spawned for as long as its call deadline allows.
* The daemon exits on its own after it has been idle (the reaper also
  finalizes idle conversations, since the host has no SessionEnd).
* Every process group the daemon starts (gate checks, language servers,
  worktree verifies) is recorded in `<run>/children` with the leader's
  start time and the owner's start time, session and boot. The next daemon
  kills the groups a crashed or killed predecessor left running, but only
  a group it can prove is the recorded one. On Windows the Job Object
  (KILL_ON_JOB_CLOSE) already does this.
* A database that SQLite reports as corrupt (or not a database) is moved
  aside with its WAL as `agy-x.db.corrupt-<ms>`, an alert is raised, and a
  fresh database is opened. Nothing is deleted. Damage found after the
  open, during start-up, moves the file aside for the next start.
* Contracts: `docs/contracts/phase5.md`.

## 3. Budgets & invariants

* PreToolUse end-to-end budget 150 ms (hook-side hard deadline), P99 < 15 ms.
  The daemon call ends `3 ms + min(15 ms, budget/4)` before the deadline,
  so a hung daemon still leaves time for the fail matrix. The fail-open
  fallback waits for a sandbox probe (when no daemon has recorded the
  sandbox yet) only until 8 ms before the deadline, and starts none with
  less than 33 ms left; a probe still running then counts as no sandbox,
  so the call is asked. Once ready, the daemon removes the temp dirs of
  probes abandoned more than a minute earlier. A mutating call
  waits at most 90 ms for the turn's start checkpoint, so the snapshot
  precedes the change. Measured by `test/perf` (`make perf`).
* Daemon RSS < 80 MB (`daemon.max_rss_mb`; soft Go memory limit at ¾).
* Text returned to the model ≤ 32 KiB (`textutil.ModelCap`); larger payloads go
  through `visibility:["app"]` paginated tools.
* UI `tools/call` concurrency ≤ 3 per view (client queue).
* Inline card emits `size-changed` within 20 ms of mount.
* Fail matrix: `strict`/`ci`/`readonly` → fail-closed (deny + alert) on
  daemon timeout/unavailable; `dev` → security decisions fall back to local
  in-process policy evaluation, telemetry/memory hooks fail open with a
  structured warning log.
* `force_ask` from managed rules can never be downgraded by profile,
  auto-approval or user rules (only upgraded to `deny`); in `ci` it becomes
  `deny` (no human present).
* Writes from the daemon (patcher, rewind, rename) are verified with
  `EvalSymlinks` boundary checks against `writable_roots` and written
  atomically (temp + fsync + rename). Every deletion captures the blob into
  shadow git first.

## 4. Package map

| Package | Responsibility |
|---|---|
| `internal/buildinfo` | version, commit, date |
| `internal/paths` | data/run/log dirs, socket/pipe names, workspace state dirs |
| `internal/protocol` | JSON-RPC types, method names, hook I/O contract, shared payloads |
| `internal/ipc` | transport (UDS / named pipe), framing, client & server |
| `internal/config` | `agy-x.toml` schema, defaults, load/merge, validation, JSON Schema, comment-preserving editor |
| `internal/store` | SQLite (WAL, FTS5), migrations, single-writer goroutine |
| `internal/policy` | command parsing (mvdan/sh), prefix trie, path globs, profiles, decisions |
| `internal/sandbox` | Seatbelt / bwrap+Landlock / Job Objects+ACL, `sbx` runner, failure classifier |
| `internal/approval` | on-failure escalation state machine |
| `internal/patcher` | patch parsing (apply_patch + unified diff), verification, transactional writes |
| `internal/vcs` | shadow git (checkpoints, rewind, deletion blobs), git helpers, worktree primitives |
| `internal/worktree` | orchestration: create/list/diff/verify/merge/cleanup, conversation binding |
| `internal/transcript` | inode+offset tailer, step parser, token/latency ledger, X-ray |
| `internal/memory` | stage-1 extraction, stage-2 governance, scoped injection |
| `internal/codeintel` | LSP client pool, tree-sitter outlines |
| `internal/gate` | Stop quality gate, error-hash circuit breaker |
| `internal/bridge` | AGENTS.md / CLAUDE.md / .claude rules+skills / Antigravity rules discovery |
| `internal/tools` | MCP tool catalog shared by mcpserver and daemon |
| `internal/mcpserver` | go-sdk stdio server, UI resources |
| `internal/daemon` | lifecycle, service wiring, hook handlers, tool handlers, reaper |
| `internal/hook` | `agy-x hook` client runner |
| `internal/doctor` | diagnostics |
| `internal/proc` | detached spawn, process groups / job objects, tree kill |
| `internal/textutil` | truncation, error-line extraction, normalization, hashing |
| `internal/uiassets` | `embed.FS` with built UI bundles |
