// Token analytics across sessions (app_analytics {days}): totals, a daily
// table with inline CSS bars, per model / conversation / workspace tables,
// hook latency percentiles, policy decisions and gate outcomes.
import { Skeleton, useBridge, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { clampText, fmtDuration, fmtPct, fmtTime, fmtTokens, shortId } from "@shared/format";
import { Badge, ErrorBox, Mono, Section, Select, Table, Toolbar, decisionTone, type Column, type Tone } from "@shared/ui";
import { AgoMs, Stat, checkTone, fmtInt, useRefresh } from "../lib";
import type { AnalyticsData, ConversationRow, DailyRow, HookLatency, ModelRow, TokenTotals, WorkspaceRow } from "../types";

const WINDOWS = ["7", "30", "90"] as const;
type DaysOpt = (typeof WINDOWS)[number];

function Tokens({ n }: { n: number }) {
  return (
    <span className="x-num" title={`${fmtInt(n)} tokens`}>
      {fmtTokens(n)}
    </span>
  );
}

/** Bar is a CSS-only proportion bar; part (≤ value) is drawn darker. */
function Bar({ value, max, part, tone = "info", label }: { value: number; max: number; part?: number; tone?: Tone; label: string }) {
  const w = max > 0 ? Math.max(0, Math.min(1, value / max)) : 0;
  const p = value > 0 && part !== undefined ? Math.max(0, Math.min(1, part / value)) : 0;
  return (
    <span className="dash-bar" role="img" aria-label={label}>
      <span className={`dash-bar-fill dash-bar-${tone}${part !== undefined ? " dash-bar-split" : ""}`} style={{ width: `${(w * 100).toFixed(1)}%` }}>
        {part !== undefined ? <span className="dash-bar-part" style={{ width: `${(p * 100).toFixed(1)}%` }} /> : null}
      </span>
    </span>
  );
}

function hitTone(r: number, input: number): Tone {
  if (input === 0) return "neutral";
  if (r >= 0.6) return "ok";
  if (r >= 0.3) return "info";
  return "warn";
}

function Hit({ t }: { t: TokenTotals }) {
  return t.inputTokens > 0 ? <Badge tone={hitTone(t.cacheHitRatio, t.inputTokens)}>{fmtPct(t.cacheHitRatio)}</Badge> : <span className="x-faint">—</span>;
}

/** tokenColumns are the shared token columns of every breakdown table. */
function tokenColumns<T extends TokenTotals>(): Column<T>[] {
  return [
    { key: "in", label: "Input", align: "right", render: (r) => <Tokens n={r.inputTokens} /> },
    { key: "cached", label: "Cached", align: "right", render: (r) => <Tokens n={r.cacheReadTokens} /> },
    { key: "out", label: "Output", align: "right", render: (r) => <Tokens n={r.outputTokens} /> },
    { key: "hit", label: "Cache hit", align: "right", render: (r) => <Hit t={r} /> },
  ];
}

export function AnalyticsTab() {
  const bridge = useBridge();
  const [win, setWin, restored] = usePersistent<DaysOpt>(bridge, "analytics:days", "30");
  const days: DaysOpt = (WINDOWS as readonly string[]).includes(win) ? win : "30";
  const a = useTool<AnalyticsData>("app_analytics", { days: Number(days) }, { skip: !restored });
  useRefresh(() => a.reload());
  const d = a.data;

  return (
    <div className="x-col">
      <Toolbar>
        <Select<DaysOpt>
          label="Window"
          value={days}
          options={WINDOWS.map((w) => ({ value: w, label: `Last ${w} days` }))}
          onChange={setWin}
        />
        {d ? (
          <span className="x-muted x-small dash-toolbar-note">
            since {fmtTime(d.since)}
            {d.workspace ? (
              <>
                {" "}
                · <span title={d.workspace}>this workspace</span>
              </>
            ) : (
              " · all workspaces"
            )}
          </span>
        ) : null}
        {a.loading && d ? <span className="x-spin" aria-label="Loading" /> : null}
      </Toolbar>
      <ErrorBox error={a.error} onRetry={a.reload} />
      {!d ? a.error ? null : <Skeleton lines={6} /> : <AnalyticsBody d={d} />}
    </div>
  );
}

function AnalyticsBody({ d }: { d: AnalyticsData }) {
  const t = d.totals;
  const daily = d.daily ?? [];
  const maxIn = Math.max(0, ...daily.map((r) => r.inputTokens));
  const maxOut = Math.max(0, ...daily.map((r) => r.outputTokens));
  const decisions = Object.entries(d.policyDecisions ?? {}).sort((x, y) => y[1] - x[1]);
  const gates = Object.entries(d.gateRuns ?? {}).sort((x, y) => y[1] - x[1]);

  const dailyCols: Column<DailyRow>[] = [
    { key: "day", label: "Day", render: (r) => <span className="x-num">{r.day}</span> },
    { key: "turns", label: "Turns", align: "right", render: (r) => <span className="x-num">{fmtInt(r.turns)}</span> },
    { key: "convs", label: "Conv.", align: "right", render: (r) => <span className="x-num">{fmtInt(r.conversations)}</span> },
    {
      key: "inbar",
      label: "Input (cached part darker)",
      width: "34%",
      render: (r) => (
        <span className="dash-bar-cell">
          <Bar value={r.inputTokens} max={maxIn} part={r.cacheReadTokens} label={`${fmtInt(r.inputTokens)} input tokens, ${fmtInt(r.cacheReadTokens)} cached`} />
          <Tokens n={r.inputTokens} />
        </span>
      ),
    },
    {
      key: "outbar",
      label: "Output",
      width: "22%",
      render: (r) => (
        <span className="dash-bar-cell">
          <Bar value={r.outputTokens} max={maxOut} tone="ok" label={`${fmtInt(r.outputTokens)} output tokens`} />
          <Tokens n={r.outputTokens} />
        </span>
      ),
    },
    { key: "hit", label: "Cache hit", align: "right", render: (r) => <Hit t={r} /> },
  ];

  const modelCols: Column<ModelRow>[] = [
    { key: "model", label: "Model", render: (r) => <Mono>{r.model}</Mono> },
    { key: "turns", label: "Responses", align: "right", render: (r) => <span className="x-num">{fmtInt(r.turns)}</span> },
    { key: "convs", label: "Conv.", align: "right", render: (r) => <span className="x-num">{fmtInt(r.conversations)}</span> },
    ...tokenColumns<ModelRow>(),
  ];

  const convCols: Column<ConversationRow>[] = [
    {
      key: "title",
      label: "Conversation",
      render: (r) => (
        <div className="dash-conv">
          <div className="x-ellipsis" title={r.title || undefined}>
            {r.title ? clampText(r.title, 120) : <span className="x-faint">untitled</span>}
          </div>
          <code className="x-mono x-faint" title={r.id}>
            {shortId(r.id, 16)}
          </code>
        </div>
      ),
    },
    { key: "model", label: "Model", render: (r) => (r.model ? <Mono>{r.model}</Mono> : <span className="x-faint">—</span>) },
    { key: "turns", label: "Turns", align: "right", render: (r) => <span className="x-num">{fmtInt(r.turns)}</span> },
    ...tokenColumns<ConversationRow>(),
    { key: "seen", label: "Last seen", render: (r) => <AgoMs ms={r.lastSeen} /> },
  ];

  const wsCols: Column<WorkspaceRow>[] = [
    {
      key: "ws",
      label: "Workspace",
      render: (r) => (
        <span className="x-row">
          <Mono>{r.workspace || "(none)"}</Mono>
          {r.workspace && r.workspace === d.workspace ? <Badge tone="info">this</Badge> : null}
        </span>
      ),
    },
    { key: "turns", label: "Turns", align: "right", render: (r) => <span className="x-num">{fmtInt(r.turns)}</span> },
    { key: "convs", label: "Conv.", align: "right", render: (r) => <span className="x-num">{fmtInt(r.conversations)}</span> },
    ...tokenColumns<WorkspaceRow>(),
  ];

  const hookCols: Column<HookLatency>[] = [
    { key: "event", label: "Hook event", render: (r) => <Mono>{r.event}</Mono> },
    { key: "count", label: "Calls", align: "right", render: (r) => <span className="x-num">{fmtInt(r.count)}</span> },
    { key: "p50", label: "p50", align: "right", render: (r) => <span className="x-num">{fmtDuration(r.p50Ms)}</span> },
    { key: "p95", label: "p95", align: "right", render: (r) => <span className="x-num">{fmtDuration(r.p95Ms)}</span> },
    { key: "p99", label: "p99", align: "right", render: (r) => <span className="x-num">{fmtDuration(r.p99Ms)}</span> },
    { key: "max", label: "Max", align: "right", render: (r) => <span className="x-num">{fmtDuration(r.maxMs)}</span> },
  ];

  return (
    <>
      <div className="x-grid dash-stats" data-testid="stats-analytics">
        <Stat label="Turns" value={fmtInt(t.turns)} />
        <Stat label="Conversations" value={fmtInt(t.conversations)} />
        <Stat label="Input tokens" value={<Tokens n={t.inputTokens} />} hint="includes cached" />
        <Stat label="Cached tokens" value={<Tokens n={t.cacheReadTokens} />} hint="cache reads" />
        <Stat label="Output tokens" value={<Tokens n={t.outputTokens} />} />
        <Stat label="Cache hit ratio" value={t.inputTokens > 0 ? fmtPct(t.cacheHitRatio, 1) : "—"} hint="cached / input" />
      </div>

      <Section title={`Daily (${d.days} days)`}>
        <Table testId="analytics-daily" columns={dailyCols} rows={daily} rowKey={(r) => r.day} empty={`No turns recorded in the last ${d.days} days.`} />
      </Section>

      <Section title="By model">
        <Table testId="analytics-models" columns={modelCols} rows={d.models ?? []} rowKey={(r) => r.model} empty="No model responses recorded." />
      </Section>

      <Section title="Heaviest conversations">
        <Table testId="analytics-conversations" columns={convCols} rows={d.conversations ?? []} rowKey={(r) => r.id} empty="No conversations in this window." />
      </Section>

      <Section title="All workspaces">
        <Table testId="analytics-workspaces" columns={wsCols} rows={d.workspaces ?? []} rowKey={(r) => r.workspace} empty="No workspace activity in this window." />
      </Section>

      <Section title="Hook latency">
        <Table testId="analytics-hooks" columns={hookCols} rows={d.hookLatency ?? []} rowKey={(r) => r.event} empty="No hook events in this window." />
      </Section>

      <div className="dash-split">
        <Section title="Policy decisions">
          {decisions.length === 0 ? (
            <p className="x-muted x-small" data-testid="empty-analytics-decisions">
              No policy decisions in this window.
            </p>
          ) : (
            <ul className="dash-counts" data-testid="table-analytics-decisions">
              {decisions.map(([k, n]) => (
                <li key={k}>
                  <Badge tone={decisionTone(k)}>{k}</Badge>
                  <span className="x-num">{fmtInt(n)}</span>
                </li>
              ))}
            </ul>
          )}
        </Section>
        <Section title="Gate runs">
          {gates.length === 0 ? (
            <p className="x-muted x-small" data-testid="empty-analytics-gates">
              No gate runs in this window.
            </p>
          ) : (
            <ul className="dash-counts" data-testid="table-analytics-gates">
              {gates.map(([k, n]) => (
                <li key={k}>
                  <Badge tone={checkTone(k)}>{k}</Badge>
                  <span className="x-num">{fmtInt(n)}</span>
                </li>
              ))}
            </ul>
          )}
        </Section>
      </div>
    </>
  );
}
