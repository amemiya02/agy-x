# Verification evidence by phase

Each phase ends with a gate. This file records what was run and what it
showed, on the development machine (macOS arm64, Go 1.26) unless stated.
Linux and Windows runtime coverage comes from the CI matrix (Phase 5).

## Phase 0 — contracts and scaffold

* Host contract, schemas and package contracts locked in
  `docs/ARCHITECTURE.md` and `docs/contracts/phase{1,2,3}.md`.
* `CGO_ENABLED=0 go build ./...` and `go vet ./...` clean on the scaffold.

## Phase 1 — sandbox, policy, approval, patcher, Shadow Git, IPC, MCP server

* `CGO_ENABLED=0 go build ./...`: ok.
* `go vet ./...` clean with `GOOS=darwin`, `GOOS=linux`, `GOOS=windows`; gofmt clean.
* `go test -race -count=1` over all Phase 1 packages — all pass:
  approval, config, daemon, hook, ipc, mcpserver, patcher, paths, policy,
  proc, protocol, sandbox, state, store, textutil, uiassets, vcs and the
  `test/security` suite (149 policy bypass cases, filesystem-boundary
  escapes, config trust, control-CLI self-tamper, sandboxed `ctl trust`).
* Cross builds: linux/amd64, linux/arm64, windows/amd64, windows/arm64,
  darwin/amd64, darwin/arm64.
* Hook latency (PreToolUse): daemon in-process p50 0.16 ms / p99 0.51 ms
  (2,104 samples); end-to-end `agy-x hook PreToolUse` with the stripped
  release binary p50 ≈ 7.3 ms / p99 7.8–9.1 ms (process start ≈ 1.7 ms of
  it). Budget: P99 < 15 ms.
* Daemon RSS 25.1 MB, Go heap 2.4 MB at steady state. Budget: < 80 MB.
* Security hardening verified by tests: workspace `agy-x.toml` applies only
  after `agy-x ctl trust` (content-hash trust store outside the sandbox);
  sandboxed peers may call only read-only daemon methods; strict/ci profiles
  deny wrapped commands when the OS sandbox cannot enforce them; host edit
  tools and `x_patch_apply` are confined to project roots.
* Not executed locally: Linux bubblewrap/Landlock runtime paths and the
  Linux no-new-privs peer test (need a Linux host), Windows restricted-token
  runtime. They run in CI.

## Phase 2 — transcript, memory, codeintel, rule bridge, daemon integration

* `go test -race -count=1 ./...`: 23 packages pass — approval, bridge, cli,
  codeintel, config, daemon, hook, ipc, mcpserver, memory, patcher, paths,
  policy, proc, protocol, sandbox, state, store, textutil, transcript,
  uiassets, vcs, `test/security`. The same 23 pass without `-race`.
* Release-tag build (`grammar_subset` and the per-language grammar tags,
  as in the Makefile and `.goreleaser.yaml`): codeintel tests pass.
* Cross builds: linux/amd64, linux/arm64, windows/amd64, windows/arm64,
  darwin/amd64, darwin/arm64. `go vet` clean for darwin, linux and windows;
  gofmt clean.
* Code intelligence against real servers: gopls (outline, definition,
  references, rename, diagnostics) and typescript-language-server (warm
  definition 1.3 ms) pass. Tree-sitter outline for Go, TypeScript, TSX,
  JavaScript, Python and Rust.
* Binary: 22.73 MiB with the release grammar subset, against 25.76 MiB with
  all grammars.
* Daemon memory under a synthetic 17,501-step (9.38 MiB) transcript plus
  700 hook calls: peak resident 55–59 MiB, physical footprint 38–40 MiB
  after the workload, settling near 20 MiB; Go heap 12–14 MiB. Budget:
  < 80 MB. The daemon sets a soft Go memory limit of ¾ of `max_rss_mb`
  unless `GOMEMLIMIT` is set.
* Hook latency, daemon side (same workload): PreToolUse p50 0.13 ms /
  p99 0.52 ms / max 1.1 ms; PreInvocation p99 1.6 ms; PostToolUse p99
  0.14 ms; Stop p99 0.16 ms.
* Hook latency, end to end (`agy-x hook PreToolUse` spawned per call):
  burst p50 8.13 ms / p99 15.18 ms; within a turn p50 8.05 ms / p99
  12.85 ms. Budget: P99 < 15 ms. The first call after ≥ 0.3 s of idle takes
  about 25 ms. This is macOS power management, not agy-x: `/usr/bin/true`
  goes from 1.73 ms to 6.95 ms after the same idle, and `agy-x version`
  from 7 ms to 22 ms. Process start is 6.98 ms p50, of which package init
  is 1.15 ms (from about 4.5 ms before regexes were made lazy).
* Cold SessionStart with the 17.5k-step transcript: 186–714 ms. Budget: 4 s.
* Defects the gate found, each fixed with a regression test:
  * Diagnostics from before an edit were reported as current. A pending
    language-server publication is now an explicit error
    (`ErrDiagnosticsPending`), and `x_get_diagnostics` names the
    files that are still being checked.
  * Tree-sitter returned an empty outline when a parse timed out. A parse
    that stops early is now an error, and the outline falls back to the
    language server. Parses are capped at 1 MiB of input, a 32 MiB memory
    budget, 3 s and one parse at a time.
  * An IPC connection could register after `Shutdown` (data race).
  * PreToolUse waited up to 90 ms behind queued turn checkpoints. Identical
    unstarted checkpoint requests now merge.
  * The ingest buffers kept dropped steps alive. The buffer is now bounded
    to 2,000 steps or 4 MiB.
  * The darwin RSS probe reported the peak, not the current, size.
  * Definition, references and rename now accept a symbol name without a
    line.
* Not executed locally: pyright and rust-analyzer integration (pyright is
  not installed; the local rustup toolchain is broken), and Linux and
  Windows runtime. They run in CI.

## Phase 3 — Stop gate, circuit breaker, worktrees, integration

* `go test -race -count=1 ./...`: 26 packages pass — approval, bridge, cli,
  codeintel, config, daemon, gate, hook, ipc, mcpserver, memory, patcher,
  paths, policy, proc, protocol, sandbox, state, store, textutil,
  transcript, uiassets, vcs, worktree, `test/contract`, `test/security`.
  The same pass without `-race`, plus codeintel with the release grammar
  tags.
