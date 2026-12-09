# agy-x views — conventions

The four MCP App views (`inline`, `sidepanel`, `dashboard`, `config-viewer`)
are React 19 single-file documents served by the Go daemon as
`ui://agy-x/<view>`. Contract: `docs/contracts/phase4.md`. Ground truth for
every payload: `tests/fixtures/*.json`, recorded from the real binary by
`node tests/host/capture.mjs` (re-run it after changing a Go payload).

## Host rules (hard)

* CSP `default-src 'none'`: no fetch, no WebSocket, no external font, script,
  style or image. Everything is bundled; `build.mjs` rejects external refs.
* No `localStorage`/`sessionStorage`/cookies/IndexedDB. State that should
  survive a reopen (tab, filters, paging offset, expanded rows, drafts)
  goes through `usePersistent` (eager: written on change, flushed on hide).
* Every server call goes through the bridge (`useTool`, `bridge.call`): the
  queue keeps at most 3 calls in flight. Never call `app.callServerTool`
  directly.
* Views call app-only tools (`app_*`) for data. Model tools (`x_*`) are
  only received as the host's tool result (`useHostEvents().result`).
* A tool result may arrive without `structuredContent.data` (the server
  drops it above 1 MiB): fall back to the app tool that pages the data.
* Zero state: render a useful skeleton/empty state before any call returns;
  never assume data exists. Errors show `ErrorBox` with a retry.
* A refused call (`ok: false`) may still carry `data` (a merge's conflicts,
  a write's issues or `{conflict: true}`). Check `ok` before treating
  `data` as a success; show the refusal's data next to its error.
* No `eval`/`new Function` anywhere, including in dependencies: the CSP
  reports it. `shared/nojit.ts` stays the first import of `boot.tsx` and
  `bridge.ts` (it turns off zod's eval probe).
* The sandboxed frame blocks form submission: use buttons, not
  `<form onSubmit>`.

## Kit (`shared/`)

| Module | Use |
|---|---|
| `boot.tsx` | `boot(view, App, {autoResize?})` in `main.tsx`. Hooks: `useBridge()`, `useHostEvents()` (`{input, result: {envelope, raw, text}, cancelled, theme}`), `useTool<T>(name, args, {skip})` → `{data, text, error, loading, reload}` (drops stale responses, keeps the last data while reloading). `Skeleton`. |
| `persist.ts` | `usePersistent(bridge, key, initial, {debounceMs})` → `[value, set, restored]`. Keys are per view already; add the workspace or entity id to the key when the state belongs to one. Text inputs: `debounceMs: TYPING_DEBOUNCE_MS`. |
| `ui.tsx` | `Badge`, `Button` (async onClick → busy state), `ConfirmButton` (two-step, for destructive actions), `Tabs`, `Table` (columns + rows), `Empty`, `ErrorBox`, `Notice`, `Pager`, `Section`, `KV`, `Meter`, `StackBar`, `Toolbar`, `Select`, `TextInput`, `Mono`, `Bytes`, `Duration`, `Ago`, `DiffView`, `Expander`, `decisionTone`, `statusTone`. |
| `bridge.ts` | `createBridge(view, autoResize)` (called by `boot`); `call` → `CallResult<T>`; `persist`/`restore` (`{v}` under `<view>:<key>`); `onFlush`. |
| `nojit.ts` | Side effect only: zod jitless. First import. |
| `queue.ts` | `CallQueue` (`MAX_IN_FLIGHT = 3`, FIFO, slot hand-off). |
| `probe.ts` | `window.__agyx` counters and marks for the tests. |
| `format.ts` | `fmtBytes`, `fmtDuration` (ms), `fmtAgo`/`fmtTime` (epoch ms), `fmtTokens`, `fmtUSD`, `fmtPct` (ratio), `shortId`, `plural`, `clampText`. |
| `types.ts` | `ToolEnvelope<T>` (`{card, view, workspace, data, error}`), `CallResult<T>`. Per-view payload types live in `<view>/types.ts`. |
| `theme.css` | Tokens (`--bg --bg2 --bg3 --fg --fg2 --fg3 --border --border2 --info --ok --warn --danger` and `-bg` variants, `--mono`) and classes `x-*` (layout: `x-view x-row x-col x-grow x-grid x-card x-stat-value x-stat-label x-muted x-faint x-small x-ellipsis x-num x-pre`). |

## Payload facts

* Several Go payloads are untagged structs, so their keys are Go field
  names: memories (`ID`, `Content`, `Status`, …), worktrees (`Name`,
  `Path`, `Status`, `Dirty`, …), worktree preflight/merge results,
  `x_policy_explain` (`Decision`, `RuleID`, `Subject`, `Trace`), sandbox
  capabilities. Type them exactly as recorded.
* Times: most rows use epoch milliseconds (`createdAt`); memories, memory
  audit and gate history use ISO-8601 strings. Convert with
  `Date.parse` before `fmtAgo`.
* Gate check `duration` is nanoseconds; `duration_ms` is milliseconds.
* Paging: `cursor` in, `nextCursor` out (empty when done).

## Design

Quiet, dense developer-tool UI that sits inside the host: host CSS
variables, 13 px base, no decorative gradients, shadows or emoji, no
marketing copy. Status by `Badge` tone, numbers tabular. Every interactive
element is a real `button`/`input`/`select` with a label; keyboard usable.
Destructive actions (delete, rewind, cleanup, merge) use `ConfirmButton`
and show the result. Copy is short, specific and names what will happen.

## Test hooks

Stable `data-testid`s for the host-emulation tests:
`view-<view>` on the root, `tab-<id>` on tab buttons (pass through `Tabs`
ids), `table-<name>`, `action-<verb>` on action buttons, `empty-<name>`,
`error` on `ErrorBox`. `window.__agyx` (shared/probe.ts) exposes counters.

Pure helpers a test should reach without a browser go in their own module
with no React or DOM import (`inline/parse.ts`, `shared/format.ts`,
`shared/queue.ts`, `shared/persist.ts`'s `Persister`).

## TypeScript

Erasable syntax only (`erasableSyntaxOnly`, `verbatimModuleSyntax`): no
enums, namespaces or parameter properties, and `import type` for types, so
Node's type stripping runs the shared modules in the unit tests as they are.
Relative imports in modules the unit tests load carry the `.ts` extension.

## Checks

* `pnpm typecheck` (`tsc --noEmit -p .`) and `pnpm build` (`node build.mjs`
  [view]: size budget and external-reference check; writes
  `internal/uiassets/dist/<view>.html`). Rebuild the binary after a build:
  the views are embedded.
* `pnpm test:unit` (`node --test tests/unit/`).
* `pnpm test:e2e` (Playwright host emulation; `AGYX_BIN` picks the binary,
  else `bin/agy-x`). Specs share one synthetic sandbox per worker: a test
  that changes shared state (the config file, a profile, a persisted tab)
  restores it before it ends.
