# Phase 5 contracts — recovery, chaos, performance, CI and release

Ground rules as in `phase1.md`. Phase 5 adds no feature. It makes the
reliability promises in ARCHITECTURE §3 hold when things break, measures the
performance budgets reproducibly, and builds, checks and signs the release
the same way on every change.

## Recovery mechanisms

### Child registry (`internal/proc/registry.go`)

On POSIX a process group outlives its parent. A daemon that is SIGKILLed,
or crashes, while a gate check or a language server runs would leave that
tree running with nobody to enforce its timeout. On Windows the Job Object
is created with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, so the tree dies with
its owner and the registry is a no-op.

```go
package proc

type Record struct {
    PGID       int    `json:"pgid"`
    Start      string `json:"start"`               // the leader's start time
    Cmd        string `json:"cmd"`                 // ≤ 512 bytes: head 120 + " … " + tail 380
    At         int64  `json:"at"`                  // unix ms
    Owner      int    `json:"owner"`               // the daemon's pid
    OwnerStart string `json:"owner_start"`         // the daemon's start time
    OwnerSid   int    `json:"owner_sid,omitempty"` // the daemon's session: its groups stay in it
    Boot       string `json:"boot,omitempty"`      // Linux boot_id, darwin kern.bootsessionuuid
}

func SetRegistry(dir string) error   // record every Start in dir (0700); "" turns it off
func ClearRegistry(dir string)       // off, if dir is still the registry
func Sweep(dir string) ([]Record, error)
```

* `Start` writes `<dir>/<pgid>.json` (temp file + rename) right after the
  group starts. `Kill` and `Close` remove it.
* Start time is Linux `/proc/<pid>/stat` field 22, or darwin
  `sysctl kern.proc.pid` `p_starttime`. Other systems report an error, and
  then a record is never trusted.
* A zombie (exited, not yet reaped) counts as dead everywhere: in `Alive`,
  for the owner and for the leader. Linux reads the stat state Z or X,
  darwin reads `p_stat == SZOMB`.
* `Sweep` runs at daemon start while the new daemon holds the
  single-instance lock (`<data>/run/children`). It kills a recorded group
  only when all of these hold:
  * the record is from this boot;
  * its owner is gone: not this process (same pid *and* start time), and
    not a live process with the owner's start time;
  * the group still exists;
  * it is provably the recorded group, in one of two ways:
    * the leader is alive with the recorded start time; or
    * the leader is gone, and every member is in the owner's session and
      started no earlier than the leader. Linux scans `/proc`; darwin uses
      `sysctl kern.proc.pgrp` and `getsid`.
* Once all of a group's members are gone, its id is free for reuse. A
  reused group, such as a double-forking daemon's `setsid`, is in a session
  of its own, so it fails the member check. A live leader with another
  start time is a reused pid. In either case the record is deleted and the
  group is left alone, as is anything that cannot be verified.
* The daemon logs each killed group and raises the alert "killed N process
  group(s) left running by a daemon that did not shut down cleanly: …".

### Damaged database (`internal/store/quarantine.go`)

```go
func IsCorrupt(err error) bool                       // SQLITE_CORRUPT (11) / SQLITE_NOTADB (26), primary code
func CheckHeader(path string) error                  // "SQLite format 3\x00"; missing or empty is fine
func Quarantine(path string, now time.Time) (string, error)
func Quarantined(path string) []string               // <db>.corrupt-<unix ms>, newest last
const QuarantineSuffix = ".corrupt-"
```

* When the daemon's `store.Open` fails with `IsCorrupt`, it moves the
  database, its `-wal` and its `-shm` aside to `.corrupt-<ms>`. It then
  raises an alert naming the moved file and opens a fresh, empty database.
  Nothing is deleted.
* Damage past the schema passes the open and surfaces on the first read,
  for example when the profiles are loaded or a subsystem starts. In that
  case the daemon closes the store, moves the file aside, raises the alert
  and fails this start. The next start, which the next hook makes at once,
  gets an empty database instead of failing the same way forever.
* `doctor`'s store check reads the header offline when no daemon answers
  (Fail, with the hint that starting the daemon moves the file aside). It
  warns while quarantined copies exist.

### Spawn throttle (`internal/client/client.go`)