* Contract goldens (`test/contract`): 11 hook outputs and the MCP surface
  (server extensions, 47 tools, resources, an `x_policy_explain` result),
  driven through the real binary. Paths are normalized in raw and
  symlink-resolved form, so the goldens are machine-independent.
* Worktree stress (`-race`, 8 concurrent worktrees per run): 13 of 14 runs
  pass. The one failure was git itself crashing (SIGSEGV in `git rev-parse
  --show-toplevel`, Apple Git 2.54.0) while the machine ran two other test
  loops. It did not recur in 13 later runs, with or without load. agy-x
  reports such a crash as a failed command and changes nothing.
* Cross builds for six targets, `go vet` for darwin, linux and windows, and
  gofmt are clean. `agy plugin validate --strict` passes (skills 7, agents 3,
  rules 1, hooks 1, MCP servers 1).
* End-to-end Phase 3 flows in the daemon tests:
  * The Stop gate checks only this turn's changes; a file that was already
    dirty is excluded.
  * A failing check sends the agent back with `file:line` errors.
  * A turn that ended with an error skips the gate.
  * Repeated failure opens the circuit with a BLOCKER REPORT and lets the
    agent stop; a new turn resets it.
  * The readonly profile denies writes and turns the gate off.
  * Worker flow:
    * a worker conversation is bound to its worktree, even when the
      parent conversation acted more recently;
    * its writes to the parent workspace need approval;
    * it cannot merge or remove its own worktree;
    * the parent's merge reports a safety checkpoint.
  * Forced cleanup archives, pins and restores the worktree exactly.
* Defects found by the gate and by an independent review, each fixed with a
  regression test:
  * **Turn snapshot race.** A new file written before the asynchronous
    turn-start checkpoint landed was invisible to the gate. Every mutating
    PreToolUse now waits (bounded) for the checkpoint. The paths file tools
    write are also recorded with an Lstat fingerprint taken before the
    write, and the gate adds those that changed. A write the user rejected
    therefore does not count.
  * **Sandbox escape through worktree git links.** A sandboxed command in a
    linked worktree could rewrite the worktree's `.git` file, `gitdir`,
    `commondir` or `config.worktree`, and so point git at another
    repository. These are now read-only in the sandbox. The test runs six
    real attacks, which all fail, while `git add` and `git commit` in the
    worktree still work. Without the fix, five of the six succeed.
  * **App-only tools callable by the model.** For example, the model could
    call `app_config_write` and write a self-trusted config. PreToolUse now
    denies agy-x's app-only tools to the agent (rule
    `managed.app-only-tool`).
  * **Config editor trust.** A save trusted bytes it had re-read from disk,
    and `base_hash` was optional. An edit of an existing file now requires
    the hash the editor read, writes exactly the validated bytes and trusts
    exactly those.
  * **Forced worktree removal lost work.** Before removal it now:
    * pins the branch tip (`refs/agy-x/archive/<unix>-<tip>`), even when
      the directory is already gone;
    * archives every file (tracked, untracked and ignored) losslessly into
      Shadow Git, even when the worktree was merged and has new work;
    * removes nothing if the branch moved while it was being saved.

    `x_worktree_create restore=<id>` recreates the worktree. Archives and
    pins expire after 30 and 31 days. The pin expiry is independent of
    Shadow Git availability.
  * **Exact archive restore** could empty an arbitrary directory. It now
    restores only into an empty directory or a linked git worktree. An
    identical archive made twice in one second no longer collides on its
    ref.
  * **A repository's `core.fsmonitor` command ran.** agy-x's own git calls
    (status, diff, ls-files, add) executed it. Every git invocation now
    overrides it through `GIT_CONFIG_*`. The test shows plain git running
    the hook and agy-x's git not running it.
  * **Review scope defects.** An untracked file swapped for a symlink or
    FIFO between check and read could be followed; reads now verify
    `os.SameFile` on the opened file. A type change (two patch sections
    for one file) shifted the line anchors onto the next file; anchors are
    now matched by path.
  * **Stale tool-call attribution.** The announcement is recorded only after
    a non-deny decision.
  * **Two flaky tests.**
    * The darwin RSS test now measures an anonymous mapping: the Go heap
      reuses pages macOS no longer counts.
    * A memory-injection miss under full `-race` load is now retried: the
      400 ms budget is fail-open by design.
