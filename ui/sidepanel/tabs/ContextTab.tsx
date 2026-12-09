import type { ReactNode } from "react";
import { Skeleton } from "@shared/boot";
import { Ago, Badge, Button, Bytes, Empty, ErrorBox, Meter, Mono, Notice, Section, StackBar, Table, Toolbar, type Column, type Tone } from "@shared/ui";
import { clampText, fmtDuration, fmtPct, fmtTokens, plural } from "@shared/format";
import type { XRayCacheBust, XRayOffender, XRayRepeat, XRayReport, XRaySlice, XRayTurn } from "../types";
import type { XRayState } from "../useXRay";
import { fmtClock, isoMs, list, nsToMs, relPath } from "../util";

/** Composition parts drawn in the bar; the rest is folded into "other". */
const BAR_PARTS = 5;

function budgetTone(pct: number): Tone {
  if (pct >= 85) return "danger";
  if (pct >= 60) return "warn";
  return "info";
}

const Tok = ({ n }: { n: number | undefined | null }) => (
  <span className="x-num" title={n != null ? `${n.toLocaleString("en-US")} tokens` : undefined}>
    {fmtTokens(n)}
  </span>
);

function Stat({ label, value, sub }: { label: string; value: ReactNode; sub?: ReactNode }) {
  return (
    <div className="x-card">
      <div className="x-stat-label">{label}</div>
      <div className="x-stat-value">{value}</div>
      {sub ? <div className="sp-stat-sub">{sub}</div> : null}
    </div>
  );
}

export function ContextTab({ xray, workspace }: { xray: XRayState; workspace: string }) {
  const r = xray.report;
  return (
    <div className="x-col">
      <Toolbar>
        <span className="x-grow x-muted x-small">
          {r && xray.at ? (
            <>
              Updated <Ago ms={xray.at} /> from {xray.source === "host" ? "x_context_xray" : "app_xray"}
            </>
          ) : xray.loading ? (
            "Loading the X-Ray ledger…"
          ) : null}
        </span>
        <Button testId="action-refresh" onClick={xray.refresh} title="Re-read the transcript ledger (app_xray)">
          Refresh
        </Button>
      </Toolbar>
      <ErrorBox error={xray.error} onRetry={xray.refresh} />
      {r ? (
        <Report r={r} note={xray.note} workspace={workspace} />
      ) : xray.noConversation ? (
        <Empty testId="context">
          No Antigravity conversation is active for this workspace yet. agy-x learns conversations from hook events: start a turn, then Refresh.
        </Empty>
      ) : xray.error ? null : (
        <Skeleton lines={5} />
      )}
    </div>
  );
}

