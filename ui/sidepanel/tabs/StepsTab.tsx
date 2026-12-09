import { Skeleton, useTool } from "@shared/boot";
import type { Bridge } from "@shared/bridge";
import { Badge, Button, Bytes, Empty, ErrorBox, Mono, Pager, Table, Toolbar, type Column, type Tone } from "@shared/ui";
import { clampText, fmtTime, fmtTokens, plural } from "@shared/format";
import type { CallResult } from "@shared/types";
import type { TranscriptPage, TranscriptStep } from "../types";
import { fmtClock, list, pagerProps, relPath, targetsOf, useCursorPages } from "../util";

const LIMIT = 50;

const TYPE_LABELS: Record<string, [string, Tone]> = {
  USER_INPUT: ["user", "info"],
  PLANNER_RESPONSE: ["model", "neutral"],
  GENERIC: ["tool output", "neutral"],
  SYSTEM_MESSAGE: ["system", "neutral"],
  CHECKPOINT: ["compaction", "warn"],
  ERROR_MESSAGE: ["error", "danger"],
};

const SOURCE_LABELS: Record<string, string> = {
  USER_EXPLICIT: "user",
  MODEL: "model",
  SYSTEM: "system",
};

const STATUS_TONES: Record<string, Tone> = {
  ERROR: "danger",
  RUNNING: "info",
  CANCELED: "warn",
};

function typeLabel(s: TranscriptStep): [string, Tone] {
  if (s.type === "GENERIC" && !s.tool) return ["generic", "neutral"];
  return TYPE_LABELS[s.type] ?? [s.type.toLowerCase().replace(/_/g, " "), "neutral"];
}

function typeBadge(s: TranscriptStep) {
  const [label, tone] = typeLabel(s);
  return (
    <Badge tone={tone} title={`${s.type} from ${s.source}`}>
      {label}
    </Badge>
  );
}

/** sourceLabel names the step's source when the type does not imply it. */
function sourceLabel(s: TranscriptStep): string {
  const src = SOURCE_LABELS[s.source] ?? s.source.toLowerCase();
  const [label] = typeLabel(s);
  if (src === label || (s.type === "GENERIC" && s.source === "SYSTEM")) return "";
  return src;
}

const Tok = ({ n }: { n: number }) =>
  n > 0 ? (
    <span title={`${n.toLocaleString("en-US")} tokens`}>{fmtTokens(n)}</span>
  ) : (
    <span className="x-faint">0</span>
  );

function columns(ws: string): Column<TranscriptStep>[] {
  return [
    { key: "step", label: "Step", align: "right", render: (s) => s.step },
    { key: "turn", label: "Turn", align: "right", render: (s) => s.turn },
    {
      key: "type",
      label: "Type",
      render: (s) => (
        <div>
          {typeBadge(s)}
          {sourceLabel(s) ? <div className="sp-sub">{sourceLabel(s)}</div> : null}
        </div>
      ),
    },
    {
      key: "summary",
      label: "Summary",
      render: (s) => {
        const targets = targetsOf(s.target).map((t) => relPath(t, ws));
        return (
          <div className="sp-cell-text">
            <div className="sp-clamp" title={s.summary}>
              {s.summary ? clampText(s.summary, 240) : <span className="x-faint">—</span>}
            </div>
            {s.tool || targets.length > 0 || s.server ? (
              <div className="sp-sub">
                {s.server ? `${s.server} · ` : ""}
                {s.tool ? <span>{s.tool}</span> : null}
                {targets.length > 0 ? (
                  <>
                    {s.tool ? " " : ""}
                    <Mono title={targets.join("\n")}>{clampText(targets.join(", "), 160)}</Mono>
                  </>
                ) : null}
              </div>
            ) : null}
            {s.status !== "DONE" || s.error || (s.exitCode != null && s.exitCode !== 0) || s.truncated ? (
              <div className="x-row sp-flags">
                {s.status && s.status !== "DONE" ? <Badge tone={STATUS_TONES[s.status] ?? "neutral"}>{s.status.toLowerCase()}</Badge> : null}
                {s.exitCode != null && s.exitCode !== 0 ? <Badge tone="danger">exit {s.exitCode}</Badge> : null}
                {s.truncated ? <Badge tone="warn" title="The host truncated this step's output">truncated</Badge> : null}
                {s.error ? <span className="sp-danger sp-wrap">{clampText(s.error, 240)}</span> : null}
              </div>
            ) : null}
          </div>
        );
      },
    },
    {
      key: "tokens",
      label: <span title="Input / cache-read / output tokens">In / cached / out</span>,
      align: "right",
      render: (s) => (
        <span className="sp-nowrap">
          <Tok n={s.inputTokens} /> / <Tok n={s.cacheReadTokens} /> / <Tok n={s.outputTokens} />
        </span>
      ),
    },
    { key: "bytes", label: "Bytes", align: "right", render: (s) => <Bytes n={s.contentBytes} /> },
    {
      key: "time",
      label: "Time",
      align: "right",
      render: (s) => (
        <time title={fmtTime(s.createdAt)} dateTime={s.createdAt ? new Date(s.createdAt).toISOString() : undefined}>
          {fmtClock(s.createdAt)}
        </time>
      ),
    },
  ];
}

export function StepsTab({
  bridge,
  convId,
  convKnown,
  workspace,
  stateError,
  onRetryState,
}: {
  bridge: Bridge;
  convId: string;
  convKnown: boolean;
  workspace: string;
  stateError?: string;
  onRetryState: () => Promise<CallResult<unknown>>;
}) {
  if (!convId) {
    if (!convKnown) return <Skeleton lines={4} />;
    if (stateError) return <ErrorBox error={stateError} onRetry={onRetryState} />;
    return (
      <Empty testId="steps">
        No Antigravity conversation is active for this workspace yet; its transcript steps appear here after the first hook event.
      </Empty>
    );
  }
  return <StepsPage key={convId} bridge={bridge} convId={convId} workspace={workspace} />;
}

function StepsPage({ bridge, convId, workspace }: { bridge: Bridge; convId: string; workspace: string }) {
  const pages = useCursorPages(bridge, `steps-page:${convId}`);
  const q = useTool<TranscriptPage>("app_transcript_page", { conversation_id: convId, cursor: pages.cursor, limit: LIMIT }, { skip: !pages.restored });
  const steps = list(q.data?.steps);
  const nextCursor = q.data?.nextCursor ?? "";
  const total = q.data?.total;

  return (
    <div className="x-col">
      <Toolbar>
        <span className="x-grow x-muted x-small">{total != null ? `${plural(total, "step")} in the transcript` : "Transcript steps"}</span>
        <Button testId="action-refresh-steps" onClick={q.reload} disabled={!pages.restored}>
          Refresh
        </Button>
      </Toolbar>
      <ErrorBox error={q.error} onRetry={q.reload} />
      {!q.data ? (
        q.error ? null : <Skeleton lines={5} />
      ) : (
        <div className={q.loading ? "sp-stale" : undefined} aria-busy={q.loading || undefined}>
          <Table<TranscriptStep>
            testId="steps"
            columns={columns(workspace)}
            rows={steps}
            rowKey={(s) => String(s.step)}
            empty={
              pages.page > 0 ? (
                <span>
                  No steps on this page.{" "}
                  <Button kind="ghost" testId="action-first-page-steps" onClick={pages.first}>
                    First page
                  </Button>
                </span>
              ) : (
                "The transcript has no steps yet."
              )
            }
          />
          <Pager {...pagerProps(pages, LIMIT, steps.length, nextCursor, total)} />
        </div>
      )}
    </div>
  );
}