* Observed once in Phase 3, reproduced and explained in Phase 5: an FTS5
  structure check failure (`memories_fts` segment page missing) in the
  memory concurrency test. The index was never damaged: a pooled reader's
  integrity_check used a stale copy of the index structure (see "A healthy
  database could read as damaged" under Phase 5). The idle maintenance
  added then still stands: it runs the FTS5 integrity check, rebuilds the
  index from the `memories` table when it fails (lossless, as the index is
  derived) and reports the repair. A test removes segment pages and
  verifies the rebuild.
* Not executed locally:
  * Linux and Windows runtime, which run in CI.
  * A live Antigravity session, because `agy -p` uses quota.
  * The worktree path where git reports an error but the commit landed,
    which is covered only through its decision function.

## Phase 4 — MCP App views, host-emulation tests, doctor

* `go test -race -count=1 ./...`: 27 packages pass (Phase 3's 26 plus
  `doctor`). `go vet` for darwin, linux and windows, cross builds for
  linux/amd64, linux/arm64, windows/amd64 and darwin/arm64 with
  `CGO_ENABLED=0`, and gofmt are clean. `agy plugin validate --strict
  dist/agy-x` passes (skills 7, agents 3, rules 1, hooks 1, MCP servers 1).
* Views: `tsc --noEmit` is clean with `strict`, `erasableSyntaxOnly` and
  `verbatimModuleSyntax`; the embedded documents are byte-identical with
  and without the last two flags. Sizes: inline 473.5 KiB, sidepanel
  501.3 KiB, dashboard 523.6 KiB, config-viewer 529.3 KiB (budget
  2,000,000 bytes each). `build.mjs` and the contract test find no external
  reference in any of them.
* Unit tests (`node --test tests/unit/`): 18 pass — `CallQueue`,
  `Persister`, formatters, inline parsers.
* Host-emulation suite (Playwright, Chromium, the real binary over stdio,
  production frame CSP, `sandbox="allow-scripts"`): 32 tests (inline 10,
  sidepanel 7, dashboard 7, config-viewer 8). `--repeat-each=2` on 3
  workers: 64 of 64 pass. Every test also asserts no CSP violation (console,
  in-frame `securitypolicyviolation`, report-uri), no request outside the
  test host and no uncaught error.
  * In-flight limit: with every app call delayed 150 ms, the sidepanel
    issues 16 calls, the dashboard 17 and the editor 15; each peaks at
    exactly 3, both as the host sees it and in the view's own queue.
  * Inline first `size-changed`, from the synchronous skeleton paint:
    12.7–14.2 ms on one worker (42 mounts) and 13.7–19.2 ms on 3 parallel
    workers (28 mounts); the limit is 20 ms. A probe split one worker's
    time: the view needs 0.3 ms to send `ui/initialize` and about 2 ms
    after the reply; Chromium takes about 9 ms to deliver that first
    `postMessage` from the loading out-of-process frame to the host, which
    answers in 0.3 ms. The view cannot send a size before the handshake,
    so the remaining margin depends on the host's message latency.
  * Eager persistence: the selected tab (all views), the inline expand
    state, the sidepanel's selected checkpoint and the editor's draft
    survive a teardown without `ui/resource-teardown`.
* `agy-x doctor` on the development machine (`--no-spawn`, no daemon
  running): 11 ok, 1 warn (pyright is not installed), 2 skipped
  (daemon-side checks). Doctor tests (8) cover check-only creating
  nothing, the private data dir fix, stale run files, the plugin layout,
  hook commands, pipe SDDL parsing, FTS damage repaired through the
  daemon, and stale worktree records.
* Defects found while building and testing Phase 4, each fixed with a
  regression test:
  * **CSP violation on every view.** zod, inside the ext-apps SDK, probes
    `Function("")`, which the frame CSP reports. `shared/nojit.ts` sets
    zod's jitless flag before zod loads; every e2e test asserts zero
    violations.
  * **An inline card with no expander.** A card one pixel over the
    collapsed height had no "Show more", because `scrollHeight` rounding
    hid the overflow. Overflow is now measured on an unclamped inner
    wrapper.
  * **CallQueue slot race.** A call arriving between a finishing task and
    its waiter's resumption could take the slot and make 4 in flight. A
    finishing task now hands its slot to the waiter; the unit test fails
    on the old code.
  * **Formatter boundaries** ("1m 60s", "1000k", "1024 KiB"): the unit is
    now chosen after rounding.
  * **doctor created the data dir when only checking.** Resolving the
    trust store, sandbox spec and config paths created directories. They
    now use side-effect-free path planning (`paths.Planned`). An empty
    data dir that an earlier run had created on the development machine
    was removed.
  * **The daemon never closed its listener**: the socket file stayed after
    shutdown and the descriptor leaked in-process. The listener now closes
    before the server drains; `TestStatusAndShutdown` fails without the
    fix.
  * **The Windows pipe check misread the SACL.** A mandatory-label entry
    (`S:(ML;;NW;;;LW)`) was parsed as a DACL allow entry, which would have
    failed every labeled pipe. ACEs are now read one at a time
    (`TestPipeSDDL`).
  * **Refusal data was dropped.** `bridge.call` discarded `data` on
    `isError`, so a refused merge could not show its conflicting paths and
    the editor matched error text to detect a conflict. The data is now
    returned with `ok: false`; the dashboard conflict test and the
    editor's conflict test use it.
* Not executed locally:
  * The views in a live Antigravity host, because `agy -p` uses quota. The
    test host follows the ext-apps `AppBridge` contract.
  * Windows pipe DACLs at runtime; the SDDL logic is unit-tested on every
    OS, and the Windows build is compiled and vetted.

## Phase 5 — recovery, chaos, performance, CI and release

Final gate, run on the final code after the fixes from all three review passes:

* `go test -race -count=1 ./...`: 30 packages pass (Phase 4's 27 plus
  `client`, `test/chaos` and `test/perf`, which measures only with
  `AGYX_PERF=1`).
  gofmt is clean. `make cross` (six `CGO_ENABLED=0` builds with the
  release grammar subset, `go vet` for windows and linux) passes, as do
  the contract and security suites and the codeintel tests with the
  release tags. `agy plugin validate --strict dist/agy-x` passes. The
  views' typecheck, unit tests (18) and host-emulation suite (32)
  pass. Two builds of the views are byte-identical and embed no
  machine-specific path. No `agy-x daemon` process is left after the
  suites.
* Chaos suite (`test/chaos`, 7 tests, the real binary as the host runs
  it): four rounds of 3 consecutive runs (`-count=3`) pass, the last on
  the final code; it also passes inside the full race run.
  * SIGKILLed daemon: the next hook starts a new one and gets its answer,
    not the fallback.
  * Cold-start storm: 24 parallel hooks on an empty data dir all answer
    `force_ask` for a force push, and leave one daemon.
  * Malformed, empty, array and 33 MiB input: every event exits 0 with
    JSON. dev never answers allow; strict denies.
  * Damaged database: it is moved aside, the daemon serves strict
    without denying, an alert is raised, and doctor warns. The daemon test
    checks that the moved file is byte-identical.
  * SIGSTOPped daemon, final round: in the hook process (from
    `hook.log`) PreToolUse takes p50 136.1–137.3 ms and at most 138.1 ms,
    against a 145 ms bound on the median and, on the slowest call, the
    150 ms budget plus the slack's excess over 40 ms (150 ms here: the
    slack was at its floor). Wall time, process start included, is p50
    153–157 ms and at most 159 ms; its median is held to 150 ms plus three
    times the slowest bare process start (at least 40 ms; 190 ms here). Earlier
    rounds: in-process max 142.5 ms, wall max 165 ms. dev answers
    `force_ask` and strict denies with a fail-closed alert.
  * A `sleep 45` gate check outlives its SIGKILLed daemon. The Stop hook
    still answers, and the next daemon kills the group and raises an
    alert.
  * Read-only data dir: dev answers `force_ask` and strict denies; no
    daemon starts.