function Report({ r, note, workspace }: { r: XRayReport; note?: string; workspace: string }) {
  const t = r.totals;
  const composition = [...list(r.composition)].sort((a, b) => b.tokens - a.tokens);
  const head = composition.slice(0, BAR_PARTS);
  const rest = composition.slice(BAR_PARTS);
  const parts = head.map((s) => ({ label: s.category, value: s.tokens }));
  if (rest.length > 0) parts.push({ label: `other (${rest.length})`, value: rest.reduce((a, s) => a + s.tokens, 0) });
  const suggestions = list(r.suggestions);
  const turns = [...list(r.recentTurns)].reverse();
  const busts = list(r.cacheBusts);
  const compactions = list(r.compactions);
  const hasWindow = r.contextWindow > 0;

  return (
    <>
      {note ? <Notice tone="info">{note}</Notice> : null}

      <Section title="Context budget">
        {hasWindow ? (
          <Meter value={r.lastInputTokens} max={r.contextWindow} tone={budgetTone(r.usedPct)} label="Context window used" />
        ) : null}
        <div className="sp-budget-line">
          <span>
            <strong>
              <Tok n={r.lastInputTokens} />
            </strong>
            {hasWindow ? (
              <>
                {" "}
                of <Tok n={r.contextWindow} /> tokens
              </>
            ) : (
              " tokens (context window unknown)"
            )}
          </span>
          {hasWindow ? <Badge tone={budgetTone(r.usedPct)}>{r.usedPct.toFixed(1)}% used</Badge> : null}
        </div>
        <div className="x-muted x-small">
          {plural(r.steps, "step")} · {plural(r.turns, "turn")}
          {r.liveFrom > 0 ? ` · live window from step ${r.liveFrom} (earlier steps were compacted away)` : ""}
        </div>
      </Section>

      <div className="x-grid sp-stats">
        <Stat label="Cache hit" value={fmtPct(r.cacheHitRatio)} sub="last 10 responses" />
        <Stat label="Responses" value={t.responses} sub={`${plural(t.userInputs, "user input")}`} />
        <Stat label="Tool calls" value={t.toolCalls} sub={t.toolErrors > 0 ? <span className="sp-danger">{t.toolErrors} failed</span> : "0 failed"} />
        <Stat label="Model time" value={fmtDuration(nsToMs(t.modelLatency))} sub="response start → first tool output" />
        <Stat label="Tool time" value={fmtDuration(nsToMs(t.toolLatency))} sub="wall clock with a tool running" />
        <Stat label="Baseline" value={<Tok n={t.baselineTokens} />} sub="system prompt, rules, tool schemas" />
        <Stat
          label="Tokens in / cached / out"
          value={
            <span className="sp-stat-triple">
              <Tok n={t.inputTokens} /> / <Tok n={t.cacheReadTokens} /> / <Tok n={t.outputTokens} />
            </span>
          }
          sub="whole conversation"
        />
        <Stat
          label="Cache busts"
          value={t.cacheBusts}
          sub={
            <>
              ~<Tok n={t.cacheBustTokens} /> tokens reprocessed · {plural(t.compactions, "compaction")}
            </>
          }
        />
      </div>

      {suggestions.length > 0 ? (
        <Section title="Suggestions">
          <ul className="sp-list" data-testid="list-suggestions">
            {suggestions.map((s, i) => (
              <li key={i}>{s}</li>
            ))}
          </ul>
        </Section>
      ) : null}

      <Section title="Composition (live window)">
        {parts.length > 0 ? <StackBar parts={parts} /> : null}
        <Table<XRaySlice>
          testId="composition"
          columns={compositionColumns}
          rows={composition}
          rowKey={(s) => s.category}
          empty="No context measured yet."
        />
      </Section>

      <Section title="Recent turns">
        <Table<XRayTurn> testId="turns" columns={turnColumns} rows={turns} rowKey={(x) => String(x.index)} empty="No completed turns yet." />
      </Section>

      <Section title="Repeated reads and commands">
        <Table<XRayRepeat>
          testId="repeats"
          columns={repeatColumns(workspace)}
          rows={list(r.repeats)}
          rowKey={(x) => `${x.kind}:${x.target}`}
          empty="Nothing was read or run twice in the live window."
        />
      </Section>

      <Section title="Heaviest offenders">
        <Table<XRayOffender>
          testId="offenders"
          columns={offenderColumns(workspace)}
          rows={list(r.offenders)}
          rowKey={(x) => `${x.step}:${x.kind}:${x.target ?? ""}`}
          empty="No step stands out in the live window."
        />
      </Section>

      {busts.length > 0 ? (
        <Section title={`Cache busts (${busts.length})`}>
          <Table<XRayCacheBust> testId="cache-busts" columns={bustColumns} rows={busts} rowKey={(b) => String(b.step)} />
        </Section>
      ) : null}

      {compactions.length > 0 ? (
        <Section title={`Host compactions (${compactions.length})`}>
          <p className="sp-p" data-testid="list-compactions">
            The host compacted the conversation at {compactions.length === 1 ? "step" : "steps"} {compactions.join(", ")}. Composition, repeats and
            offenders cover the steps after the last one.
          </p>
        </Section>
      ) : null}
    </>
  );
}

const compositionColumns: Column<XRaySlice>[] = [
  { key: "category", label: "Category", render: (s) => <span className="sp-wrap">{s.category}</span> },
  { key: "tokens", label: "Tokens", align: "right", render: (s) => <Tok n={s.tokens} /> },
  { key: "pct", label: "Share", align: "right", render: (s) => fmtPct(s.pct / 100, 1) },
  { key: "bytes", label: "Bytes", align: "right", render: (s) => (s.bytes > 0 ? <Bytes n={s.bytes} /> : <span className="x-faint">—</span>) },
  { key: "steps", label: "Steps", align: "right", render: (s) => s.steps },
];

function turnDuration(x: XRayTurn): number | undefined {
  const a = isoMs(x.startedAt);
  const b = isoMs(x.endedAt);
  return a != null && b != null && b >= a ? b - a : undefined;
}

