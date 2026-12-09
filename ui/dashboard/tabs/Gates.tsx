// Quality gate history (app_gate_history) for the conversation the daemon
// resolves for this view: the circuit breaker state and the newest runs,
// each expandable to its per-check results and the report the model saw.
import { Fragment } from "react";
import { Skeleton, useBridge, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { fmtDuration, plural, shortId } from "@shared/format";
import { Badge, Button, Empty, ErrorBox, Mono, Notice, Toolbar, type Tone } from "@shared/ui";
import { AgoIso, GateChecks, checkTone, useRefresh, useTabCount } from "../lib";
import type { GateHistoryData, GateRun } from "../types";

const STEP = 20;
const MAX = 200;

interface GatesView {
  limit: number;
  /** expanded run ids */
  open: number[];
}

const INITIAL: GatesView = { limit: STEP, open: [] };

function circuitTone(s: string | undefined): Tone {
  switch (s) {
    case "closed":
      return "ok";
    case "released":
      return "warn";
    case "open":
      return "danger";
    default:
      return "neutral";
  }
}

const CIRCUIT_HINT: Record<string, string> = {
  closed: "Normal: a failing gate blocks the Stop and counts an attempt.",
  released: "A blocker report was issued; Stops pass until the next user turn.",
  open: "The circuit just tripped on repeated failures.",
};

export function GatesTab() {
  const bridge = useBridge();
  const [view, setView, restored] = usePersistent<GatesView>(bridge, "gates:view", INITIAL);
  const limit = Math.min(MAX, Math.max(STEP, view.limit || STEP));
  const h = useTool<GateHistoryData>("app_gate_history", { limit }, { skip: !restored });
  useRefresh(() => h.reload());
  const runs = h.data?.runs ?? [];
  useTabCount("gates", h.data ? runs.length : undefined);

  const isOpen = (id: number) => view.open.includes(id);
  const toggle = (id: number) =>
    setView((v) => ({ ...v, open: v.open.includes(id) ? v.open.filter((x) => x !== id) : [...v.open, id].slice(-50) }));

  return (
    <div className="x-col">
      <ErrorBox error={h.error} onRetry={h.reload} />
      {!h.data ? (
        h.error ? null : <Skeleton lines={4} />
      ) : !h.data.conversation ? (
        <Empty testId="gates">No conversation yet: gate runs are recorded per conversation when a turn stops.</Empty>
      ) : (
        <>
          <Toolbar>
            <div className="x-row" data-testid="gates-circuit">
              <span className="x-muted x-small">Circuit</span>
              <Badge tone={circuitTone(h.data.circuit)} title={CIRCUIT_HINT[h.data.circuit ?? ""]}>
                {h.data.circuit || "unknown"}
              </Badge>
              <span className="x-muted x-small x-num">{plural(h.data.attempt ?? 0, "failed attempt")} in this circuit</span>
            </div>
            <span className="x-grow" />
            <span className="x-muted x-small">
              conversation <Mono title={h.data.conversation}>{shortId(h.data.conversation, 16)}</Mono>
            </span>
            {h.loading ? <span className="x-spin" aria-label="Loading" /> : null}
          </Toolbar>
          {h.data.circuit && CIRCUIT_HINT[h.data.circuit] ? <p className="x-faint x-small dash-hint">{CIRCUIT_HINT[h.data.circuit]}</p> : null}
          {h.data.circuit === "released" ? (
            <Notice tone="warn">The gate gave up on this turn after repeated identical failures; the last blocker report is in the newest released run.</Notice>
          ) : null}
          {runs.length === 0 ? (
            <Empty testId="gates">No gate runs for this conversation yet.</Empty>
          ) : (
            <div className="x-table-wrap" data-testid="table-gates">
              <table className="x-table">
                <thead>
                  <tr>
                    <th style={{ width: 28 }}>
                      <span className="dash-sr">Expand</span>
                    </th>
                    <th>Run</th>
                    <th>Status</th>
                    <th style={{ textAlign: "right" }}>Attempt</th>
                    <th>Checks</th>
                    <th style={{ textAlign: "right" }}>Files</th>
                    <th style={{ textAlign: "right" }}>Duration</th>
                    <th>When</th>
                  </tr>
                </thead>
                <tbody>
                  {runs.map((r) => (
                    <RunRows key={r.id} run={r} open={isOpen(r.id)} onToggle={() => toggle(r.id)} />
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {runs.length >= limit && limit < MAX ? (
            <div className="x-pager">
              <Button kind="ghost" onClick={() => setView((v) => ({ ...v, limit: Math.min(MAX, limit + STEP) }))}>
                Show {Math.min(STEP, MAX - limit)} more
              </Button>
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}

function RunRows({ run: r, open, onToggle }: { run: GateRun; open: boolean; onToggle: () => void }) {
  const checks = r.checks ?? [];
  const failed = checks.filter((c) => c.status !== "pass" && c.status !== "skipped");
  return (
    <Fragment>
      <tr className={open ? "x-selected" : undefined}>
        <td>
          <button
            type="button"
            className="dash-toggle"
            aria-expanded={open}
            aria-label={`${open ? "Collapse" : "Expand"} gate run ${r.id}`}
            data-testid={`action-expand-gate-${r.id}`}
            onClick={onToggle}
          >
            <span aria-hidden="true">{open ? "▾" : "▸"}</span>
          </button>
        </td>
        <td className="x-num">#{r.id}</td>
        <td>
          <Badge tone={checkTone(r.status)}>{r.status}</Badge>
        </td>
        <td className="x-num" style={{ textAlign: "right" }}>
          {r.attempt}
        </td>
        <td>
          <span className="x-small" title={r.summary || undefined}>
            {checks.length === 0 ? (
              <span className="x-faint">none</span>
            ) : failed.length ? (
              <>
                <span className="dash-danger-text">{failed.map((c) => c.name).join(", ")}</span>
                <span className="x-faint"> of {checks.length}</span>
              </>
            ) : (
              <span className="x-muted">{checks.map((c) => c.name).join(", ")}</span>
            )}
          </span>
        </td>
        <td className="x-num" style={{ textAlign: "right" }} title={(r.files ?? []).join("\n") || undefined}>
          {r.files?.length ?? 0}
        </td>
        <td className="x-num" style={{ textAlign: "right" }}>
          {fmtDuration(r.duration_ms)}
        </td>
        <td>
          <AgoIso iso={r.created_at} />
        </td>
      </tr>
      {open ? (
        <tr className="dash-detail-row">
          <td />
          <td colSpan={7}>
            <div className="x-col" data-testid={`detail-gate-${r.id}`}>
              {r.summary ? <div className="x-small x-muted">{r.summary}</div> : null}
              <GateChecks checks={checks} />
              {r.files?.length ? (
                <div className="x-small">
                  <span className="x-muted">Files in scope: </span>
                  <span className="x-mono">{r.files.join(", ")}</span>
                </div>
              ) : null}
              {r.error_hash ? (
                <div className="x-small">
                  <span className="x-muted">Error hash </span>
                  <Mono>{r.error_hash}</Mono>
                  <span className="x-faint"> (identical failures share it; the circuit counts them)</span>
                </div>
              ) : null}
              {r.report ? (
                <div>
                  <div className="x-small x-muted">Report</div>
                  <pre className="x-pre x-small">{r.report}</pre>
                </div>
              ) : null}
            </div>
          </td>
        </tr>
      ) : null}
    </Fragment>
  );
}