* Performance (`make perf`, `test/perf`). Release binary (stripped,
  grammar subset), 15,000-step (19.5 MiB) synthetic transcript, 60 turns
  of PreInvocation then 8 PreToolUse/PostToolUse pairs, 200 ms think time
  after PreInvocation. Percentiles are nearest rank. Six runs: three
  before the fail-open fixes (a path perf does not take), two with them,
  and one on the final code:
  * PreToolUse end to end within a turn (412 calls per run): p50
    7.34–7.72 ms, p99 11.18–14.27 ms. Budget: P99 < 15 ms.
  * Daemon side, PreToolUse (480 calls; writes include their pre-write
    capture): p50 0.22–0.23 ms, p99 1.86–2.24 ms, max 2.91–14.93 ms.
    PostToolUse p99 0.09–0.10 ms; PreInvocation p99 2.02–2.56 ms.
  * The first PreToolUse after the think time: p50 15.45–17.00 ms, p99
    17.74–19.98 ms. A bare `agy-x version` after the same idle gap takes
    p50 17.75–21.56 ms and p99 20.93–24.37 ms (hot: p50 6.03–6.36 ms).
    The excess is the OS's process start after idle, as Phase 2 found.
    agy-x's p50 overhead over a bare process start is under 1.5 ms in
    both regimes (bound 5 ms).
  * A mutating call right after PreInvocation waits for the turn's start
    checkpoint (about 7 git processes): p50 31.08–33.41 ms, max
    32.67–34.89 ms, within the 150 ms budget. A real model's response
    always separates the two, so in a session the wait does not happen.
  * Cold SessionStart over the 15,000-step history: 521–700 ms wall,
    205–216 ms in the daemon. Budget: 4 s.
  * Daemon resident size: high-water mark (`status.peakRssBytes`)
    52.0–53.2 MiB, maximum sampled 37.4–38.9 MiB. Budget: < 80 MB.
* CI and release:
  * `.github/workflows/ci.yml` has four jobs:
    * a Go job on ubuntu, macos and windows: verify, vet, test, release-tag
      codeintel, race, contract and security, chaos, stress, and perf with
      a per-OS wall bound;
    * a lint job: gofmt, cross builds and a static-link check;
    * a UI job on ubuntu and macos: frozen install, typecheck, build, a
      dist-sync check, unit tests and Playwright;
    * a release dry run: `goreleaser check`, an unsigned snapshot,
      checksum verification and the contents of every plugin archive. The
      extracted plugin's own binary must pass doctor's layout check.
  * `.github/workflows/release.yml` runs on a `v*` tag, in two jobs so
    third-party code never runs next to the credentials:
    * `verify` (read-only token) checks that the tag equals the version in
      `plugin.json` and that the views match their sources, then runs
      `go mod verify`, vet and the tests;
    * `release` (`needs: verify`; `contents: write`, `id-token: write`)
      runs only goreleaser v2.20.5, cosign v2.6.6 and syft v1.57.2, with no
      caches and no persisted git credentials. goreleaser builds, the
      checksum file is signed keyless with cosign, syft writes the SBOMs,
      and the job verifies the signature against its own workflow
      identity.
  * Every action in both workflows is pinned by commit SHA, with the
    version in a comment. Dependabot proposes updates for actions, Go
    modules and the views' npm packages.
  * All three workflow files, `dependabot.yml` and `.goreleaser.yaml`
    parse as YAML. Every workflow step has exactly one of
    `uses`/`run`, every matrix reference is declared, and the embedded
    Python compiles. The archive assertions pass on a tarball of
    `dist/agy-x` laid out as goreleaser lays it out. `doctor --json` on
    the staged plugin reports `plugin: ok`.
* Defects found while building and testing Phase 5, each fixed with a
  regression test:
  * **A killed daemon's children kept running.** On POSIX a process group
    outlives its parent, so a gate check survived its SIGKILLed daemon
    with no timeout. Groups are now recorded with start times in
    `<run>/children`, and the next daemon kills its predecessor's groups
    (`registry_unix_test.go`; chaos `TestNothingADeadDaemonStartedKeepsRunning`).
    A pid reused by another process is never killed.
  * **A damaged database stopped the daemon from starting.** It is now
    quarantined with its WAL, an alert is raised and a fresh database
    opens (`quarantine_test.go`, `TestDamagedDatabaseIsQuarantinedAtStart`,
    chaos).
  * **A killed daemon was not replaced for up to 1 s.** The spawn stamp
    deduplicated by age alone, so hooks fell back to the local policy. The
    throttle now checks whether the stamped process is alive and whether it
    came up (`TestSpawnReplacesAKilledDaemonAtOnce`, chaos
    `TestKilledDaemonIsReplaced`).
  * **A hung daemon stretched PreToolUse to 175 ms.** The fallback ran
    after the deadline. The daemon call now ends early enough to leave
    room for it (`TestCallDeadlineLeavesRoomForTheFallback`, chaos).
  * **Registry records lost the command.** The 512-byte cut kept only the
    head, which on macOS is the sandbox profile. Records now keep the head
    and the tail.
  * **The README misdescribed dev's fail-open** as "allow". dev evaluates
    the same policy in the hook process, so a managed `force_ask` still
    asks.
  * **Every hook process spent 2.3 ms looking up the account on macOS.**
    The endpoint's name included the account, and `user.Current()` goes
    through the directory service there. On POSIX the uid now names the
    account; Windows keeps the SID. In a 200-call trace the hook's wall
    p50 fell from 7.81 ms to 6.85 ms, against a 6.29 ms bare process
    start; within a turn, perf's p50 fell from 8.96–9.19 ms to the
    figures above. The value feeds only the Windows pipe name (unchanged:
    it still uses the SID) and the POSIX temp-dir socket path used when the
    data dir's path is too long for a Unix socket (changed); no release
    used the old name.
  * **A healthy database could read as damaged.** `PRAGMA
    integrity_check` includes FTS5's check of `memories_fts`, which reads
    the index structure the connection cached. A reader that cached it
    before the writer merged the index's segments reported the removed
    segments as corruption: integrity_check on a fresh connection said
    "ok", FTS5's own 'integrity-check' command passed, and the same
    reader's queries returned every memory. (The bundled SQLite's FTS5
    check reuses the cached structure; queries refresh it first.) doctor
    ran the check on the daemon's readers, so it could report a healthy
    database as damaged and advise moving it aside, which loses the
    memories. The check now runs on a connection opened for it, which also
    blocks no write while it scans the file
    (`TestIntegrityCheckIgnoresAReadersStaleIndex`, which fails without the
    fix), and `CheckHealth` runs it after repairing the memory index, so a
    rebuilt index is not reported as damaged. Found when
    `TestConcurrentStageGovernInject` failed about once in 15 runs without
    the race detector; with the final fix it passed 30 of 30. If a check
    fails after a rebuild, doctor still reports the rebuild. A reviewer pass
    (opus) confirmed the cause in the bundled SQLite source and proposed
    the separate connection and the order.