const turnColumns: Column<XRayTurn>[] = [
  { key: "index", label: "Turn", align: "right", render: (x) => x.index },
  {
    key: "input",
    label: "Request",
    render: (x) => (
      <div className="sp-cell-text">
        <div className="sp-clamp" title={x.userInput}>
          {x.userInput ? clampText(x.userInput, 200) : <span className="x-faint">—</span>}
        </div>
        <div className="sp-sub">
          steps {x.firstStep}–{x.lastStep}
          {isoMs(x.startedAt) ? ` · ${fmtClock(isoMs(x.startedAt))}` : ""}
          {x.compactions ? ` · ${plural(x.compactions, "compaction")}` : ""}
        </div>
      </div>
    ),
  },
  { key: "steps", label: "Steps", align: "right", render: (x) => x.steps },
  {
    key: "tools",
    label: "Tools",
    align: "right",
    render: (x) => (
      <span>
        {x.toolCalls}
        {x.toolErrors > 0 ? <span className="sp-danger"> ({x.toolErrors} failed)</span> : null}
      </span>
    ),
  },
  { key: "in", label: "In", align: "right", render: (x) => <Tok n={x.inputTokens} /> },
  { key: "cached", label: "Cached", align: "right", render: (x) => <Tok n={x.cacheReadTokens} /> },
  { key: "out", label: "Out", align: "right", render: (x) => <Tok n={x.outputTokens} /> },
  { key: "model", label: "Model", align: "right", render: (x) => fmtDuration(nsToMs(x.modelLatency)) },
  { key: "toolTime", label: "Tool time", align: "right", render: (x) => fmtDuration(nsToMs(x.toolLatency)) },
  { key: "wall", label: "Wall", align: "right", render: (x) => fmtDuration(turnDuration(x)) },
];

function repeatColumns(ws: string): Column<XRayRepeat>[] {
  return [
    { key: "kind", label: "Kind", render: (x) => <Badge tone={x.kind === "command" ? "warn" : "info"}>{x.kind}</Badge> },
    {
      key: "target",
      label: "Target",
      render: (x) => (
        <div className="sp-cell-text">
          <Mono title={x.target}>{relPath(x.target, ws)}</Mono>
          <div className="sp-sub">steps {x.steps.join(", ")}</div>
        </div>
      ),
    },
    { key: "count", label: "Times", align: "right", render: (x) => `${x.count}×` },
    { key: "redundant", label: "Unchanged", align: "right", render: (x) => (x.redundant > 0 ? <span className="sp-warn">{x.redundant}</span> : 0) },
    { key: "tokens", label: "Wasted", align: "right", render: (x) => <Tok n={x.tokens} /> },
    { key: "bytes", label: "Bytes", align: "right", render: (x) => <Bytes n={x.bytes} /> },
  ];
}

const OFFENDER_LABELS: Record<string, string> = {
  large_read: "large read",
  verbose_command: "verbose command",
  large_output: "large output",
  large_args: "large arguments",
  repeated_read: "repeated read",
  repeated_command: "repeated command",
};

function offenderColumns(ws: string): Column<XRayOffender>[] {
  return [
    { key: "step", label: "Step", align: "right", render: (x) => <span title={`turn ${x.turn}`}>{x.step}</span> },
    {
      key: "kind",
      label: "Kind",
      render: (x) => <Badge tone={x.kind.startsWith("repeated") ? "warn" : "neutral"}>{OFFENDER_LABELS[x.kind] ?? x.kind.replace(/_/g, " ")}</Badge>,
    },
    {
      key: "target",
      label: "What",
      render: (x) => (
        <div className="sp-cell-text">
          {x.target ? <Mono title={x.target}>{relPath(x.target, ws)}</Mono> : <span className="x-faint">—</span>}
          <div className="sp-sub">
            {x.tool ?? ""}
            {x.count ? `${x.tool ? " · " : ""}${x.count}×` : ""}
            {x.note ? `${x.tool || x.count ? " · " : ""}${x.note}` : ""}
          </div>
        </div>
      ),
    },
    { key: "tokens", label: "Tokens", align: "right", render: (x) => <Tok n={x.tokens} /> },
    { key: "bytes", label: "Bytes", align: "right", render: (x) => <Bytes n={x.bytes} /> },
  ];
}

const bustColumns: Column<XRayCacheBust>[] = [
  { key: "step", label: "Step", align: "right", render: (b) => <span title={`turn ${b.turn}`}>{b.step}</span> },
  { key: "at", label: "When", render: (b) => <span title={b.at}>{fmtClock(isoMs(b.at))}</span> },
  { key: "reason", label: "Reason", render: (b) => <span className="sp-wrap">{b.reason}</span> },
  { key: "prompt", label: "Prompt", align: "right", render: (b) => <Tok n={b.promptTokens} /> },
  { key: "cached", label: "Cached", align: "right", render: (b) => <Tok n={b.cacheReadTokens} /> },
  { key: "lost", label: "Reprocessed", align: "right", render: (b) => <Tok n={b.lostTokens} /> },
];
