# Phase 4 contracts — MCP App views, host-emulation tests, doctor

Ground rules as in `phase1.md`. The Go daemon is the source of truth for every
payload: each view reads the handler named below and types its payload in
`ui/shared/types.ts`. No view invents data; when a field is missing the view
shows an explicit empty state.

## Host facts the views rely on (ARCHITECTURE §1.4)

* One self-contained HTML document per view (`vite-plugin-singlefile`),
  served as `ui://agy-x/<view>` with MIME `text/html;profile=mcp-app`.
* CSP `default-src 'none'` plus inline script/style and `data:`/`blob:`:
  no fetch, no WebSocket, no external fonts, scripts, styles or images.
  `ui/build.mjs` rejects external references; the contract test re-checks the
  embedded copies.
* No usable browser storage and no reliable teardown event: in-flight calls
  are aborted when the frame closes, and a virtualized chat drops the frame
  without `ui/resource-teardown`. Every UI state change that should survive
  a reopen (selected tab, filters, expanded rows, drafts of config edits) is
  written through `app_ui_state` **when it changes** (eager persistence),
  and read back during boot. A view boots from zero state: it renders a
  useful empty/loading state before any call returns.
* zod (inside the ext-apps SDK) probes `eval` with `Function("")` unless
  told not to, which the CSP reports as a violation. `shared/nojit.ts` sets
  `globalThis.__zod_globalConfig.jitless = true` and is the first import of
  `shared/boot.tsx` and `shared/bridge.ts`, so it runs before zod loads.
* At most 3 concurrent `tools/call` per view (`shared/queue.ts`,
  `MAX_IN_FLIGHT = 3`). Every call goes through `Bridge.call`.
* Inline card: auto-resize starts at 150 px, max 800 px. The card must emit
  its first `ui/notifications/size-changed` within 20 ms of mount, so the
  first render is synchronous with a fixed-height skeleton, and content that
  arrives later re-measures.
* Model-facing text ≤ 32 KiB. Views page large data through the app-only
  tools (`visibility: ["app"]`), never through model tools.
* Theme: host CSS variables through `applyHostStyleVariables`, fallbacks in
  `shared/theme.css`; `data-theme` follows `hostContext.theme`.

## Shared modules (`ui/shared/`)

| Module | Contract |
|---|---|
| `nojit.ts` | Side-effect module: zod's jitless flag (see above). Must stay the first import. |
| `bridge.ts` | `createBridge(view, autoResize)`: registers the host handlers (tool input/result/cancel, host context, teardown) before `connect()`. `call(name, args)` → `CallResult<T>` through the queue; on `isError` the envelope's `data` is still returned (a refused merge's conflicts, a refused write's issues), with `ok: false`. `persist(key, value)` / `restore(key)` wrap values as `{v}` under the key `<view>:<key>`. `onFlush(fn)` runs on `ui/resource-teardown`, `pagehide` and `visibilitychange` to hidden. With `autoResize` the bridge sends its own first `size-changed` right after `connect()` (measured from the skeleton) and then follows a `ResizeObserver`, coalesced to one message per animation frame and only when the size changed. |
| `boot.tsx` | `boot(view, App, {autoResize, skeleton})` renders the skeleton synchronously, then the app once the bridge connects. Hooks: `useBridge`, `useHostEvents`, `useTool`. |
| `queue.ts` | FIFO limiter, `MAX_IN_FLIGHT = 3`. A finishing task hands its slot directly to the next waiter, so a newcomer can never slip in between. Exposes `inFlight`, `peakInFlight`, `pending`. |
| `persist.ts` | `usePersistent(bridge, key, initial, {debounceMs})` → `[value, set, restored]`. Discrete changes are written at once (next microtask); typing uses `TYPING_DEBOUNCE_MS` (150 ms). Writes of one key are chained so an older value never lands last; pending writes flush on `onFlush`. A change made before the stored value arrives wins over it. |
| `probe.ts` | `window.__agyx = {view, ready, calls, failedCalls, persisted, errors, marks, queue()}` for the host-emulation tests: counters and `performance.now()` marks (`skeleton`, `app-created`, `connected`, `size-changed`, `ready`). Present in production builds; holds no payload data. |
| `format.ts` | Formatters; each unit is chosen after rounding (no "60 s", "1m 60s", "1000k", "1024 KiB"). |
| `types.ts` | `ToolEnvelope<T>`, `CallResult<T>`; per-view payload types live in `<view>/types.ts`. |
| `ui.tsx` | Component kit (no third-party UI library); `Tabs` sets `role="tab"`, `aria-selected` and `data-testid="tab-<id>"`, `ErrorBox` sets `data-testid="error"`. |