* Independent review. A separate reviewer pass (an opus code-review
  agent, not the author) read the Phase 5 changes. Every finding was
  fixed, with a regression test where the fix is in code:
  * **Sweep could kill a reused, leaderless group.** A group whose leader
    had exited was killed on its pgid alone. Now every member must be in
    the dead owner's session and have started no earlier than the
    recorded leader (`TestSweepKillsALeaderlessGroupOfADeadOwner`,
    `TestSweepLeavesAReusedLeaderlessGroupAlone`).
  * **Sweep trusted records from another boot, a zombie owner and a
    reused daemon pid.** Records now carry the boot id and the owner's
    session; a zombie counts as gone; the daemon is "self" only with the
    same pid and the same start time
    (`TestSweepDropsRecordsOfAnotherBootOrAnotherSelf`, `TestCompareStart`).
  * **Two hooks could pass the spawn check at once and start two
    daemons.** Clients now decide under an exclusive lock on
    `<run>/spawn.lock` (flock; `LockFileEx` on Windows), and a client that
    finds it held shares the spawn under way
    (`TestSpawnSharesASpawnUnderWay`).
  * **A clock set back froze respawns.** A stamp from the future is now
    ignored (`TestSpawnIgnoresAStampFromTheFuture`).
  * **A hook gave up on a daemon it had started before its deadline
    did.** The spawn window is now the time to the call deadline (at most
    2 s), and the last retry lands on the window's end
    (`TestCallUsesTheWholeSpawnWindow`).
  * **Damage found after the open stopped every start.** When loading
    profiles or starting the subsystems hits a corrupt database, the store
    is closed and quarantined, an alert is raised, and the next start
    creates a fresh database (`TestDatabaseDamagedPastItsSchemaIsQuarantined`,
    which fails without the fix). Loading profiles now checks
    `rows.Err()`.
  * **The memory budget was checked only by sampling.** The daemon now
    reports its high-water mark (`status.peakRssBytes`: Linux VmHWM,
    darwin `ru_maxrss`, Windows peak working set); perf asserts on it and
    `ctl status` prints it (`TestPeakRSSBytes`).
  * **Perf's percentiles were one rank low.** They are nearest rank now.
  * **The hung-daemon bound was a fixed number** that a slow machine
    could miss. It is now calibrated against a bare process start on the
    same machine.
  * **The orphan test failed where bubblewrap ends the check with the
    daemon.** It skips there, after the Stop hook has answered.
  * **The release job ran npm packages and test binaries next to the
    OIDC and write tokens.** Fixed by the two-job release above, the SHA
    pins, the pinned tool versions and the removal of caches and
    persisted credentials.
  * **The Windows CI job could time out.** Its limit is 60 minutes.
  * **The fail-open fallback could probe the sandbox past the budget**
    where no daemon had recorded the sandbox yet. It now waits for the
    probe only until 8 ms before the end of the budget; a probe still
    running then counts as no sandbox, so the local policy asks
    (`TestFallbackProbeStaysInsideTheBudget`).