`Client.Call` spawns a detached daemon once, when the endpoint is
unavailable. It then retries until the spawn window ends: the backoff runs
from 1 ms up to at most 8 ms, the last wait is cut to land on the window's
end, and a final attempt is made there, 2 ms before the caller's deadline.
A hook's window is the time its call deadline leaves, capped at 2 s, so a
spawned daemon's answer is preferred over the fallback for as long as the
budget allows. The fallback lacks pre-write capture, escalation memory and
the audit trail.

Clients decide one at a time, under an exclusive lock on `<run>/spawn.lock`
(flock or LockFileEx). A client that finds the lock taken shares the spawn
under way. `<run>/spawn.stamp` names the process of the last spawn: the
spawning client while it starts the daemon, then the daemon itself. A stamp
older than `spawnDedupe` (1 s) is ignored, and so is one from the future,
written before the clock stepped back. A younger one decides as follows:

| Stamped process | Decision |
|---|---|
| alive | share it: a daemon is starting (the daemon lock dedupes the rest) |
| dead, and `daemon.pid` names it (it came up, then was killed or crashed) | respawn at once |
| dead before it came up (start-up crash, lock loser) | respawn only once the stamp is `minRespawn` (100 ms) old |
| unreadable | respawn only once the stamp is `minRespawn` old |

Each hook process spawns at most once, so even a daemon that crashes at
start cannot cause a fork storm. The chaos suite starts 24 hooks at once on
a cold data dir and checks that exactly one daemon is left.

### PreToolUse fallback reserve (`internal/hook/hook.go`)

```go
const outputMargin = 3 * time.Millisecond
const fallbackReserve = 15 * time.Millisecond
// daemon call deadline = start + budget − outputMargin − (PreToolUse: min(fallbackReserve, budget/4))
```

A hung daemon accepts the connection but never answers. The hook gives up
early enough for the fail matrix to finish inside the budget. dev evaluates
the local policy (managed `force_ask` stays); strict, readonly and ci deny
and raise an alert.

The local policy reads the sandbox capabilities the daemon recorded in
`<state>/sandbox-caps.json`. Where no daemon has recorded them yet, the hook
probes the sandbox itself, but waits for the probe only until 8 ms before
the end of the budget (`outputMargin`, 3 ms, plus `localEvalReserve`,
5 ms), and does not start one that would get less than 25 ms
(`minProbeWait`) of waiting, that is with less than 33 ms of the budget
left. A probe that has not finished by then counts as no sandbox, so the
local policy asks instead of allowing the command. A bwrap or token probe
abandoned this way cannot remove its temp dir. Once ready, the daemon
removes this account's probe dirs older than a minute, in the background
(`sandbox.SweepProbeDirs`).

