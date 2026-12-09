// System status: daemon process and counters, sandbox capability and
// profile (app_state, loaded by the shell), language servers
// (app_lsp_status) and the daemon log, paged newest first with a minimum
// level (app_logs_page).
import { Skeleton, useBridge, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { fmtBytes, fmtTime, plural, shortId } from "@shared/format";
import { Badge, Button, Bytes, ErrorBox, KV, Mono, Notice, Section, Select, Table, Toolbar, type Column, type Tone } from "@shared/ui";
import { AgoIso, AgoMs, CursorPager, FIRST_PAGE, currentCursor, fmtClock, fmtInt, fmtUptime, isoMs, useDash, useRefresh, type CursorStack } from "../lib";
import type { AppStateData, LogEntry, LogLevel, LogsPageData, LSPConfigured, LSPServer, LSPStatusData } from "../types";

const LOG_PAGE = 50;
const LEVELS: LogLevel[] = ["debug", "info", "warn", "error"];

interface LogsView {
  level: LogLevel;
  cursors: CursorStack;
}

const INITIAL_LOGS: LogsView = { level: "info", cursors: FIRST_PAGE };

function levelTone(l: string): Tone {
  switch (l.toUpperCase()) {
    case "ERROR":
      return "danger";
    case "WARN":
    case "WARNING":
      return "warn";
    case "DEBUG":
      return "neutral";
    default:
      return "info";
  }
}

function serverTone(s: string): Tone {
  switch (s) {
    case "running":
      return "ok";
    case "starting":
      return "info";
    case "failed":
      return "danger";
    default:
      return "neutral";
  }
}

function YesNo({ v, yes = "yes", no = "no", warnNo }: { v: boolean | undefined; yes?: string; no?: string; warnNo?: boolean }) {
  if (v === undefined) return <span className="x-faint">—</span>;
  return <Badge tone={v ? "ok" : warnNo ? "warn" : "neutral"}>{v ? yes : no}</Badge>;
}

export function SystemTab() {
  const bridge = useBridge();
  const { appState } = useDash();
  const lsp = useTool<LSPStatusData>("app_lsp_status", {});
  const [logsView, setLogsView, logsRestored] = usePersistent<LogsView>(bridge, "system:logs", INITIAL_LOGS);
  const level: LogLevel = LEVELS.includes(logsView.level) ? logsView.level : "info";
  const cursor = currentCursor(logsView.cursors);
  const logs = useTool<LogsPageData>("app_logs_page", { level, limit: LOG_PAGE, ...(cursor ? { cursor } : {}) }, { skip: !logsRestored });
  useRefresh(() => Promise.all([appState.reload(), lsp.reload(), logs.reload()]));

  return (
    <div className="x-col">
      <Section title="Daemon">
        <ErrorBox error={appState.error} onRetry={appState.reload} />
        {appState.data ? <DaemonInfo s={appState.data} /> : appState.error ? null : <Skeleton lines={5} />}
      </Section>

      <Section title="Language servers">
        <ErrorBox error={lsp.error} onRetry={lsp.reload} />
        {lsp.data ? <LSPInfo d={lsp.data} /> : lsp.error ? null : <Skeleton lines={3} />}
      </Section>

      <Section title="Daemon log">
        <Toolbar>
          <Select<LogLevel>
            label="Minimum level"
            value={level}
            options={LEVELS.map((l) => ({ value: l, label: l }))}
            onChange={(v) => setLogsView({ level: v, cursors: FIRST_PAGE })}
          />
          {logs.data?.path ? (
            <span className="x-muted x-small dash-toolbar-note x-ellipsis" title={logs.data.path}>
              {logs.data.path}
            </span>
          ) : null}
          {logs.loading && logs.data ? <span className="x-spin" aria-label="Loading" /> : null}
        </Toolbar>
        <ErrorBox error={logs.error} onRetry={logs.reload} />
        {logs.data?.expired ? (
          <Notice tone="warn">
            <div className="x-row">
              <span className="x-grow">The log rotated past this page.</span>
              <Button kind="ghost" onClick={() => setLogsView((v) => ({ ...v, cursors: FIRST_PAGE }))}>
                Start from the newest
              </Button>
            </div>
          </Notice>
        ) : null}
        {logs.data ? (
          <>
            <LogTable entries={logs.data.entries ?? []} level={level} />
            <CursorPager
              stack={logsView.cursors}
              limit={LOG_PAGE}
              count={logs.data.entries?.length ?? 0}
              next={logs.data.nextCursor}
              onChange={(cursors) => setLogsView((v) => ({ ...v, cursors }))}
            />
          </>
        ) : logs.error ? null : (
          <Skeleton lines={4} />
        )}
      </Section>
    </div>
  );
}

function DaemonInfo({ s }: { s: AppStateData }) {
  const d = s.daemon;
  const sb = s.sandbox;
  const requests = Object.entries(d.requests ?? {}).sort((a, b) => b[1] - a[1]);
  const totalRequests = requests.reduce((n, [, v]) => n + v, 0);
  return (
    <div className="x-col" data-testid="system-daemon">
      <div className="x-grid dash-stats">
        <div className="x-card dash-stat">
          <div className="x-stat-value">{d.version || "—"}</div>
          <div className="x-stat-label">version · protocol {d.protocolVersion}</div>
        </div>
        <div className="x-card dash-stat">
          <div className="x-stat-value x-num">{fmtUptime(d.uptimeSec)}</div>
          <div className="x-stat-label">uptime · pid {d.pid}</div>
        </div>
        <div className="x-card dash-stat">
          <div className="x-stat-value">
            <Bytes n={d.rssBytes} />
          </div>
          <div className="x-stat-label">RSS · heap {fmtBytes(d.heapBytes)}</div>
        </div>
        <div className="x-card dash-stat">
          <div className="x-stat-value x-num">{fmtInt(totalRequests)}</div>
          <div className="x-stat-label">requests served</div>
        </div>
      </div>
      <div className="dash-split">
        <KV
          items={[
            ["Started", d.startedAt ? <span title={fmtTime(d.startedAt)}>{fmtTime(d.startedAt)}</span> : undefined],
            ["Last activity", <AgoMs ms={d.lastActivity} />],
            ["Goroutines", <span className="x-num">{fmtInt(d.goroutines)}</span>],
            ["Background jobs", <span className="x-num">{fmtInt(d.jobs)}</span>],
            ["Active conversations", <span className="x-num">{fmtInt(d.conversations)}</span>],
            ["Language servers", <span className="x-num">{fmtInt(d.lspServers)}</span>],
            ["Endpoint", <Mono>{d.endpoint}</Mono>],
            ["Data dir", <Mono>{d.dataDir}</Mono>],
          ]}
        />
        <KV
          items={[
            [
              "Sandbox",
              <span className="x-row">
                <Badge tone={sb.Available ? "ok" : "danger"}>{sb.Available ? "available" : "unavailable"}</Badge>
                <Mono>{sb.Mechanism || "none"}</Mono>
                <span className="x-muted x-small">{sb.Platform}</span>
              </span>,
            ],
            ["Network isolation", <YesNo v={sb.Network} warnNo />],
            ["Hides deny_read paths", <YesNo v={sb.ReadDeny} warnNo />],
            ["Read-only subpaths", <YesNo v={sb.WriteDeny} warnNo />],
            ["Nested in a host sandbox", <YesNo v={sb.Nested} />],
            ["Detail", sb.Detail || undefined],
            [
              "Profile",
              s.profile ? (
                <span className="x-row">
                  <Badge tone="info">{s.profile.profile || "default"}</Badge>
                  <span className="x-muted x-small">from {s.profile.source}</span>
                  {s.profile.available?.length ? <span className="x-faint x-small">of {s.profile.available.join(", ")}</span> : null}
                </span>
              ) : undefined,
            ],
            [
              "Conversation",
              s.conversation ? (
                <span>
                  <Mono title={s.conversation.id}>{shortId(s.conversation.id, 16)}</Mono>{" "}
                  <span className="x-muted x-small">
                    turn {s.conversation.turn}
                    {s.conversation.model ? ` · ${s.conversation.model}` : ""} · seen <AgoMs ms={s.conversation.lastSeen} />
                  </span>
                  {s.conversation.worktree ? (
                    <div className="x-small">
                      worker in <Mono>{s.conversation.worktree}</Mono>
                    </div>
                  ) : null}
                </span>
              ) : (
                <span className="x-faint">none</span>
              ),
            ],
          ]}
        />
      </div>
      {requests.length ? (
        <div>
          <div className="x-small x-muted">Requests by method since start</div>
          <ul className="dash-counts dash-requests" data-testid="system-requests">
            {requests.map(([m, n]) => (
              <li key={m}>
                <code className="x-mono">{m}</code>
                <span className="x-num x-muted">{fmtInt(n)}</span>
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </div>
  );
}

function LSPInfo({ d }: { d: LSPStatusData }) {
  const configured = d.configured ?? [];
  const servers = d.servers ?? [];
  const cfgCols: Column<LSPConfigured>[] = [
    { key: "lang", label: "Language", render: (c) => <strong>{c.language}</strong> },
    {
      key: "installed",
      label: "Installed",
      render: (c) =>
        c.disabled ? <Badge>disabled</Badge> : <Badge tone={c.installed ? "ok" : "warn"}>{c.installed ? "installed" : "not found"}</Badge>,
    },
    { key: "cmd", label: "Command", render: (c) => <Mono>{(c.command ?? []).join(" ") || "—"}</Mono> },
    { key: "path", label: "Path", render: (c) => (c.path ? <Mono>{c.path}</Mono> : <span className="x-faint">not on PATH</span>) },
    { key: "ext", label: "Extensions", render: (c) => <span className="x-small x-muted">{(c.extensions ?? []).join(" ")}</span> },
  ];
  const srvCols: Column<LSPServer>[] = [
    { key: "lang", label: "Language", render: (s) => <strong>{s.Language}</strong> },
    { key: "state", label: "State", render: (s) => <Badge tone={serverTone(s.State)}>{s.State}</Badge> },
    { key: "pid", label: "PID", align: "right", render: (s) => <span className="x-num">{s.PID || "—"}</span> },
    { key: "root", label: "Root", render: (s) => <Mono>{s.Root}</Mono> },
    { key: "docs", label: "Open docs", align: "right", render: (s) => <span className="x-num">{fmtInt(s.OpenDocs)}</span> },
    { key: "diag", label: "Diagnostics", align: "right", render: (s) => <span className="x-num">{fmtInt(s.Diagnostics)}</span> },
    { key: "started", label: "Started", render: (s) => <AgoIso iso={s.StartedAt} /> },
    { key: "used", label: "Last used", render: (s) => <AgoIso iso={s.LastUsed} /> },
  ];
  return (
    <div className="x-col" data-testid="system-lsp">
      <div className="x-row x-small">
        <Badge tone={d.enabled ? "ok" : "neutral"}>{d.enabled ? "code intelligence on" : "code intelligence off"}</Badge>
        {d.workspaceEnabled !== undefined ? (
          <Badge tone={d.workspaceEnabled ? "ok" : "warn"}>{d.workspaceEnabled ? "on for this workspace" : "off for this workspace"}</Badge>
        ) : null}
        <span className="x-muted x-num">
          up to {plural(d.maxServers, "server")} · idle servers stop after {d.idleTTL}
        </span>
      </div>
      <Table testId="lsp-configured" columns={cfgCols} rows={configured} rowKey={(c) => c.language} empty="No language servers configured ([code_intel.servers])." />
      <h4>Running</h4>
      <Table
        testId="lsp-servers"
        columns={srvCols}
        rows={servers}
        rowKey={(s) => `${s.Language}:${s.Root}`}
        empty="No language server is running; one starts on the first code-intelligence call for its language."
      />
    </div>
  );
}

function LogTable({ entries, level }: { entries: LogEntry[]; level: LogLevel }) {
  const rows = entries.map((e, i) => ({ ...e, seq: i }));
  const cols: Column<LogEntry & { seq: number }>[] = [
    {
      key: "time",
      label: "Time",
      width: "160px",
      render: (e) => {
        const ms = isoMs(e.time);
        return (
          <time className="x-num x-small" dateTime={e.time} title={e.time}>
            {ms ? fmtClock(ms) : e.time || "—"}
          </time>
        );
      },
    },
    { key: "level", label: "Level", width: "64px", render: (e) => (e.level ? <Badge tone={levelTone(e.level)}>{e.level.toLowerCase()}</Badge> : null) },
    {
      key: "msg",
      label: "Message",
      render: (e) =>
        e.raw ? (
          <code className="x-mono x-small">{e.raw}</code>
        ) : (
          <div>
            <div>{e.msg}</div>
            {e.attrs && Object.keys(e.attrs).length ? (
              <div className="dash-attrs x-mono x-small">
                {Object.entries(e.attrs).map(([k, v]) => (
                  <span key={k}>
                    <span className="x-faint">{k}=</span>
                    {typeof v === "string" ? v : JSON.stringify(v)}
                  </span>
                ))}
              </div>
            ) : null}
          </div>
        ),
    },
  ];
  return (
    <Table
      testId="logs"
      columns={cols}
      rows={rows}
      rowKey={(e) => `${e.seq}:${e.time}`}
      empty={`No log entries at ${level} or above.`}
    />
  );
}