* A second reviewer pass read the changes made after the first (the
  bounded probe, the uid, the chaos slack). Its findings, all fixed:
  * **The chaos bound no longer caught the regression it was written
    for.** At 150 ms plus a 40 ms minimum slack, the 175 ms of the old
    fallback-after-deadline defect would have passed. The degraded paths
    now log the time spent in the hook process. The chaos test requires a
    median of at most 145 ms and a slowest call within 150 ms; on a loaded
    machine the slowest call may exceed that by as much as the measured
    process-start slack exceeds its 40 ms floor. The wall-time bound stays
    as a coarse guard on the median. With the reserve removed, the test fails on a
    152 ms median while the wall-time maximum, 175 ms, is within the old
    bound. A first, stricter version (every call within 150 ms) failed
    once during the full race suite, with a 163 ms call on a saturated
    machine: the median was 135 ms. The wall bound first applied to the
    slowest call; under `go test ./...`, which runs every package at once,
    one starved exec took 205–298 ms while every in-process time stayed
    under 140 ms, so it now applies to the median. Under the same load the
    slowest hook also overran in process (157 and 188 ms, medians 135 ms),
    so that bound is enforced only with `AGYX_CHAOS_TIMING=1`, which
    `make chaos` and CI's chaos step set, as perf needs `AGYX_PERF=1`.
    On a saturated machine (a bare start of 162 ms) even the in-process
    median reached 158 ms, so without the variable the median bound also
    grows by the slack's excess over 40 ms. Every run checks both medians
    and two ceilings that load does not reach: 150 ms plus three times the
    slack in process, and the larger of 1 s and that in wall time.
    A second reviewer pass (opus) found no code defect; its corrections to
    the comments and its two ceilings are applied. The wall median cannot
    see a start-up cost that `agy-x version`, the slack's baseline, also
    pays (perf's overhead check shares that baseline); this predates the
    change and is left as it is.
  * **The probe test hung instead of failing** without the fix, and its
    bound (budget + 50 ms) admitted a large overrun. The fake probe now
    finishes after 2 s, and `TestCachedCapsWaitsOnlyUntilTheBudget` times
    the wait alone: 75 ms for an 80 ms deadline, within 20 ms.
  * **An abandoned bwrap or token probe left its temp dir behind,**
    because the hook exits before the probe's cleanup runs. The hook no
    longer starts a probe with less than 33 ms of the budget left, and
    once ready the daemon removes this account's probe dirs older than a
    minute, in the background
    (`TestSweepProbeDirsRemovesOnlyStaleProbeDirs`: stale dirs go; fresh
    ones, other names, files and links named like probe dirs, and link
    targets stay).
  * **A sentence about the endpoint name contradicted itself;** it is
    corrected above.
* A third reviewer pass read those fixes and ran the hook, sandbox,
  daemon and hung-daemon chaos tests (pass; vet clean for darwin, linux
  and windows). It found no code defect. It corrected three statements in
  these docs: the chaos max bound, the end of the probe wait (8 ms before
  the budget's end, not 5), and when the sweep runs. It also suggested
  three changes, all made: run the sweep after the daemon is ready (a
  large temp dir no longer delays start); describe the logged time as
  measured from `hook.Main`, after the runtime's 2–7 ms start; and loosen
  two unit-test timing bounds that a saturated runner could miss.
* Not executed locally:
  * goreleaser (`check`, the snapshot build) and actionlint: neither is
    installed, and neither was downloaded. CI's release-check job runs
    goreleaser.
  * cosign signing and verification, which need GitHub's OIDC token.
  * Linux and Windows runtime (sandboxes, pipe DACLs, Job Objects, the
    race detector on Windows): the CI matrix runs them. Everything is
    compiled and vetted for those targets here. (Since the first CI runs
    the Linux runtime also runs locally, in a container; see the CI
    section.)
  * `pnpm install --frozen-lockfile` offline: this machine's pnpm cache
    lacks registry metadata for one package, with or without this phase's
    lockfile change. CI installs with network access.
  * A live Antigravity session, because `agy -p` uses quota.

## CI — the first runs on GitHub Actions

The first push to GitHub ran the CI matrix for the first time: Linux,
Windows and macOS go jobs, two UI jobs, the format and cross-build job and
the release dry run. Everything but format failed. The fixes were iterated
on a temporary branch with manually started runs; main took them only when
every job passed.

* Product bugs the runs found:
  * **Linux: bwrap could not hide or bind a path behind an absolute
    symlink** (`/var/run` → `/run`): it creates mount targets before the
    pivot, so `/var/run/docker.sock` failed every sandboxed command on the
    runner. Mount targets are now resolved, and hidden paths are deduped by
    resolved target (`TestBwrapMountsResolvedTargets`).
  * **Linux and Windows: a worktree's missing `config.worktree` could be
    created by the sandboxed process,** because bind mounts and ACEs only
    protect paths that exist. The sandbox now creates it empty, as it does
    the `.agy-x` dir, before the read-only binds or ACEs are applied.
  * **Windows: the daemon spawn failed inside a job that forbids
    breakaway** (the Actions runner, some launchers). `CREATE_BREAKAWAY_
    FROM_JOB` fails there with access denied; the start is retried without
    it.
  * **Windows: the sandbox does not stop deletes, so it is off.** Once the
    token could be created, a real escape test ran under it on the runner:
    creating, writing and re-ACLing files outside the writable roots were
    blocked, but `del` and `rd /s` there succeeded, and inside the
    workspace a command could delete a protected hook and rename `.git`
    (then build a new one with a hook that runs outside the sandbox). The
    restricting SIDs of a WRITE_RESTRICTED token are not consulted for
    DELETE. The probe now also tries a delete outside the granted
    directory and reports the sandbox unavailable when it succeeds, as it
    does on the runners: on Windows `dev` asks before each command,
    `strict` denies, and the gate reports that it could not run its
    checks. `TestWindowsSandboxEscapes` is the acceptance test for a
    replacement (low integrity labels or an AppContainer, say).
    * The token also gained Everyone as a restricting SID, as Windows'
      own write-restricted services have: without it Windows
      PowerShell's .NET runtime does not start (`0x80070005`, with and
      without `LUA_TOKEN`; `TestWindowsPowerShellStartsInSandbox` logs
      each variant).
    * The probe itself tested the temp dir's ACL rather than the token
      once a sandboxed command had granted the temp dir, a writable root,
      to the capability SID: its directory now has a protected DACL.
  * **Windows: `CreateRestrictedToken` refused the sandbox's capability
    SID** with `ERROR_INVALID_PARAMETER`: it had the shape of an
    AppContainer capability SID (`S-1-15-3-…`), which a restricted token
    cannot carry. It is now a synthetic `S-1-5-21-…` SID derived from a
    hash, and the error names the SIDs (`TestWindowsSandboxToken`).
  * **Windows: paths.** Drive-relative and rooted paths in policy subjects,
    `file:///c%3A/x` and `file://host/share` URIs from hosts, trailing dots
    and spaces in rule-bridge imports (Win32 drops them), and gate anchors
    printed with `\` all resolved wrongly. Each now has a test.
  * **Windows: PowerShell lines.** Managed path rules now also see the
    operands of the restrict-only POSIX reading of a PowerShell or cmd
    line; a restrict-only command that repeats a real one is left to the
    real one, so a specific allow rule still wins.
  * **Windows: doctor could not read the pipe's DACL:**
    `GetNamedSecurityInfo` with `SE_KERNEL_OBJECT` does not open pipes. It
    now opens the pipe anonymously with `READ_CONTROL`. It also compared
    trustees as text, so the runner's built-in Administrator (SDDL alias
    `LA`) failed the check; aliases are resolved to SIDs now.
  * **Gate: `npx` installed tools it did not have.** The default `tsc` and
    `eslint` checks run `npx --no-install --offline`, and a missing tool
    is reported as missing (`ENOTCACHED`, `npx canceled`).
  * **Release: the plugin archive lacked `rules/`, `agents/` and
    `assets/`.** goreleaser's `dir/**/*` does not match files directly in
    `dir`; the globs name both levels, and the release check compares the
    archive with `git ls-files`.
* Test fixes (the product was right):
  * goldens and paths that assumed macOS (`/private/var`, `/` separators,
    `bash` as `sh`); the Windows policy explanation has its own golden,
    because Windows also reads the line as PowerShell;
  * a race in the no-new-privs peer test: no_new_privs is per thread, so
    the child now sets it and then execs;
  * read-order races in the peak-RSS test and timing bounds that assumed
    an idle machine: the strict bounds now run only with
    `AGYX_CHAOS_TIMING=1`, `AGYX_PERF=1` or `AGYX_UI_TIMING=1`, and other
    runs get load-scaled bounds;
  * the UI persistence waits, which matched an earlier identical write
    (the dashboard selecting its tab at boot) and let the test end before
    the debounced final write; they now wait for the latest write for the
    key;
  * the client spawn-window test, whose long temp dir moved the socket to
    a directory only `ResolveIn` creates.
* A reviewer pass of the fixes found, and these were fixed:
  * **A failing check could be reported as skipped.** The `npx` pattern
    was matched anywhere in a check's output, so a tsc diagnostic quoting
    `npm error code ENOTCACHED` made tsc "not installed". Separately, any
    output containing `CommandNotFoundException` skipped any check (an
    older rule). npm's lines must now start with `npm`, and PowerShell's
    error must name the program the check runs (its message, in the 5.1
    and 7 wordings, or 5.1's category line).
  * **A swapped path could become writable under bwrap.** Read-write
    binds followed symlinks after resolution was added; a writable root or
    pin that resolves elsewhere is now not bound at all. A hidden path
    inside a hidden directory is left to that directory's tmpfs (bwrap
    could not create its mount target there).
  * Policy and the tools read `file://C:/x` and `file://host/share` URIs
    differently on Windows. On Windows both now use one implementation
    (`internal/fileuri`), which also reads the device namespaces
    (`file://./C:/x`, `file://%3F/C:/x`) as the plain paths. Elsewhere
    policy still reads a URI that names a host or a drive as an absolute
    path, the more restrictive reading.
  * Two robustness fixes in the policy engine: an argument evaluation
    order the Go spec leaves open, and a match key that two commands could
    share.
* A second reviewer pass found, and these were fixed:
  * **The new match key still collided** (a view's word count ran into
    the first word's length), and the collision was reproduced: a nested
    restrict-only command shaped to match a real one made a user deny
    rule's command come out allowed. Counts are terminated now, and a
    test checks that the reproduced pair of commands gets different keys.
  * **Exit status 127 skipped a check whatever program was missing,** so
    a check script that called a missing helper was skipped (older
    rule). A shell message naming another program is now a failure.
  * Linked worktrees' shared `objects`, `refs` and `logs` are writable
    roots only when they are real directories: a link put in their place
    from the main checkout would otherwise make its target writable.
  * The hook's degraded paths wrote hook.log and the alert file before
    printing the answer; they now write after it.
* A third reviewer pass found, and these were fixed:
  * **A worktree's own git dir could still be redirected.** It was read
    from the worktree's `.git` file and resolved through links, so a
    sandboxed command in the main checkout could replace
    `.git/worktrees/<name>` with a link to the home directory (or rewrite
    its `commondir`), and the worktree's next command got that as a
    writable root (reproduced). The git dir is now accepted only when it
    is a real directory (no link at its last component) in a directory
    named `worktrees` and its own `gitdir` file points back at the
    worktree; the common dir only when it is the git dir's grandparent
    and a real git dir (`HEAD`, `objects`); the shared directories only
    when they are real directories there; and every git root's `hooks`
    and `config` are read-only. A fifth reviewer pass showed why the
    back-pointer alone was not enough: the main checkout can write its own
    `.git`, so it could forge a `gitdir` file there and link
    `.git/worktrees/<name>` to `..`, and the worktree's next command could
    write the main `.git/hooks` (confirmed under Seatbelt; now refused).
    That pass also found that a worktree of a bare repository could not
    commit from the sandbox (no `logs` yet); the directory is now made
    first. A first version anchored everything
    at the workspace's `.git` instead; a fourth reviewer pass showed that
    it gave no roots for workspaces that are themselves linked
    worktrees, use `--separate-git-dir`, or are spelled in another letter
    case, and that with no roots the worktree's `.git` file lost its
    read-only protection (a sandboxed command could point it at a config
    whose `core.fsmonitor` the user's next git command runs). The `.git`
    file is now read-only for every worktree command, and all of those
    layouts, relative paths included, were checked with real `git
    worktree add`. Still open: the checks run when the spec is made, and
    bubblewrap and Landlock follow links when the command starts, so a
    main-checkout command racing a worktree command could swap a link in
    between (the same window as for the other writable roots).
  * Exit status 127 with no shell message, or with BusyBox's wording
    for another program, still skipped a check. A check is now skipped
    only when the shell names the check's own program as not found
    (bash and zsh's "No such file or directory" for a path-qualified
    program included, with exit 127).
  * The tests that follow `Probe()` would pass with a broken Linux or
    macOS probe, by taking their "unavailable" branches. CI now requires
    the sandbox there (`AGYX_REQUIRE_SANDBOX=1`, `TestProbeRequired`),
    prints what the probe finds on each runner, and installs bubblewrap
    on Ubuntu, so the Linux go job runs the bubblewrap sandbox.
  * The hook's fail-open path read a sandbox capabilities file from any
    build, so after an upgrade an older daemon's result could make it
    wrap a command for a sandbox this build refuses. The file now names
    the build that wrote it (development builds without version stamps
    share one name).
  * Smaller: `file:////./C:/x` (device namespace after an empty host)
    was not read as `C:/x`; doctor said `dev` runs commands unsandboxed
    (it asks first) and gave a Windows hint that cannot work; a panic in
    the hook would have dropped the log lines queued before it.
* The race detector on Windows (the run after the fail-closed change was
  the first to reach it) found two bugs: closing a process group's job
  handle raced with terminating it (the handle could already name another
  object), and reading the token's integrity level used SID accessors
  that return pointers into Go memory from a syscall, which `checkptr`
  rejects. The handles are now guarded, and the level is read from the
  SID's string form.
* The next run (the first to reach the performance step on Windows) found
  three more bugs and one runner-bound issue:
  * **Inline card overshoot:** when a tool result overflowed the
    collapsed card, `ui/inline/App.tsx` rendered unclamped until
    `ResizeObserver` flipped `overflows`, letting `autoSize` report the
    unclamped height (354 px) before shrinking back to 150 px. The
    collapsed body is now always capped at `COLLAPSED_PX - PADDING_PX`
    and re-measured synchronously in `useLayoutEffect` when the result
    arrives (`inline.spec.ts` asserts no collapsed `size` event exceeds
    150 px).
  * **Double turn-checkpoint wait on writes:** `onPreToolUse` waited up
    to `preToolCheckpointWait` (90 ms) inside `capturePreWrite` and then
    waited a second time in `onPreToolUse` (up to 180 ms, exceeding the
    150 ms `PreToolUse` budget). It now waits at most once
    (`TestPreToolUseWriteWaitsForTurnCheckpointAtMostOnce`).
  * **Windows hook and pre-write capture overhead:** `currentUser` on
    Windows called `os/user.Current` (LSA RPCs) on every hook process and
    every config-cache revalidation; `hook.Run` resolved `WorkspaceRoot`
    and ran `MkdirAll` on the happy path; and `CaptureFiles` wrote a new
    capture journal file and called `os.Chtimes` on every pre-write even
    when the blob was already in the latest checkpoint's git tree.
    Windows now reads the process token's SID directly (cached per
    process), `hook.Run` uses a planned layout and resolves the workspace
    lazily on failure, `freshenOrMissing` skips `Chtimes` within 1 min,
    and `Shadow` caches the latest checkpoint's metadata and tree blob
    OIDs (`CaptureFilesForCheckpoint`,
    `TestCaptureFilesForCheckpointSkipsJournalForTreeBlobs`).
  * `test/perf`'s `daemonLatencies` now skips the same `warm = 10`
    `PreToolUse` calls excluded from the end-to-end slice, and the shared
    macOS runner's `AGYX_PERF_P99_MS` guard was raised from 45 ms to
    75 ms (bare `agy-x version` p99 reached 70 ms and `PostToolUse`
    53 ms on loaded macOS runners; daemon-side p99 < 15 ms, p50 overhead
    < 5 ms and RSS < 80 MiB stay unchanged).
* A sixth reviewer pass (over `12ba1e2` and the run-6 fixes) found, and
  these were fixed:
  * **Unix fallback socket directory check:** switching `hook.Run` to
    `client.NewPlanned()` skipped `ensurePrivateDir` on `/tmp` fallback
    socket directories when dialing an existing socket; `VerifyEndpointDir`
    now checks any existing fallback directory before dialing.
  * **Cross-process and concurrent-prune safety of the shadow tree cache:**
    `Prune` now clears the in-memory cache and rotates an on-disk
    `prune-gen` marker *before* `anchorCaptures`, `treeCache` validates
    against `prune-gen` on lookup, `listTreeBlobs` streams `git ls-tree`
    to bound memory, and `onPreToolUse` re-captures via `CaptureFiles` if
    the checkpoint or `prune-gen` changed before attaching.
  * **Quality gate POSIX shell regexes:** `notFoundBashRE`, `notFoundZshRE`
    and `notFoundDashRE` now require exit code 127 so a failing check
    printing `sh: <prog>: not found` with exit 1 cannot be misclassified as
    skipped.
  * Smaller: `SpecFor` no longer calls `worktreeGitRoots` (or creates
    `common/logs` on a bare repo) for `readonly` profiles; `fileuri.Path`
    leaves non-drive `file:////./...` POSIX paths intact.
* Run 7 passed 6 of 7 jobs (including `ui (macos-latest)` and `go
  (macos-latest)` Performance), isolating the last Windows performance
  bottleneck to `replace_file_content` (`20.65 ms` p50 / `27.20 ms` p99 on
  the daemon side): `pathCtx.resolveFull` bypassed `rcache` on Windows, so
  `denyCands()` ran ~65 unmemoized `filepath.EvalSymlinks` + `walkResolve`
  walks (~650+ syscalls) per write check; `protectedDirs()` also called
  `paths.PluginRoot()` (`os.Executable` + `EvalSymlinks`) and `onPreToolUse`
  revalidated config twice (once directly and once via `profiles.resolve`).
  `pathCtx.resolvePrefix` now memoizes prefixes on Windows too via a
  single-call `GetFinalPathNameByHandleW` lookup for uncached existing
  trees (warming every canonical prefix at once) plus a
  `GetFileAttributesEx` fast-negative + `FindFirstFile` component walk
  (`lstatComponent`, handling 8.3 short names including above `MAX_PATH`
  via `\\?\`, NTFS case, symlinks, directory junctions, trailing
  dots/spaces, Alternate Data Streams, dot/space-only components and DOS
  wildcards), `paths.PluginRoot` caches its executable fallback,
  `profiles.resolveWith` reuses the loaded config, `config.fresh`
  deduplicates `os.Stat` within each check, and `ipc.newCodec` uses 8 KiB
  buffers instead of 64 KiB per connection.
* Inline view timing: on the runners, the host's handshake (Chromium
  `postMessage` delivery) is 23–30 ms of the 25–31 ms to the first size
  (stretching to ~195 ms on capacity-constrained macOS VMs); the view's own
  share is 0.4–2 ms. Locally the handshake is 14–21 ms of 15–22. The test
  now checks the view's own share (≤ 10 ms) everywhere, a 500 ms sanity
  ceiling without `AGYX_UI_TIMING=1`, and the 20 ms total with
  `AGYX_UI_TIMING=1`. Similarly, `TestHungDaemonCannotStretchPreToolUse`
  enforces p50 ≤ 145 ms, p90 ≤ 150 ms + excess (9 of 10 calls), and the
  per-call ceiling (`150 ms + 3×slack`) so a single macOS hypervisor pause
  does not flake when the hook median is ~137 ms.
* Linux runtime, also checked locally before each push, in a
  `golang:1.26-bookworm` container (arm64) with bubblewrap 0.8.0, as a
  non-root user, with the repo mounted read-only and the network off: vet,
  `go test ./...`, the codeintel release tags, the race detector (the
  no-new-privs test 30 of 30 runs), contract and security, chaos with
  `AGYX_CHAOS_TIMING=1` (p50 134 ms), stress, and perf (p99 7.5 ms).