The degraded paths log the time since `hook.Main` began (`(… in process)`
in `hook.log`; the Go runtime's own start, 2–7 ms, precedes it), the
quantity the budget limits; the chaos suite asserts on it.

### Turn checkpoint ordering (`internal/daemon/hooks.go`)

PreInvocation, SessionStart and Stop start the Shadow Git turn checkpoint
in the background. A PreToolUse that may change the workspace (any class
but read) waits for it, bounded by `preToolCheckpointWait` (90 ms), so the
start-of-turn snapshot precedes the change. The host calls the model
between PreInvocation and the first tool call, so in practice the
checkpoint has finished and nothing waits. `test/perf` measures the worst
case separately.

## Test suites

| Suite | Path | What it proves |
|---|---|---|
| chaos | `test/chaos` | Through the real binary, as the host runs it, every hook exits 0 with a JSON object. The tests break the daemon on purpose and check that: a SIGKILLed daemon is replaced by the next hook (the daemon's answer, not the fallback); a cold-start storm of 24 hooks ends with one daemon; malformed input is answered (dev: `{}`; strict: deny); a damaged database is quarantined and the daemon starts; a SIGSTOPped daemon cannot stretch PreToolUse: in the hook process (from `hook.log`) the median stays at or below 145 ms and the slowest call within 150 ms (on a loaded machine, plus the measured slack's excess over 40 ms), both enforced with `AGYX_CHAOS_TIMING=1`, which `make chaos` and CI's chaos step set; without it (`go test ./...`) the median bound also grows by that excess, and every run caps the slowest call at 150 ms plus three times the slack in process and at the larger of 1 s and that in wall time, and the median wall time within 150 ms plus three times the slowest bare process start (at least 40 ms), in dev (`force_ask`) or strict (deny, alert); a gate check left running by a killed daemon is killed by the next daemon (alert; skipped where the sandbox already ends the check with the daemon); an unwritable data dir still gets answers. |
| perf | `test/perf` (`AGYX_PERF=1`, `make perf`); percentiles are nearest rank | Release binary (stripped, grammar subset), 15,000-step synthetic transcript, 60 turns of PreInvocation, then 8 PreToolUse/PostToolUse each, with a 200 ms think time after PreInvocation. Asserts: daemon-side PreToolUse p99 < 15 ms; end-to-end p99 within a turn < 15 ms (`AGYX_PERF_P99_MS` raises it on shared runners); agy-x's p50 overhead over a bare process start < 5 ms, both hot and after the think time; a mutating call right after PreInvocation < 150 ms; the daemon's resident high-water mark (`status.peakRssBytes`: Linux VmHWM, darwin `ru_maxrss`, Windows peak working set) < 80 MiB. |
| stress | `-run Stress ./internal/worktree/...` | concurrent worktree create/verify/merge/cleanup under the race detector |
| contract | `test/contract` | golden hook output and MCP surface |
| security | `test/security` and the policy, patcher and sandbox packages | policy bypasses, boundary escapes, config trust, self-tamper |
| host emulation | `ui/tests/e2e` | the four views in a sandboxed iframe under the production CSP, against the real server |

## CI (`.github/workflows/ci.yml`)

| Job | Runners | Steps |
|---|---|---|
| go | ubuntu, macos, windows | `go mod verify`, vet, `go test ./...`, codeintel with the release tags, race (Windows only when the image has gcc, otherwise an annotated skip), contract and security, chaos, stress, perf with a per-OS wall bound (30, 45 or 90 ms) |
| lint | ubuntu | gofmt over tracked files, `make cross` (six builds and per-OS vet), static-linking check, `agy-x version` |
| ui | ubuntu, macos | pnpm frozen install, typecheck, build, `internal/uiassets/dist` unchanged by the build, unit tests, Playwright chromium e2e (traces kept on failure) |
| release-check | ubuntu | `goreleaser check`, snapshot release (no signing, no publishing), checksums verify, the plugin archives hold the manifest, hooks, MCP config, `bin/agy-x` (`.exe` on Windows), rules, agents, skills and assets, and the extracted plugin's own binary passes doctor's layout check |

Every job checks out with `core.autocrlf false`, and `.gitattributes` keeps
LF, so the golden files and the embedded views compare byte for byte.
Dependabot updates the actions, the Go modules and the UI packages weekly.

## Release (`.github/workflows/release.yml`, `.goreleaser.yaml`)

* Two jobs, so third-party code never runs next to the credentials:
  * `verify` holds a read-only token. It checks that the `v*` tag equals
    `.antigravity-plugin/plugin.json`'s version and that the embedded views
    match a fresh build of `ui/` (the npm toolchain runs here), then runs
    `go mod verify`, vet and the tests.
  * `release` holds `id-token: write` and `contents: write`, and `needs:
    verify`. It runs only goreleaser v2.20.5, cosign v2.6.6 and syft
    v1.57.2, with no caches and without persisted git credentials.
* Every action in both workflows is pinned by commit SHA (version in a
  comment); Dependabot proposes the updates.
* goreleaser builds `CGO_ENABLED=0 -trimpath -s -w` with the grammar
  subset for darwin, linux and windows on amd64 and arm64, with
  reproducible timestamps (`mod_timestamp` = commit time). It produces two
  archive sets:
  * `agy-x_<v>_<os>_<arch>`: the bare binary;
  * `agy-x-plugin_<v>_<os>_<arch>`: the plugin directory `agy-x/`.
* `agy-x_<v>_checksums.txt` (SHA-256) is signed keyless with cosign. The
  workflow's OIDC identity goes into the `.pem` certificate, and the
  signature into `.sig`. Each archive has an SPDX SBOM from syft.
* The workflow verifies the signature against its own identity
  (`…/release.yml@refs/tags/<tag>`, issuer
  `https://token.actions.githubusercontent.com`) and re-checks the
  checksums. The release is a draft until a maintainer publishes it.

Verify a downloaded release:

```sh
cosign verify-blob \
  --certificate agy-x_<v>_checksums.txt.pem --signature agy-x_<v>_checksums.txt.sig \
  --certificate-identity https://github.com/amemiya02/agy-x/.github/workflows/release.yml@refs/tags/v<v> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  agy-x_<v>_checksums.txt
sha256sum -c agy-x_<v>_checksums.txt --ignore-missing
```
