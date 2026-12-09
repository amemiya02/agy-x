import { useCallback, useEffect, useRef, useState } from "react";
import { Skeleton, useTool } from "@shared/boot";
import type { Bridge } from "@shared/bridge";
import { usePersistent } from "@shared/persist";
import { Ago, Badge, Button, ConfirmButton, DiffView, ErrorBox, KV, Mono, Notice, Pager, Section, Table, Toolbar, type Column, type Tone } from "@shared/ui";
import { fmtTime, plural, shortId } from "@shared/format";
import type { CheckpointPage, CheckpointRow, DiffPage, RewindResult } from "../types";
import { isCheckpointRow, list, pagerProps, useCursorPages } from "../util";

const LIMIT = 20;
const DIFF_LIMIT = 500;
/** Paths listed per group before "… n more". */
const MAX_FILES = 200;

const KIND_TONES: Record<string, Tone> = {
  manual: "info",
  patch: "info",
  merge: "info",
  "rewind-safety": "warn",
};

const kindBadge = (kind: string) => <Badge tone={KIND_TONES[kind] ?? "neutral"}>{kind.replace(/-/g, " ")}</Badge>;

/** firstLine is the summary line of a server message. */
const firstLine = (s: string) => s.split("\n", 1)[0] ?? "";

export function CheckpointsTab({ bridge, workspace, workspaceKnown }: { bridge: Bridge; workspace: string; workspaceKnown: boolean }) {
  if (!workspaceKnown) return <Skeleton lines={4} />;
  return <Checkpoints key={workspace} bridge={bridge} workspace={workspace} />;
}

function Checkpoints({ bridge, workspace }: { bridge: Bridge; workspace: string }) {
  const pages = useCursorPages(bridge, `checkpoints-page:${workspace}`);
  const q = useTool<CheckpointPage>("app_checkpoints", { cursor: pages.cursor, limit: LIMIT }, { skip: !pages.restored });
  const [rawSel, setSel] = usePersistent<CheckpointRow | null>(bridge, `checkpoint:${workspace}`, null);
  const selected = isCheckpointRow(rawSel) ? rawSel : null;
  const rows = list(q.data?.items);
  const nextCursor = q.data?.nextCursor ?? "";

  const select = useCallback(
    (row: CheckpointRow) => {
      if (selected?.id !== row.id) setSel(row);
    },
    [selected?.id, setSel],
  );

  const reload = q.reload;
  const { page, first } = pages;
  // After a rewind the newest checkpoint is the safety one: show page 1.
  const afterRewind = useCallback(async () => {
    if (page === 0) await reload();
    else first();
  }, [page, first, reload]);

  const columns: Column<CheckpointRow>[] = [
    {
      key: "label",
      label: "Checkpoint",
      render: (c) => (
        <div className="sp-cell-text">
          <button
            type="button"
            className="sp-link"
            aria-pressed={selected?.id === c.id}
            data-testid={`action-select-checkpoint-${c.id}`}
            onClick={(e) => {
              e.stopPropagation();
              select(c);
            }}
          >
            {c.label || shortId(c.id, 12)}
          </button>
          <div className="sp-sub">
            <Mono title={c.id}>{shortId(c.id, 12)}</Mono>
          </div>
        </div>
      ),
    },
    { key: "kind", label: "Kind", render: (c) => kindBadge(c.kind) },
    { key: "turn", label: "Turn", align: "right", render: (c) => c.turnIndex },
    { key: "files", label: "Files", align: "right", render: (c) => <span title="Files changed since the previous checkpoint">{c.filesChanged}</span> },
    { key: "created", label: "Created", align: "right", render: (c) => <Ago ms={c.createdAt} /> },
  ];

  return (
    <div className="x-col">
      <Toolbar>
        <span className="x-grow x-muted x-small">Newest first. Select one to diff or rewind.</span>
        <Button testId="action-refresh-checkpoints" onClick={q.reload} disabled={!pages.restored}>
          Refresh
        </Button>
      </Toolbar>
      <ErrorBox error={q.error} onRetry={q.reload} />
      {!q.data ? (
        q.error ? null : <Skeleton lines={5} />
      ) : (
        <div className={q.loading ? "sp-stale" : undefined} aria-busy={q.loading || undefined}>
          <Table<CheckpointRow>
            testId="checkpoints"
            columns={columns}
            rows={rows}
            rowKey={(c) => c.id}
            selected={selected?.id}
            onRowClick={select}
            empty={
              pages.page > 0 ? (
                <span>
                  No checkpoints on this page.{" "}
                  <Button kind="ghost" testId="action-first-page-checkpoints" onClick={pages.first}>
                    First page
                  </Button>
                </span>
              ) : (
                "No checkpoints yet. agy-x takes one at the start of every turn and before each patch."
              )
            }
          />
          <Pager {...pagerProps(pages, LIMIT, rows.length, nextCursor)} />
        </div>
      )}
      {selected ? (
        <CheckpointDetail
          key={selected.id}
          bridge={bridge}
          cp={selected}
          onRewound={afterRewind}
          onClose={() => setSel(null)}
          findRow={(id) => rows.find((r) => r.id === id)}
          onSelect={select}
        />
      ) : null}
    </div>
  );
}

