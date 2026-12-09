// Worktrees board: columns by status (app_worktrees) and, for the selected
// worktree, its record, the board actions (app_worktree_action: verify,
// preflight, merge, cleanup, refresh) with their results, and its paged diff
// (app_diff_page {source:"worktree"}), loaded only while the diff is open.
import { useEffect, useState } from "react";
import { Skeleton, useBridge, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { clampText, fmtBytes, plural, shortId } from "@shared/format";
import {
  Badge,
  Button,
  ConfirmButton,
  DiffView,
  Empty,
  ErrorBox,
  Expander,
  KV,
  Meter,
  Mono,
  Notice,
  Section,
  Select,
  type Tone,
} from "@shared/ui";
import {
  AgoIso,
  Checkbox,
  CursorPager,
  FIRST_PAGE,
  GateChecks,
  checkTone,
  currentCursor,
  fmtNs,
  useDash,
  useRefresh,
  useTabCount,
  type CursorStack,
} from "../lib";
import type {
  DiffPage,
  GateResult,
  Preflight,
  MergeResult,
  Worktree,
  WorktreeCleanupData,
  WorktreeMergeData,
  WorktreePreflightData,
  WorktreeRefreshData,
  WorktreesData,
  WorktreeVerifyData,
} from "../types";

/** Columns always shown, in board order; other statuses get a column only
 * while a worktree has them. */
const PRIMARY = ["active", "verified", "conflict", "merged"];
const ORDER = [...PRIMARY, "missing", "abandoned"];

const STATUS_HINT: Record<string, string> = {
  active: "In progress",
  verified: "Last verify passed",
  conflict: "Merge would conflict",
  merged: "Merged into its base",
  missing: "Directory is gone",
  abandoned: "Abandoned",
};

/** Statuses that hold one of the maxActive slots. */
const SLOT_STATUSES = ["active", "verified", "conflict"];

const DIFF_PAGE_LINES = 400;

type Strategy = "merge" | "squash";

interface WtView {
  selected: string | null;
  diffOpen: boolean;
  /** diff page position of the selected worktree */
  diff: { name: string; cursors: CursorStack };
  strategy: Strategy;
}

const INITIAL_VIEW: WtView = { selected: null, diffOpen: false, diff: { name: "", cursors: FIRST_PAGE }, strategy: "merge" };

export function wtTone(s: string | undefined): Tone {
  switch (s) {
    case "active":
      return "info";
    case "verified":
    case "merged":
      return "ok";
    case "conflict":
      return "danger";
    case "missing":
      return "warn";
    default:
      return "neutral";
  }
}

interface BoardNotice {
  tone: Tone;
  text: string;
  cleanup?: WorktreeCleanupData;
}

export function WorktreesTab() {
  const bridge = useBridge();
  const { wsKey } = useDash();
  const list = useTool<WorktreesData>("app_worktrees", {});
  const [view, setView, restored] = usePersistent<WtView>(bridge, `wt:view:${wsKey}`, INITIAL_VIEW);
  // Records refreshed one by one (refresh action) until the list reloads.
  const [patched, setPatched] = useState<Record<string, Worktree>>({});
  const [notice, setNotice] = useState<BoardNotice | null>(null);
  useEffect(() => setPatched({}), [list.data]);

  const rows = (list.data?.worktrees ?? []).map((w) => patched[w.Name] ?? w);
  useRefresh(() => list.reload());
  useTabCount("worktrees", list.data ? rows.length : undefined);

  const selected = rows.find((w) => w.Name === view.selected) ?? (restored ? rows[0] : undefined);
  const select = (name: string) =>
    setView((v) => (v.selected === name ? v : { ...v, selected: name, diff: { name, cursors: FIRST_PAGE } }));

  const statuses = [...ORDER.filter((s) => PRIMARY.includes(s) || rows.some((w) => w.Status === s))];
  for (const w of rows) if (!statuses.includes(w.Status)) statuses.push(w.Status);
  const maxActive = list.data?.maxActive ?? 0;
  const slots = rows.filter((w) => SLOT_STATUSES.includes(w.Status)).length;

  return (
    <div className="x-col">
      <ErrorBox error={list.error} onRetry={list.reload} />
      {notice ? (
        <Notice tone={notice.tone}>
          <div className="x-row">
            <span className="x-grow">{notice.text}</span>
            <Button kind="ghost" onClick={() => setNotice(null)}>
              Dismiss
            </Button>
          </div>
          {notice.cleanup ? <CleanupDetails data={notice.cleanup} /> : null}
        </Notice>
      ) : null}
      {list.data === undefined ? (
        list.loading ? <Skeleton lines={4} /> : null
      ) : rows.length === 0 ? (
        <Empty testId="worktrees">
          No agy-x worktrees in this workspace. A conversation creates one with x_worktree_create; it then shows up here by status.
        </Empty>
      ) : (
        <>
          <div className="x-row dash-slots">
            <span className="x-muted x-small x-num">
              {slots} of {maxActive > 0 ? maxActive : "∞"} active slots in use
            </span>
            {maxActive > 0 ? (
              <div className="dash-slot-meter">
                <Meter value={slots} max={maxActive} tone={slots >= maxActive ? "warn" : "info"} label="Active worktree slots" />
              </div>
            ) : null}
            <span className="x-faint x-small">active, verified and conflict worktrees count toward worktree.max_active</span>
          </div>
          <div className="dash-board" data-testid="board-worktrees" aria-label="Worktrees by status">
            {statuses.map((s) => {
              const col = rows.filter((w) => w.Status === s);
              return (
                <section key={s} className="dash-col" aria-label={`${s} worktrees`} data-testid={`column-${s}`}>
                  <header className="dash-col-head">
                    <Badge tone={wtTone(s)}>{s}</Badge>
                    <span className="x-muted x-small x-num">{col.length}</span>
                    <span className="x-faint x-small x-ellipsis">{STATUS_HINT[s] ?? ""}</span>
                  </header>
                  {col.length === 0 ? <div className="dash-col-empty x-faint x-small">None</div> : null}
                  {col.map((w) => (
                    <WorktreeCard key={w.Name} w={w} selected={selected?.Name === w.Name} onSelect={() => select(w.Name)} />
                  ))}
                </section>
              );
            })}
          </div>
        </>
      )}
      {selected ? (
        <WorktreeDetail
          key={selected.Name}
          w={selected}
          view={view}
          setView={setView}
          onChanged={() => list.reload()}
          onPatched={(w) => setPatched((p) => ({ ...p, [w.Name]: w }))}
          onNotice={setNotice}
        />
      ) : null}
    </div>
  );
}

function WorktreeCard({ w, selected, onSelect }: { w: Worktree; selected: boolean; onSelect: () => void }) {
  const dirty = w.Dirty?.length ?? 0;
  const lv = w.LastVerify;
  return (
    <button
      type="button"
      className={selected ? "dash-card dash-card-on" : "dash-card"}
      aria-pressed={selected}
      data-testid={`worktree-${w.Name}`}
      onClick={onSelect}
    >
      <div className="x-row">
        <strong className="x-ellipsis x-grow">{w.Name}</strong>
        {dirty > 0 ? <Badge tone="warn">{plural(dirty, "dirty file")}</Badge> : null}
      </div>
      <div className="x-small x-ellipsis" title={`${w.Branch} from ${w.BaseRef}`}>
        <code className="x-mono">{w.Branch}</code> <span className="x-muted">from</span> <code className="x-mono">{w.BaseRef}</code>
      </div>
      <div className="x-row x-small x-num">
        <span title="Commits on the branch that the base lacks">{w.Ahead} ahead</span>
        <span className="x-faint">·</span>
        <span title="Commits on the base that the branch lacks" className={w.Behind > 0 ? "dash-warn-text" : undefined}>
          {w.Behind} behind
        </span>
      </div>
      <div className="x-row x-small">
        {lv ? (
          <>
            <Badge tone={checkTone(lv.status)}>verify {lv.status}</Badge>
            <span className="x-muted x-num">{fmtNs(lv.duration)}</span>
          </>
        ) : (
          <span className="x-faint">Not verified</span>
        )}
      </div>
      {w.Task ? (
        <div className="x-small dash-clamp" title={w.Task}>
          {clampText(w.Task, 160)}
        </div>
      ) : null}
      <div className="x-row x-small x-faint">
        {w.Conversation ? <span title={w.Conversation}>conv {shortId(w.Conversation, 12)}</span> : <span>no conversation</span>}
        <span>·</span>
        <span>
          updated <AgoIso iso={w.UpdatedAt} />
        </span>
      </div>
    </button>
  );
}

interface ActionState<T> {
  data?: T;
  error?: string;
  text?: string;
}

function WorktreeDetail({
  w,
  view,
  setView,
  onChanged,
  onPatched,
  onNotice,
}: {
  w: Worktree;
  view: WtView;
  setView: (next: WtView | ((prev: WtView) => WtView)) => void;
  onChanged: () => Promise<unknown>;
  onPatched: (w: Worktree) => void;
  onNotice: (n: BoardNotice | null) => void;
}) {
  const bridge = useBridge();
  const name = w.Name;
  const [verify, setVerify] = useState<ActionState<GateResult>>({});
  const [preflight, setPreflight] = useState<ActionState<Preflight>>({});
  const [merge, setMerge] = useState<ActionState<MergeResult>>({});
  const [cleanupError, setCleanupError] = useState<string>();
  const [refreshError, setRefreshError] = useState<string>();
  const [force, setForce] = useState(false);
  const [reportOpen, setReportOpen] = useState(false);
  const missing = w.Status === "missing";
  const dirty = w.Dirty ?? [];

  const act = <T,>(action: string, extra: Record<string, unknown> = {}) =>
    bridge.call<T>("app_worktree_action", { name, action, ...extra });

  const runVerify = async () => {
    const r = await act<WorktreeVerifyData>("verify");
    setVerify(r.ok ? { data: r.data?.result, text: r.text } : { error: r.error, data: r.data?.result });
    if (r.ok) await onChanged();
  };
  const runPreflight = async () => {
    const r = await act<WorktreePreflightData>("preflight");
    setPreflight(r.ok ? { data: r.data?.preflight, text: r.text } : { error: r.error });
  };
  const runMerge = async () => {
    const r = await act<WorktreeMergeData>("merge", { strategy: view.strategy });
    // A refused merge still reports its conflicting paths.
    setMerge(r.ok ? { data: r.data?.result, text: r.text } : { error: r.error, data: r.data?.result });
    await onChanged();
  };
  const runCleanup = async () => {
    const r = await act<WorktreeCleanupData>("cleanup", force ? { force: true } : {});
    if (!r.ok) {
      setCleanupError(r.error);
      return;
    }
    setCleanupError(undefined);
    onNotice({ tone: "ok", text: r.text || `Removed worktree ${name}.`, cleanup: r.data });
    await onChanged();
  };
  const runRefresh = async () => {
    const r = await act<WorktreeRefreshData>("refresh");
    if (r.ok && r.data?.worktree) {
      setRefreshError(undefined);
      onPatched(r.data.worktree);
    } else setRefreshError(r.error);
  };

  const shownVerify = verify.data ?? w.LastVerify ?? undefined;
  const diffCursors = view.diff.name === name ? view.diff.cursors : FIRST_PAGE;

  return (
    <Section
      title={
        <span className="x-row">
          <span>{name}</span>
          <Badge tone={wtTone(w.Status)}>{w.Status}</Badge>
        </span>
      }
      actions={
        <Button kind="ghost" testId={`action-refresh-${name}`} title="Re-read this worktree's status, ahead/behind and dirty files" onClick={runRefresh}>
          Refresh status
        </Button>
      }
    >
      <div className="dash-detail" data-testid={`detail-worktree-${name}`}>
        <ErrorBox error={refreshError} onRetry={runRefresh} />
        {missing ? (
          <Notice tone="warn">The worktree directory is gone or no longer a valid linked worktree. Clean it up to drop the record.</Notice>
        ) : null}
        <KV
          items={[
            ["Path", <Mono>{w.Path}</Mono>],
            ["Branch", <Mono>{w.Branch}</Mono>],
            [
              "Base",
              <span>
                <Mono>{w.BaseRef}</Mono> <span className="x-faint">at</span> <Mono title={w.BaseOID}>{shortId(w.BaseOID, 12)}</Mono>
              </span>,
            ],
            ["Ahead / behind", <span className="x-num">{`${w.Ahead} ahead · ${w.Behind} behind`}</span>],
            ["Task", w.Task || undefined],
            ["Conversation", w.Conversation ? <Mono>{w.Conversation}</Mono> : undefined],
            ["Created", <AgoIso iso={w.CreatedAt} />],
            ["Updated", <AgoIso iso={w.UpdatedAt} />],
            [
              "Uncommitted",
              dirty.length === 0 ? (
                <span className="x-muted">clean</span>
              ) : (
                <span>
                  {plural(dirty.length, "file")}:{" "}
                  <span className="x-mono x-small">
                    {dirty.slice(0, 12).join(", ")}
                    {dirty.length > 12 ? ` … ${dirty.length - 12} more` : ""}
                  </span>
                </span>
              ),
            ],
          ]}
        />

        <div className="dash-actions">
          <div className="dash-action">
            <div className="x-row">
              <Button kind="primary" testId={`action-verify-${name}`} disabled={missing} onClick={runVerify} title="Run the quality gate inside the worktree">
                Verify
              </Button>
              <Button testId={`action-preflight-${name}`} disabled={missing} onClick={runPreflight} title={`Check whether ${w.Branch} merges cleanly into ${w.BaseRef}`}>
                Preflight
              </Button>
            </div>
            <p className="x-faint x-small">Verify runs the gate checks in the worktree's sandbox; preflight dry-runs the merge into {w.BaseRef}.</p>
          </div>

          <div className="dash-action">
            <div className="x-row">
              <Select<Strategy>
                label="Merge strategy"
                value={view.strategy}
                options={[
                  { value: "merge", label: "Merge commit (--no-ff)" },
                  { value: "squash", label: "Squash into one commit" },
                ]}
                onChange={(v) => setView((s) => ({ ...s, strategy: v }))}
              />
              <ConfirmButton
                kind="primary"
                testId={`action-merge-${name}`}
                disabled={missing}
                confirm={`Merge ${plural(w.Ahead, "commit")} into ${w.BaseRef}`}
                onConfirm={runMerge}
              >
                Merge…
              </ConfirmButton>
            </div>
            <p className="x-faint x-small">
              Needs a passing verify at the current HEAD{w.LastVerify?.status === "pass" ? "" : " (none recorded)"}. agy-x checkpoints the workspace before it
              merges into {w.BaseRef}; x_rewind restores that checkpoint.
            </p>
          </div>

          <div className="dash-action">
            <div className="x-row">
              <Checkbox checked={force} onChange={setForce} testId={`action-cleanup-force-${name}`}>
                Force: remove unmerged work
              </Checkbox>
              <ConfirmButton
                testId={`action-cleanup-${name}`}
                confirm={force ? `Archive and remove ${name}` : `Remove ${name}`}
                onConfirm={runCleanup}
              >
                Clean up…
              </ConfirmButton>
            </div>
            {force ? (
              <p className="x-small dash-warn-text">
                Removes the worktree even with uncommitted changes or unmerged commits. First the tip of {w.Branch} is pinned under refs/agy-x/archive/ in your
                repository and every file in the worktree (tracked, untracked and ignored) is archived in Shadow Git; both are kept 30 days. If the files
                cannot be archived in full, nothing is removed. To bring it back, run x_worktree_create with restore set to the archive id shown after the
                cleanup.
              </p>
            ) : (
              <p className="x-faint x-small">
                Removes the worktree directory and deletes {w.Branch}. Refused while it has uncommitted changes or commits not merged into {w.BaseRef}.
              </p>
            )}
            <ErrorBox error={cleanupError} />
          </div>
        </div>

        {verify.error ? <ErrorBox error={verify.error} onRetry={runVerify} /> : null}
        {shownVerify ? (
          <div className="dash-result" data-testid={`result-verify-${name}`}>
            <div className="x-row">
              <h4>{verify.data ? "Verify" : "Last verify"}</h4>
              <Badge tone={checkTone(shownVerify.status)}>{shownVerify.status}</Badge>
              <span className="x-muted x-small x-num">
                {plural(shownVerify.checks?.length ?? 0, "check")} · {plural(shownVerify.files?.length ?? 0, "file")} · {fmtNs(shownVerify.duration)}
              </span>
            </div>
            <GateChecks checks={shownVerify.checks} />
            {shownVerify.report ? (
              <Expander open={reportOpen} onToggle={setReportOpen} summary={<span className="x-small">Gate report</span>}>
                <pre className="x-pre x-small">{shownVerify.report}</pre>
              </Expander>
            ) : null}
          </div>
        ) : null}

        {preflight.error ? <ErrorBox error={preflight.error} onRetry={runPreflight} /> : null}
        {preflight.data ? <PreflightResult pf={preflight.data} branch={w.Branch} testId={`result-preflight-${name}`} /> : null}

        {merge.error ? <ErrorBox error={merge.error} /> : null}
        {merge.data ? <MergeResultView res={merge.data} text={merge.text ?? ""} testId={`result-merge-${name}`} /> : null}

        <Expander
          open={view.diffOpen}
          onToggle={(open) => setView((v) => ({ ...v, diffOpen: open }))}
          summary={
            <span>
              Diff against {w.BaseRef}
              {w.Ahead > 0 || dirty.length > 0 ? null : <span className="x-faint x-small"> · no commits or changes</span>}
            </span>
          }
        >
          <WorktreeDiff
            name={name}
            cursors={diffCursors}
            onCursors={(cursors) => setView((v) => ({ ...v, diff: { name, cursors } }))}
          />
        </Expander>
      </div>
    </Section>
  );
}

function PreflightResult({ pf, branch, testId }: { pf: Preflight; branch: string; testId: string }) {
  const conflicts = pf.Conflicts ?? [];
  return (
    <div className="dash-result" data-testid={testId}>
      <div className="x-row">
        <h4>Preflight</h4>
        <Badge tone={pf.Clean ? "ok" : "danger"}>{pf.Clean ? "clean" : "conflicts"}</Badge>
        <span className="x-muted x-small x-num">
          {plural(pf.Commits, "commit")} from {branch} into {pf.Target}
        </span>
      </div>
      <KV
        items={[
          ["Target", <span>
            <Mono>{pf.Target}</Mono> <span className="x-faint">at</span> <Mono title={pf.TargetOID}>{shortId(pf.TargetOID, 12)}</Mono>
          </span>],
          ["Merge base", <Mono title={pf.MergeBase}>{shortId(pf.MergeBase, 12)}</Mono>],
          [
            "Conflicts",
            conflicts.length ? (
              <ul className="dash-list x-mono x-small">
                {conflicts.map((c) => (
                  <li key={c}>{c}</li>
                ))}
              </ul>
            ) : (
              <span className="x-muted">none</span>
            ),
          ],
        ]}
      />
    </div>
  );
}

function MergeResultView({ res, text, testId }: { res: MergeResult; text: string; testId: string }) {
  const conflicts = res.Conflicts ?? [];
  return (
    <div className="dash-result" data-testid={testId}>
      <div className="x-row">
        <h4>Merge</h4>
        <Badge tone={res.Merged ? "ok" : conflicts.length ? "danger" : "warn"}>{res.Merged ? "merged" : "not merged"}</Badge>
      </div>
      <p className="x-small">{text || res.Summary}</p>
      <KV
        items={[
          ["Commit", res.Commit ? <Mono title={res.Commit}>{shortId(res.Commit, 12)}</Mono> : undefined],
          [
            "Checkpoint",
            res.CheckpointID ? (
              <span>
                <Mono title={res.CheckpointID}>{shortId(res.CheckpointID, 12)}</Mono>{" "}
                <span className="x-faint x-small">workspace before the merge; x_rewind restores it</span>
              </span>
            ) : undefined,
          ],
          [
            "Conflicts",
            conflicts.length ? (
              <ul className="dash-list x-mono x-small">
                {conflicts.map((c) => (
                  <li key={c}>{c}</li>
                ))}
              </ul>
            ) : undefined,
          ],
        ]}
      />
    </div>
  );
}

function CleanupDetails({ data }: { data: WorktreeCleanupData }) {
  const a = data.archive;
  return (
    <KV
      items={[
        ["Removed", data.removed?.length ? data.removed.join(", ") : undefined],
        [
          "Branch tip",
          data.pinned ? (
            <span>
              <Mono title={data.pinned.tip}>{shortId(data.pinned.tip, 12)}</Mono> <span className="x-faint">kept as</span> <Mono>{data.pinned.ref}</Mono>
            </span>
          ) : undefined,
        ],
        [
          "Archive",
          a ? (
            <span>
              <Mono title={a.id}>{shortId(a.id, 12)}</Mono>{" "}
              <span className="x-muted x-small">
                {plural(a.files, "file")}, {fmtBytes(a.bytes)}
              </span>
            </span>
          ) : undefined,
        ],
        ["Restore", a ? <Mono>{`x_worktree_create restore=${shortId(a.id, 12)}`}</Mono> : undefined],
      ]}
    />
  );
}

function WorktreeDiff({ name, cursors, onCursors }: { name: string; cursors: CursorStack; onCursors: (c: CursorStack) => void }) {
  const cursor = currentCursor(cursors);
  const page = useTool<DiffPage>("app_diff_page", { source: "worktree", name, limit: DIFF_PAGE_LINES, ...(cursor ? { cursor } : {}) });
  const lines = page.data?.lines ?? [];
  return (
    <div className="x-col" data-testid={`diff-worktree-${name}`}>
      <ErrorBox error={page.error} onRetry={page.reload} />
      {page.data === undefined ? (
        page.loading ? <Skeleton lines={5} /> : null
      ) : (
        <>
          <div className="x-row x-small x-muted x-num">
            <span>{plural(page.data.total, "line")} in all</span>
            {page.loading ? <span className="x-spin" aria-label="Loading" /> : null}
          </div>
          <DiffView patch={lines.join("\n")} />
          <CursorPager stack={cursors} limit={DIFF_PAGE_LINES} count={lines.length} next={page.data.nextCursor} onChange={onCursors} />
        </>
      )}
    </div>
  );
}