Structured result envelope (Go `result(text, card, workspace, data)` and
`errorResultData(text, card, workspace, data)` for refusals):
`structuredContent = {card, view, workspace, data, error?}`.

## Views

### inline (`ui://agy-x/inline`) — result card for model tools

Rendered under the chat message of `x_patch_apply`, `x_checkpoint_create`,
`x_checkpoint_list`, `x_rewind`, `x_gate_run`, `x_policy_explain`,
`x_semantic_rename`, `x_worktree_merge`, `x_btw`. It switches on
`structuredContent.card`:

| card | Shows | Actions (app tools) |
|---|---|---|
| `patch` (also `x_semantic_rename`) | files changed (+/−), checkpoint id, dry-run preview | Rewind this change → `app_rewind` (confirm), then Undo rewind |
| `checkpoints` (`items`, `created`) | checkpoint row(s) | Diff → `app_diff_page`, Rewind → `app_rewind` |
| `rewind` | restored/removed paths, safety checkpoint | Undo rewind → `app_rewind` to the safety checkpoint |
| `gate` | status, per-check rows, file:line errors (`parse.ts` `fileLines`) | Re-run is model-only (no app action) |
| `policy` | decision badge, rule id, reason, sandbox spec | — |
| `worktree-merge` | preflight, conflicts, commit, checkpoint | — |
| `btw` | answer text | — |
| anything else | text content as preformatted fallback | — |

Collapsed height ≤ 150 px, expandable to 800 px. Overflow is measured on an
unclamped inner wrapper (`ceil(getBoundingClientRect().height)`), so a card
that fits shows no expander. The expand state is persisted per card
(`inline:expanded:<cardKey>`, an FNV-1a hash of the result).

### sidepanel (`ui://agy-x/sidepanel`) — Context X-Ray

Opened by `x_context_xray` and by its `aux_pane` entrypoint. Data:
`app_xray` (ledger), `app_transcript_page` (paged steps),
`app_checkpoints` + `app_diff_page` + `app_rewind` (timeline, diff,
dry-run preview, rewind with confirmation), `app_policy_audit`,
`app_profile_set`. Tabs: Context (composition, offenders, repeated reads,
cache busts, turns), Steps, Checkpoints, Policy, Profile. Persisted: tab,
selected checkpoint, policy scope, expanded policy rows, page cursors.

### dashboard (`ui://agy-x/dashboard`) — worktrees, memory, cost