function FileList({ title, files, testId }: { title: string; files: string[]; testId: string }) {
  if (files.length === 0) return null;
  return (
    <div data-testid={testId}>
      <div className="x-small x-muted">
        {title} ({files.length})
      </div>
      <ul className="sp-files">
        {files.slice(0, MAX_FILES).map((f) => (
          <li key={f}>{f}</li>
        ))}
        {files.length > MAX_FILES ? <li className="x-muted">… {files.length - MAX_FILES} more</li> : null}
      </ul>
    </div>
  );
}

function RewindFiles({ r, prefix }: { r: RewindResult; prefix: string }) {
  return (
    <div className="x-col sp-gap-sm">
      <FileList title={r.dryRun ? "Would restore" : "Restored"} files={list(r.restored)} testId={`${prefix}-restored`} />
      <FileList title={r.dryRun ? "Would remove" : "Removed"} files={list(r.removed)} testId={`${prefix}-removed`} />
      <FileList title="Left unchanged for safety" files={list(r.skipped)} testId={`${prefix}-skipped`} />
    </div>
  );
}

interface DiffState {
  lines: string[];
  total?: number;
  next: string;
  loading: boolean;
  error?: string;
}

/** useDiffPages loads a checkpoint's diff against the working tree page by
 * page; more() appends the next page so hunks read continuously. */
function useDiffPages(bridge: Bridge, checkpointId: string) {
  const [st, setSt] = useState<DiffState>({ lines: [], next: "", loading: true });
  const seq = useRef(0);
  const load = useCallback(
    async (cursor: string, append: boolean) => {
      const n = ++seq.current;
      setSt((s) => ({ ...s, loading: true, error: undefined }));
      const args: Record<string, unknown> = { source: "checkpoint", checkpoint_id: checkpointId, limit: DIFF_LIMIT };
      if (cursor) args.cursor = cursor;
      const r = await bridge.call<DiffPage>("app_diff_page", args);
      if (n !== seq.current) return r;
      if (r.ok && r.data) {
        const d = r.data;
        setSt((s) => ({ lines: append ? [...s.lines, ...list(d.lines)] : list(d.lines), total: d.total, next: d.nextCursor ?? "", loading: false }));
      } else {
        setSt((s) => ({ ...s, loading: false, error: r.error || "app_diff_page failed." }));
      }
      return r;
    },
    [bridge, checkpointId],
  );
  useEffect(() => {
    void load("", false);
  }, [load]);
  const next = st.next;
  const reload = useCallback(() => load("", false), [load]);
  const more = useCallback(() => load(next, true), [load, next]);
  return { ...st, reload, more };
}

