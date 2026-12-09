# agy-x

agy-x is a native plugin for [Antigravity](https://antigravity.google) (2.34.0 or later). It adds to
the agent:

* a policy engine and an OS sandbox for commands;
* lossless checkpoints and rewind;
* isolated git worktrees for parallel workers;
* context and cost visibility;
* governed long-term memory;
* language-server code intelligence;
* a quality gate that stops the agent from finishing on broken code.

It uses only the host's official extension points: lifecycle hooks, MCP tools, MCP Apps, subagents,
skills and rules.

agy-x is one static Go binary (`CGO_ENABLED=0`) for macOS, Linux and Windows on amd64 and arm64.
The binary is:

* the hook client;
* the MCP server;
* a resident daemon that holds the state;
* a control CLI.

## What it does

| Subsystem | What you get |
|---|---|
| Sandbox, policy, approval | Every command passes `PreToolUse`, which allows, asks, force-asks or denies it. Allowed commands are rewritten to run inside the OS sandbox: Seatbelt on macOS, bubblewrap or Landlock on Linux. On Windows no sandbox is usable yet (a restricted token cannot stop a command from deleting or renaming files), so `dev` asks before each command, `strict` denies, and the quality gate reports that it could not run its checks (it does not run them unsandboxed). Managed rules always force-ask or deny: force pushes, production deploys, pipe-to-shell, secret reads, writes outside the project, tampering with agy-x itself. On a sandbox or network denial, the `dev` profile asks once for a targeted elevated retry. |
| Patch, Shadow Git, rewind | `x_patch_apply` applies multi-file patches atomically, with symlink-safe boundary checks. A Shadow Git repository outside your repository snapshots every turn. Deleted, untracked and ignored files are captured losslessly before a write, and `/rewind` restores any checkpoint without touching your git history. |
| Worktrees | `x_worktree_create`, `_diff`, `_verify`, `_merge` and `_cleanup` give each worker subagent its own branch and directory. Merges run a three-way preflight (`git merge-tree`) and scoped verification first. |
| Context X-Ray | `/ctx` shows where the context window goes (tool output, files, schemas, repeated reads), the cache hit rate and the latency. `/compact <intent>` compacts around a faithful working brief. `/btw` answers side questions. |
| Memory | Corrections and decisions from transcripts are staged, then promoted under governance (utility, staleness, user approval). Relevant items are injected at turn start within a byte budget. |
| Code intelligence | Outline, definition, references, diagnostics and semantic rename via a pool of gopls, typescript-language-server, pyright and rust-analyzer, with tree-sitter fallbacks. |
| Stop gate | When the agent tries to finish, the checks affected by the turn's diff run in the sandbox (go vet/test, tsc, eslint, ruff, cargo check, or your own). Failures send the agent back with file:line errors. A circuit breaker stops retries of the same failure and asks for a blocker report instead. |
| Rule bridge, profiles | Existing `AGENTS.md` / `CLAUDE.md` / Cursor rules are bridged into the session. `/profile` hot-switches `readonly`, `dev`, `strict` and `ci`. |

The UI comes as four MCP App views, bundled into the binary with no external fonts or CDNs:

* an inline result card;
* a side panel;
* a dashboard: worktree board, memory console and cost analytics;
* a visual `agy-x.toml` policy editor.

## Requirements

* Antigravity 2.34.0 or later.
* `git` on `PATH`, needed for checkpoints, worktrees and the gate.
* Optional: language servers on `PATH` (`gopls`, `typescript-language-server`, `pyright-langserver`,
  `rust-analyzer`).
* Linux sandboxing uses `bwrap` when installed, otherwise Landlock (kernel 5.13 or later).

## Install

Build and stage the plugin directory (Go 1.26 or later):

```sh
make plugin            # → dist/agy-x (manifests, skills, agents, rules, bin/agy-x)
make validate          # agy plugin validate --strict dist/agy-x
```

Install it for one project by copying `dist/agy-x` to `<project>/.agents/plugins/agy-x`. To install
it for your user, run `agy plugin install ./dist/agy-x`. Release archives built by goreleaser contain
the same directory, signed and checksummed.

The first hook or MCP call starts the daemon. It runs once per user and exits after it has been idle
for a while. State lives in `$AGYX_DATA_DIR`, else the host's `$PLUGIN_DATA`, else the OS default:
`~/Library/Application Support/agy-x`, `$XDG_STATE_HOME/agy-x` or `%LOCALAPPDATA%\agy-x`.

## Profiles

| Profile | Sandbox | Approval | On agy-x failure | Gate |
|---|---|---|---|---|
| `readonly` | read-only, no network | on request | fail closed | off |
| `dev` (default) | workspace write, no network | ask on a sandbox denial | fail open | on |
| `strict` | workspace write, no network | ask for anything not known safe | fail closed | on |
| `ci` | workspace write, no network | never: anything that would ask is denied | fail closed | on |

Switch with `/profile strict`, `x_profile`, or `agy-x ctl profile strict`.

## Configuration

Settings merge in this order:

1. built-in defaults (`agy-x ctl init --print` shows every option);
2. the global file `$AGYX_CONFIG` or `<data dir>/agy-x.toml`;
3. the workspace file `agy-x.toml`.

A workspace file is a policy change made by whoever controls the repository. Its settings are
ignored until you trust its exact content: run `agy-x ctl trust`, or save it from the agy-x policy
editor. After any later change the file is ignored again until you re-trust it. Sandboxed commands
can never write it.

```toml
profile = "dev"

[[rules]]
id = "migrations"
tools = ["command"]
commands = ["alembic upgrade", "rails db:migrate"]  # token prefixes
decision = "force_ask"
reason = "Schema migrations need a human"

[[gate.checks]]
name = "unit"
match = ["src/**/*.py"]
command = "pytest -q {files}"
```

## Commands

```text
agy-x daemon [--foreground]   run the daemon (normally auto-started)
agy-x mcp-server              MCP server on stdio (started by the host)
agy-x hook <event>            hook client for SessionStart, PreInvocation, PostInvocation,
                              PreToolUse, PostToolUse and Stop
agy-x doctor [--fix]          check the installation and repair what it can
agy-x ctl <command>           status, ping, shutdown, profile, checkpoints, checkpoint,
                              rewind, policy, init, validate, trust, gc, tool
```

## Guarantees and limits

* **Hook latency.** `PreToolUse` is budgeted at 150 ms end to end, with a P99 target of 15 ms. The
  daemon decides in about 2 ms at p99 (writes included, with their pre-write capture); process start
  dominates the rest. When the daemon cannot answer in time, the strict, readonly and ci profiles
  deny and raise an alert. dev evaluates the same policy in the hook process, so a managed
  `force_ask` still asks.
* **Recovery.** A killed daemon is replaced by the next hook. Process groups a crashed daemon left
  running are killed by its successor. A damaged database is moved aside, never deleted.
* **Model-facing results.** Results are capped at 32 KiB of text. Larger data is paged through
  app-only tools.
* **Memory.** The daemon stays under 80 MB RSS: it sheds caches and sets a soft Go memory limit.
* **Sessions.** The host has no `SessionEnd`. Conversations are finalized by `Stop` and an idle
  reaper.
* **Tool output.** The host does not pass tool output to `PostToolUse`, so agy-x tails the
  transcript to read it.
* **Retention.** Records are bounded by retention, applied daily or by `agy-x ctl gc`. Hook events
  are kept 14 days, policy audit 90 days, and transcript data 30 days after a conversation goes
  idle. Shadow Git keeps each conversation's newest 200 checkpoints plus everything younger than 14
  days.

Verification results for each phase are recorded in [docs/EVIDENCE.md](docs/EVIDENCE.md). The design
is in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Development

```sh
make build     # bin/agy-x
make test      # unit and integration tests
make race      # the same under the race detector
make contract  # golden tests of hook output and the MCP surface (go test ./test/contract -update)
make security  # policy bypass, boundary escape and trust tests
make chaos     # kill, hang and corrupt the daemon; every hook must still answer correctly
make perf      # hook latency and daemon memory through the release binary (quiet machine)
make stress    # concurrent worktree operations under the race detector
make cross     # all six OS/architecture builds plus vet
make ui        # rebuild the embedded MCP App views (pnpm)
make e2e       # the views in a sandboxed iframe against the real server (Playwright)
make release-check  # goreleaser check and an unsigned snapshot build
```

Go 1.26 or later is required: the module's dependencies need it. Node 26 and pnpm 12 are needed
only to rebuild the views; the built views are committed in `internal/uiassets/dist`, and CI fails
when they differ from their sources. CI (`.github/workflows/ci.yml`) runs all of the above on Linux,
macOS and Windows. A `v*` tag publishes a draft release with signed checksums and SBOMs
(`.github/workflows/release.yml`); `docs/contracts/phase5.md` shows how to verify it.

## License

Apache-2.0. See [LICENSE](LICENSE).