Opened by `x_dashboard` and its `global` entrypoint. Tabs and data:
Worktrees (`app_worktrees`, `app_worktree_action` verify / preflight /
merge / cleanup / refresh; merge and cleanup confirm first; a refused
merge shows its conflicting paths from the refusal's data), Memory
(`app_memory_list`, `app_memory_action`, `app_memory_audit`: filter,
search, approve, pin/unpin, archive/restore, edit, delete, audit trail),
Analytics (`app_analytics`: days window, by day/model/conversation/
workspace/hook), Gates (`app_gate_history`, circuit state), System
(daemon, `app_lsp_status`, `app_logs_page`). Persisted: tab, board
selection and merge strategy per workspace, memory filters, query and
edit drafts, analytics window, gates and logs views.

### config-viewer (`ui://agy-x/config-viewer`) — policy editor

Opened by `x_config_view` and its `file` entrypoint for `.toml`. Data:
`app_config_read` (`{path, layer, content, hash, trusted, exists, …}`),
`app_config_validate` (`{path, edits}` or `{path, content}` → issues with
line/column), `app_config_write` (`{path, edits, base_hash}`). Visual
sections: Profile, Sandbox, Rules, Gate, Worktree, Memory; tabs Visual,
Raw (validate only; raw text is never written), Diff. Each change is one
keyed edit (a later change to the same key replaces it, a change back to
the original drops it), with per-edit Undo and Discard all. Validation runs
350 ms after a change and again before every save; an error blocks Save.
A write names the content it edited (`base_hash`, required for an existing
file); a mismatch is refused with `{conflict: true}` data and nothing is
written; Reload re-reads the file and keeps the pending edits. Drafts are
persisted per file (`draft:<path>`, with the base hash, capped at 60 KiB to
stay under `app_ui_state`'s 64 KiB). Saving through the editor trusts the
saved content. The schema has no network allow-list, only the per-profile
`network` switch, which the Sandbox section edits.

## Host-emulation tests (`ui/tests/e2e`, Playwright, Chromium)

* `ui/tests/host/` is the test host. `scenario.mjs` builds a synthetic
  sandbox (private `HOME`, `AGYX_DATA_DIR`, a git workspace with a trusted
  `agy-x.toml`) and drives a session through the real hooks and
  `agy-x mcp-server` (stdio, MCP client SDK): a transcript, policy
  decisions, a failing then passing Stop gate, checkpoints, memories and a
  worktree. `server.mjs` serves the host page on 127.0.0.1 and each view's
  document as read with `resources/read`, under the production frame CSP
  (`default-src 'none'`, no `'self'`, `report-uri`). `page.ts` mounts each
  view in an `<iframe sandbox="allow-scripts">` (opaque origin) and connects
  it with the ext-apps `AppBridge`; view `tools/call`s are proxied to the
  real server, optionally delayed (`delayMs`) to force queueing.
* The `hp` fixture guards every test: no request outside the test host, no
  unexpected request to it, no CSP violation (console,
  `securitypolicyviolation` inside the frame, report-uri), no uncaught page
  error, and at most 3 app calls in flight, both as the host saw them and
  in each view's own queue.
* Specs: `inline.spec.ts` (every card kind from a real result, first
  `size-changed` ≤ 20 ms after the skeleton mark, enforced with
  `AGYX_UI_TIMING=1`; the view's own share, without the host handshake,
  ≤ 10 ms in every run; ≤ 150 px collapsed and
  ≤ 800 px expanded, expand state across an abrupt and a graceful
  teardown, rewind and undo, theme), `sidepanel.spec.ts`,
  `dashboard.spec.ts` and `config-viewer.spec.ts` (every tab renders the
  scenario's data, the view calls only `app_*` tools, persisted state
  across an abrupt teardown, a burst of delayed calls peaks at exactly 3,
  the view's own actions: rewind preview, profile switch, preflight, a
  conflicting merge, memory pin/unpin, staged/validated/saved config edits,
  an invalid value blocking Save, a disk conflict, theme).
* Node unit tests (`ui/tests/unit`, `node --test`, Node's type stripping):
  `CallQueue` (limit, FIFO, the slot hand-off race, failures), `Persister`
  (coalescing, ordering, flush), formatters and the inline parsers.
* `pnpm test` runs both; `AGYX_BIN` selects the binary (default
  `bin/agy-x`, built by the global setup when absent).

## doctor (`agy-x doctor [--fix] [--json] [--workspace DIR] [--no-spawn]`)

Each check reports `ok | warn | fail | skip` with detail and a fix hint.
Without `--fix` doctor creates nothing (the data dir is resolved with
`paths.Planned()`); its one side effect is starting the daemon when it is
down, as a hook would, which `--no-spawn` turns off. `--fix` runs the fix of
each fixable check that is not ok and then runs the check again. Daemon-side
checks go through the `daemon.doctor` RPC, so the single writer does them.
Exit code 1 when a check fails, 2 on usage errors.

| Check | Fails / warns when | `--fix` |
|---|---|---|
| `binary` | — (reports version, commit, path) | — |
| `plugin` | `plugin.json` lacks name/version, `hooks.json` lacks the `agy-x` group for all 6 events (`bin/agy-x hook <Event>`), `mcp_config.json` does not run `bin/agy-x mcp-server`, `bin/agy-x` is not this binary | — |
| `datadir` | missing, not a directory, not private (0700 on unix) | create 0700 / chmod |
| `runfiles` | a pid file whose process is gone (or whose lock is free), a socket nobody answers on; checked under `TryLock` of the daemon lock so a starting daemon is never raced | remove them while holding the lock |
| `daemon` | unreachable after a spawn, version or protocol mismatch (fail); RSS over `max_rss_mb` (warn) | restart: shutdown, wait, spawn, verify |
| `ipc` | socket not 0600 / dir not 0700 / not owned by the user (unix); pipe DACL not protected or allowing anyone but the user (Windows, SDDL from `GetNamedSecurityInfo`) | chmod (unix) |
| `store` | `integrity_check` not ok, journal mode not WAL, FTS5 missing, FTS index damaged, schema behind | rebuild the FTS index |
| `git` | git missing or older than the features need | — |
| `sandbox` | no OS sandbox: fail when the active profile fails closed and requires one, else warn | — |
| `config` | a layer has errors (fail); the workspace layer is untrusted (warn: trust is the user's decision) | — |
| `bridge` | `bridge.ValidateSources` reports a problem | — |
| `worktrees` | orphan worktrees or branches without a record, live records whose directory is gone (warn) | drop stale records (branches are kept) |
| `lsp` | no configured language server on PATH (warn) | — |
| `alerts` | alerts in the last 24 h (warn) | — |