function CheckpointDetail({
  bridge,
  cp,
  onRewound,
  onClose,
  findRow,
  onSelect,
}: {
  bridge: Bridge;
  cp: CheckpointRow;
  onRewound: () => Promise<unknown>;
  onClose: () => void;
  findRow: (id: string) => CheckpointRow | undefined;
  onSelect: (row: CheckpointRow) => void;
}) {
  const [preview, setPreview] = useState<{ data?: RewindResult; text: string; error?: string }>();
  const [result, setResult] = useState<{ data: RewindResult; text: string }>();
  const [rewindError, setRewindError] = useState<string>();
  const diff = useDiffPages(bridge, cp.id);

  const runPreview = async () => {
    setRewindError(undefined);
    setResult(undefined);
    const r = await bridge.call<RewindResult>("app_rewind", { checkpoint_id: cp.id, dry_run: true });
    setPreview(r.ok && r.data ? { data: r.data, text: r.text } : { text: r.text, error: r.error || "The dry run failed." });
  };

  const runRewind = async () => {
    setRewindError(undefined);
    const r = await bridge.call<RewindResult>("app_rewind", { checkpoint_id: cp.id });
    if (!r.ok || !r.data) {
      // The preview stays, so its confirm button is the way to try again.
      setRewindError(r.error || "The rewind failed.");
      return;
    }
    setPreview(undefined);
    setResult({ data: r.data, text: r.text });
    void diff.reload();
    await onRewound();
  };

  const p = preview?.data;
  const changes = p ? list(p.restored).length + list(p.removed).length : 0;
  const safetyId = result?.data.safetyId;
  const safetyRow = safetyId ? findRow(safetyId) : undefined;
  const diffText = diff.lines.join("\n");

  return (
    <div className="x-col sp-detail" aria-label={`Checkpoint ${cp.label || cp.id}`} role="region">
      <Section
        title={
          <>
            {cp.label || shortId(cp.id, 12)} {kindBadge(cp.kind)}
          </>
        }
        actions={
          <Button kind="ghost" testId="action-close-checkpoint" onClick={onClose} title="Close the checkpoint details">
            Close
          </Button>
        }
      >
        <KV
          items={[
            ["Id", <Mono key="id">{cp.id}</Mono>],
            ["Created", `${fmtTime(cp.createdAt)}`],
            ["Turn", cp.turnIndex],
            ["Files changed", `${cp.filesChanged} since the previous checkpoint`],
            ["Saved files", cp.blobs > 0 ? `${cp.blobs} (deleted, ignored or pre-write copies kept outside the snapshot)` : undefined],
            ["Conversation", cp.conversationId ? <Mono key="conv">{cp.conversationId}</Mono> : undefined],
          ]}
        />
      </Section>

      <Section title="Rewind">
        <p className="sp-p x-muted">
          Restores the workspace files to this checkpoint. agy-x takes a safety checkpoint first, so a rewind can be undone by rewinding to it.
        </p>
        <div className="x-row">
          <Button testId="action-rewind-preview" onClick={runPreview} title="Dry run: list what a rewind would change, without touching files">
            {preview ? "Preview again" : "Preview rewind"}
          </Button>
          {p && changes > 0 ? (
            <ConfirmButton testId="action-rewind" onConfirm={runRewind} confirm={`Rewind ${plural(changes, "file")}`}>
              Rewind to this checkpoint
            </ConfirmButton>
          ) : null}
        </div>
        <ErrorBox error={preview?.error} onRetry={runPreview} />
        {p ? (
          <div className="x-col sp-gap-sm" data-testid="rewind-preview">
            <Notice tone={changes > 0 ? "warn" : "ok"}>
              {changes > 0 ? firstLine(preview?.text ?? "") || `Would change ${plural(changes, "file")}.` : "The workspace already matches this checkpoint: nothing to rewind."}
            </Notice>
            <RewindFiles r={p} prefix="preview" />
          </div>
        ) : null}
        <ErrorBox error={rewindError} />
        {result ? (
          <div className="x-col sp-gap-sm" data-testid="rewind-result">
            <Notice tone="ok">
              {firstLine(result.text) || `Rewound to ${shortId(result.data.target, 12)}.`}
              {safetyId ? (
                <div className="sp-safety">
                  Undo point: <Mono title={safetyId}>{shortId(safetyId, 12)}</Mono>{" "}
                  <Button
                    kind="ghost"
                    testId="action-select-safety"
                    disabled={!safetyRow}
                    title={safetyRow ? "Select the safety checkpoint to undo this rewind" : "Refresh the list to find the safety checkpoint"}
                    onClick={() => safetyRow && onSelect(safetyRow)}
                  >
                    Select undo point
                  </Button>
                </div>
              ) : null}
            </Notice>
            <RewindFiles r={result.data} prefix="result" />
          </div>
        ) : null}
      </Section>

      <Section
        title="Changes since this checkpoint"
        actions={
          <Button kind="ghost" testId="action-refresh-diff" onClick={diff.reload}>
            Refresh diff
          </Button>
        }
      >
        <p className="sp-p x-muted x-small">Working tree compared with the checkpoint: what a rewind would undo.</p>
        <ErrorBox error={diff.error} onRetry={diff.lines.length > 0 && diff.next ? diff.more : diff.reload} />
        {diff.total === undefined ? (
          diff.error ? null : <Skeleton lines={4} />
        ) : (
          <div className={diff.loading ? "sp-stale" : undefined} aria-busy={diff.loading || undefined} data-testid="diff-checkpoint">
            <DiffView patch={diffText} maxLines={Math.max(4000, diff.lines.length)} />
            {diff.next ? (
              <div className="x-pager">
                <span className="x-muted">
                  {diff.lines.length.toLocaleString("en-US")} of {(diff.total ?? 0).toLocaleString("en-US")} lines
                </span>
                <Button testId="action-diff-more" onClick={diff.more} disabled={diff.loading}>
                  Load {Math.min(DIFF_LIMIT, (diff.total ?? 0) - diff.lines.length).toLocaleString("en-US")} more
                </Button>
              </div>
            ) : null}
          </div>
        )}
      </Section>
    </div>
  );
}
