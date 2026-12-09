// One component per inline card kind. Each renders from the tool result
// alone (zero state) and calls app tools only for follow-up actions.
import { useCallback, useEffect, useState } from "react";
import { Skeleton, useBridge } from "@shared/boot";
import { fmtDuration, plural, shortId } from "@shared/format";
import { usePersistent } from "@shared/persist";
import { Ago, Badge, Button, ConfirmButton, DiffView, ErrorBox, KV, Mono, Notice, decisionTone, statusTone } from "@shared/ui";
import { fileLines } from "./parse";
import type { BtwCard, CheckpointRow, CheckpointsCard, DiffPage, GateCard, GateCheck, MergeCard, PatchCard, PatchFile, PolicyCard, RewindCard } from "./types";

const DIFF_PAGE = 400;

/** RewindResult shows what an app_rewind did, with an undo when the server
 * made a safety checkpoint. */
function RewindOutcome({ r, onUndo }: { r: RewindCard; onUndo?: () => Promise<unknown> }) {
  const restored = r.restored ?? [];
  const removed = r.removed ?? [];
  return (
    <div className="x-col" data-testid="rewind-outcome">
      <div className="x-row">
        <Badge tone={r.dryRun ? "info" : "ok"}>{r.dryRun ? "preview" : "rewound"}</Badge>
        <span>
          {r.dryRun ? "Would restore" : "Restored"} {plural(restored.length, "file")}, {r.dryRun ? "would remove" : "removed"} {removed.length}
          {" · "}to <Mono>{shortId(r.target, 12)}</Mono>
        </span>
      </div>
      <PathList title="Restored" paths={restored} />
      <PathList title="Removed" paths={removed} />
      <PathList title="Skipped" paths={r.skipped ?? []} />
      {r.safetyId && !r.dryRun ? (
        <div className="x-row">
          <span className="x-muted">
            Safety checkpoint <Mono>{shortId(r.safetyId, 12)}</Mono> holds the files as they were.
          </span>
          {onUndo ? (
            <ConfirmButton testId="action-undo-rewind" confirm="Undo the rewind" onConfirm={onUndo}>
              Undo rewind
            </ConfirmButton>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

function PathList({ title, paths }: { title: string; paths: string[] }) {
  if (paths.length === 0) return null;
  return (
    <div className="x-small">
      <span className="x-muted">{title}: </span>
      {paths.slice(0, 12).map((p, i) => (
        <span key={p}>
          {i > 0 ? ", " : ""}
          <Mono>{p}</Mono>
        </span>
      ))}
      {paths.length > 12 ? <span className="x-muted"> and {paths.length - 12} more</span> : null}
    </div>
  );
}

/** useRewind runs app_rewind (preview first when asked) and keeps the
 * outcome; undo rewinds to the safety checkpoint the server made. */
function useRewind() {
  const bridge = useBridge();
  const [outcome, setOutcome] = useState<RewindCard>();
  const [error, setError] = useState<string>();
  const run = async (checkpoint_id: string, opts: { dryRun?: boolean; paths?: string[] } = {}) => {
    setError(undefined);
    const r = await bridge.call<RewindCard>("app_rewind", { checkpoint_id, dry_run: !!opts.dryRun, ...(opts.paths?.length ? { paths: opts.paths } : {}) });
    if (r.ok && r.data) setOutcome(r.data);
    else setError(r.error || "Rewind failed.");
    return r;
  };
  return { outcome, error, run, clear: () => setOutcome(undefined) };
}

function fileStat(f: PatchFile) {
  return (
    <span className="x-num">
      <span style={{ color: "var(--ok)" }}>+{f.added}</span> <span style={{ color: "var(--danger)" }}>−{f.removed}</span>
    </span>
  );
}

export function PatchView({ data, title }: { data: PatchCard; title: string }) {
  const rw = useRewind();
  const files = Array.isArray(data.files) ? data.files : [];
  const [showDiff, setShowDiff] = useState(false);
  if (files.length === 0) {
    return <Notice tone="info">{title === "x_semantic_rename" ? "The language server proposed no edits for this rename." : "No files changed."}</Notice>;
  }
  const paths = files.flatMap((f) => (f.from && f.from !== f.path ? [f.from, f.path] : [f.path]));
  return (
    <div className="x-col" data-testid="card-patch">
      <div className="x-row">
        <Badge tone={data.dryRun ? "info" : "ok"}>{data.dryRun ? "dry run" : "applied"}</Badge>
        <strong>{plural(files.length, "file")}</strong>
        <span className="x-num">
          <span style={{ color: "var(--ok)" }}>+{data.added ?? 0}</span> <span style={{ color: "var(--danger)" }}>−{data.removed ?? 0}</span>
        </span>
        {data.checkpointId ? (
          <span className="x-muted x-small">
            checkpoint <Mono>{shortId(data.checkpointId, 12)}</Mono>
          </span>
        ) : null}
      </div>
      <ul className="x-files">
        {files.map((f) => (
          <li key={`${f.op}:${f.path}`}>
            <Badge tone={f.op === "delete" ? "danger" : f.op === "add" ? "ok" : "neutral"}>{f.op}</Badge> <Mono>{f.from && f.from !== f.path ? `${f.from} → ${f.path}` : f.path}</Mono> {fileStat(f)}
          </li>
        ))}
      </ul>
      {(data.warnings ?? []).map((w) => (
        <Notice key={w} tone="warn">
          {w}
        </Notice>
      ))}
      <div className="x-row">
        {data.diff ? (
          <Button kind="ghost" testId="action-diff" onClick={() => setShowDiff(!showDiff)}>
            {showDiff ? "Hide diff" : "Show diff"}
          </Button>
        ) : null}
        {data.checkpointId && !data.dryRun && !rw.outcome ? (
          <ConfirmButton testId="action-rewind" confirm={`Rewind ${plural(paths.length, "file")}`} onConfirm={() => rw.run(data.checkpointId!, { paths })}>
            Rewind this change
          </ConfirmButton>
        ) : null}
      </div>
      {showDiff && data.diff ? <DiffView patch={data.diff} /> : null}
      <ErrorBox error={rw.error} />
      {rw.outcome ? <RewindOutcome r={rw.outcome} onUndo={rw.outcome.safetyId ? () => rw.run(rw.outcome!.safetyId!) : undefined} /> : null}
    </div>
  );
}

function CheckpointDiff({ id }: { id: string }) {
  const bridge = useBridge();
  const [lines, setLines] = useState<string[]>([]);
  const [cursor, setCursor] = useState<string>();
  const [error, setError] = useState<string>();
  const [total, setTotal] = useState<number>();
  const [loading, setLoading] = useState(true);
  const load = useCallback(
    async (from?: string) => {
      setLoading(true);
      const r = await bridge.call<DiffPage>("app_diff_page", { source: "checkpoint", checkpoint_id: id, ...(from ? { cursor: from } : {}), limit: DIFF_PAGE });
      setLoading(false);
      if (!r.ok) {
        setError(r.error || "Could not load the diff.");
        return;
      }
      setError(undefined);
      setLines((prev) => (from ? [...prev, ...(r.data?.lines ?? [])] : (r.data?.lines ?? [])));
      setTotal(r.data?.total);
      setCursor(r.data?.nextCursor || undefined);
    },
    [bridge, id],
  );
  useEffect(() => {
    void load();
  }, [load]);
  return (
    <div className="x-col" data-testid="checkpoint-diff">
      <ErrorBox error={error} onRetry={() => load(cursor)} />
      {loading && lines.length === 0 ? <Skeleton lines={2} /> : <DiffView patch={lines.join("\n")} />}
      {cursor ? (
        <Button kind="ghost" onClick={() => load(cursor)}>
          Load more{total != null ? ` (${lines.length} of ${total} lines)` : ""}
        </Button>
      ) : null}
    </div>
  );
}

export function CheckpointsView({ data }: { data: CheckpointsCard }) {
  const bridge = useBridge();
  const rows: CheckpointRow[] = data.created ? [data.created, ...(data.items ?? []).filter((c) => c.id !== data.created!.id)] : (data.items ?? []);
  const [open, setOpen] = usePersistent<string>(bridge, `checkpoints:open:${rows[0]?.id ?? "none"}`, "");
  const rw = useRewind();
  if (rows.length === 0) return <Notice>No checkpoints yet.</Notice>;
  return (
    <div className="x-col" data-testid="card-checkpoints">
      {data.created ? (
        <div className="x-row">
          <Badge tone="ok">created</Badge>
          <span>
            Checkpoint <Mono>{shortId(data.created.id, 12)}</Mono> {data.created.label ? `“${data.created.label}”` : ""}
          </span>
        </div>
      ) : null}
      <table className="x-table x-compact" data-testid="table-checkpoints">
        <tbody>
          {rows.slice(0, 20).map((c) => (
            <tr key={c.id}>
              <td>
                <Mono>{shortId(c.id, 10)}</Mono>
              </td>
              <td className="x-grow">
                {c.label || <span className="x-muted">{c.kind}</span>} <span className="x-muted x-small">turn {c.turnIndex}</span>
              </td>
              <td className="x-num x-small">{plural(c.filesChanged, "file")}</td>
              <td className="x-small">
                <Ago ms={c.createdAt} />
              </td>
              <td>
                <span className="x-row" style={{ flexWrap: "nowrap" }}>
                  <Button kind="ghost" testId={`action-diff-${c.id.slice(0, 8)}`} onClick={() => setOpen(open === c.id ? "" : c.id)}>
                    {open === c.id ? "Hide" : "Diff"}
                  </Button>
                  <ConfirmButton testId={`action-rewind-${c.id.slice(0, 8)}`} confirm="Rewind" onConfirm={() => rw.run(c.id)}>
                    Rewind
                  </ConfirmButton>
                </span>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {open ? <CheckpointDiff key={open} id={open} /> : null}
      <ErrorBox error={rw.error} />
      {rw.outcome ? <RewindOutcome r={rw.outcome} onUndo={rw.outcome.safetyId ? () => rw.run(rw.outcome!.safetyId!) : undefined} /> : null}
    </div>
  );
}

export function RewindView({ data }: { data: RewindCard }) {
  const rw = useRewind();
  return (
    <div className="x-col" data-testid="card-rewind">
      <RewindOutcome r={rw.outcome ?? data} onUndo={!rw.outcome && data.safetyId ? () => rw.run(data.safetyId!) : undefined} />
      <ErrorBox error={rw.error} />
    </div>
  );
}

function checkTone(s: string) {
  return s === "timeout" ? "danger" : statusTone(s);
}

function GateCheckRow({ c }: { c: GateCheck }) {
  const errs = fileLines(c.output);
  return (
    <li className="x-check-row">
      <div className="x-row">
        <Badge tone={checkTone(c.status)}>{c.status}</Badge>
        <strong>{c.name}</strong>
        <span className="x-muted x-small">{fmtDuration(c.duration / 1e6)}</span>
        {c.status !== "pass" && c.exit_code ? <span className="x-muted x-small">exit {c.exit_code}</span> : null}
      </div>
      <div className="x-small">
        <Mono>$ {c.command}</Mono>
      </div>
      {c.reason ? <div className="x-small x-muted">{c.reason}</div> : null}
      {errs.length ? (
        <ul className="x-errlines">
          {errs.map((e) => (
            <li key={e}>
              <Mono>{e}</Mono>
            </li>
          ))}
        </ul>
      ) : c.status !== "pass" && c.output ? (
        <pre className="x-pre x-small">{c.output}</pre>
      ) : null}
    </li>
  );
}

export function GateView({ data }: { data: GateCard }) {
  const checks = data.checks ?? [];
  const files = data.files ?? [];
  return (
    <div className="x-col" data-testid="card-gate">
      <div className="x-row">
        <Badge tone={statusTone(data.status)}>{data.status}</Badge>
        <span>
          {plural(checks.length, "check")} on {plural(files.length, "file")}
        </span>
        <span className="x-muted x-small">{fmtDuration(data.duration / 1e6)}</span>
      </div>
      {checks.length === 0 ? <Notice>No check applies to the changed files.</Notice> : null}
      <ul className="x-checks">
        {checks.map((c) => (
          <GateCheckRow key={c.name} c={c} />
        ))}
      </ul>
    </div>
  );
}

export function PolicyView({ data }: { data: PolicyCard }) {
  const s = data.Subject;
  const [trace, setTrace] = useState(false);
  return (
    <div className="x-col" data-testid="card-policy">
      <div className="x-row">
        <Badge tone={decisionTone(data.Decision)}>{data.Decision.replace("_", " ")}</Badge>
        {data.RuleID ? <Mono>{data.RuleID}</Mono> : <span className="x-muted">no rule matched</span>}
      </div>
      <div>{data.Reason}</div>
      <KV
        items={[
          ["Subject", s ? <Mono>{s.Command || [s.Tool, ...(s.WritePaths ?? s.Paths ?? [])].filter(Boolean).join(" ")}</Mono> : undefined],
          ["Class", s?.Class],
          ["Profile", data.Profile],
          ["Sandbox", `${data.SandboxMode}${data.Network ? ", network" : ", no network"}${data.Wrap ? ", wrapped" : ""}${data.Unsandboxed ? ", unsandboxed" : ""}`],
        ]}
      />
      {data.Trace?.length ? (
        <>
          <Button kind="ghost" testId="action-trace" onClick={() => setTrace(!trace)}>
            {trace ? "Hide evaluation trace" : `Evaluation trace (${data.Trace.length})`}
          </Button>
          {trace ? (
            <ol className="x-trace x-small">
              {data.Trace.map((t, i) => (
                <li key={i}>
                  <span className="x-muted">{t.Stage}</span> {t.Decision ? <Badge tone={decisionTone(t.Decision)}>{t.Decision}</Badge> : null} {t.RuleID ? <Mono>{t.RuleID}</Mono> : null} {t.Note}
                </li>
              ))}
            </ol>
          ) : null}
        </>
      ) : null}
    </div>
  );
}

export function MergeView({ data }: { data: MergeCard }) {
  const r = data.result;
  const conflicts = r?.Conflicts ?? data.preflight?.Conflicts ?? [];
  const merged = !!r?.Merged;
  return (
    <div className="x-col" data-testid="card-worktree-merge">
      <div className="x-row">
        <Badge tone={conflicts.length ? "danger" : merged ? "ok" : "info"}>{conflicts.length ? "conflicts" : merged ? "merged" : "preview"}</Badge>
        <strong>{data.name}</strong>
      </div>
      {r?.Summary ? <div>{r.Summary}</div> : null}
      <KV
        items={[
          ["Commit", r?.Commit ? <Mono>{shortId(r.Commit, 12)}</Mono> : undefined],
          ["Safety checkpoint", r?.CheckpointID ? <Mono>{shortId(r.CheckpointID, 12)}</Mono> : undefined],
          ["Target", data.preflight?.Target],
          ["Commits", data.preflight ? String(data.preflight.Commits) : undefined],
        ]}
      />
      {conflicts.length ? <PathList title="Conflicting paths" paths={conflicts} /> : null}
    </div>
  );
}

export function BtwView({ data }: { data: BtwCard }) {
  return (
    <div className="x-col" data-testid="card-btw">
      <div className="x-muted x-small">{data.question}</div>
      {(data.sections ?? []).map((s) => (
        <div key={s.title}>
          <h3>{s.title}</h3>
          <pre className="x-pre x-small">{(s.lines ?? []).join("\n")}</pre>
        </div>
      ))}
    </div>
  );
}
