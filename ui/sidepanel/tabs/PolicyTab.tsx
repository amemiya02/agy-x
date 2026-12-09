import { Fragment, useCallback } from "react";
import { Skeleton, useTool } from "@shared/boot";
import type { Bridge } from "@shared/bridge";
import { usePersistent } from "@shared/persist";
import { Ago, Badge, Button, Empty, ErrorBox, KV, Mono, Pager, Select, Toolbar, decisionTone } from "@shared/ui";
import { fmtTime, shortId } from "@shared/format";
import type { PolicyAuditPage, PolicyAuditRow } from "../types";
import { list, pagerProps, relPath, useCursorPages } from "../util";

const LIMIT = 50;
/** Expanded rows remembered per workspace. */
const MAX_EXPANDED = 200;

type Scope = "conversation" | "workspace";

const DECISION_LABELS: Record<string, string> = {
  allow: "allow",
  ask: "ask",
  force_ask: "must ask",
  deny: "deny",
};

export function PolicyTab({ bridge, workspace, workspaceKnown, convId }: { bridge: Bridge; workspace: string; workspaceKnown: boolean; convId: string }) {
  if (!workspaceKnown) return <Skeleton lines={4} />;
  return <Policy key={workspace} bridge={bridge} workspace={workspace} convId={convId} />;
}

function Policy({ bridge, workspace, convId }: { bridge: Bridge; workspace: string; convId: string }) {
  const [rawScope, setScope, scopeRestored] = usePersistent<Scope>(bridge, `policy-scope:${workspace}`, "conversation");
  const scope: Scope = rawScope === "workspace" || !convId ? "workspace" : "conversation";
  const [rawExpanded, setExpanded] = usePersistent<number[]>(bridge, `policy-expanded:${workspace}`, []);
  const expanded = new Set(Array.isArray(rawExpanded) ? rawExpanded.filter((n) => typeof n === "number") : []);
  if (!scopeRestored) return <Skeleton lines={4} />;
  return (
    <PolicyPage
      key={`${scope}:${scope === "conversation" ? convId : ""}`}
      bridge={bridge}
      workspace={workspace}
      convId={convId}
      scope={scope}
      onScope={setScope}
      expanded={expanded}
      setExpanded={setExpanded}
    />
  );
}

function PolicyPage({
  bridge,
  workspace,
  convId,
  scope,
  onScope,
  expanded,
  setExpanded,
}: {
  bridge: Bridge;
  workspace: string;
  convId: string;
  scope: Scope;
  onScope: (s: Scope) => void;
  expanded: ReadonlySet<number>;
  setExpanded: (next: (prev: number[]) => number[]) => void;
}) {
  const pages = useCursorPages(bridge, `policy-page:${workspace}:${scope === "conversation" ? convId : "*"}`);
  const args: Record<string, unknown> = { cursor: pages.cursor, limit: LIMIT };
  if (scope === "conversation") args.conversation_id = convId;
  const q = useTool<PolicyAuditPage>("app_policy_audit", args, { skip: !pages.restored });
  const rows = list(q.data?.items);
  const nextCursor = q.data?.nextCursor ?? "";

  const toggle = useCallback(
    (id: number) =>
      setExpanded((prev) => {
        const cur = Array.isArray(prev) ? prev.filter((n) => typeof n === "number") : [];
        if (cur.includes(id)) return cur.filter((n) => n !== id);
        return [...cur, id].slice(-MAX_EXPANDED);
      }),
    [setExpanded],
  );

  const scopeOptions: Array<{ value: Scope; label: string }> = convId
    ? [
        { value: "conversation", label: "This conversation" },
        { value: "workspace", label: "Whole workspace" },
      ]
    : [{ value: "workspace", label: "Whole workspace" }];

  return (
    <div className="x-col">
      <Toolbar>
        <Select<Scope> label="Decisions from" value={scope} options={scopeOptions} onChange={onScope} />
        <span className="x-grow" />
        <Button testId="action-refresh-policy" onClick={q.reload} disabled={!pages.restored}>
          Refresh
        </Button>
      </Toolbar>
      <ErrorBox error={q.error} onRetry={q.reload} />
      {!q.data ? (
        q.error ? null : <Skeleton lines={5} />
      ) : rows.length === 0 ? (
        <Empty testId="policy">
          {pages.page > 0 ? (
            <span>
              No decisions on this page.{" "}
              <Button kind="ghost" testId="action-first-page-policy" onClick={pages.first}>
                First page
              </Button>
            </span>
          ) : scope === "conversation" ? (
            "No policy decisions recorded for this conversation yet."
          ) : (
            "No policy decisions recorded for this workspace yet."
          )}
        </Empty>
      ) : (
        <div className={q.loading ? "sp-stale" : undefined} aria-busy={q.loading || undefined}>
          <div className="x-table-wrap" data-testid="table-policy">
            <table className="x-table sp-fixed">
              <colgroup>
                <col style={{ width: "28px" }} />
                <col style={{ width: "86px" }} />
                <col />
                <col style={{ width: "30%" }} />
                <col style={{ width: "72px" }} />
              </colgroup>
              <thead>
                <tr>
                  <th>
                    <span className="sp-sr">Details</span>
                  </th>
                  <th>Decision</th>
                  <th>Subject</th>
                  <th>Rule</th>
                  <th style={{ textAlign: "right" }}>Time</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r) => (
                  <PolicyRow key={r.id} r={r} open={expanded.has(r.id)} onToggle={toggle} workspace={workspace} showConversation={scope === "workspace"} />
                ))}
              </tbody>
            </table>
          </div>
          <Pager {...pagerProps(pages, LIMIT, rows.length, nextCursor)} />
        </div>
      )}
    </div>
  );
}

function PolicyRow({
  r,
  open,
  onToggle,
  workspace,
  showConversation,
}: {
  r: PolicyAuditRow;
  open: boolean;
  onToggle: (id: number) => void;
  workspace: string;
  showConversation: boolean;
}) {
  const detailId = `policy-detail-${r.id}`;
  const subject = relPath(r.subject, workspace);
  return (
    <Fragment>
      <tr className={open ? "x-clickable sp-row-open" : "x-clickable"} onClick={() => onToggle(r.id)}>
        <td>
          <button
            type="button"
            className="sp-toggle"
            aria-expanded={open}
            aria-controls={open ? detailId : undefined}
            aria-label={`${open ? "Hide" : "Show"} details of decision ${r.id}`}
            data-testid={`action-expand-policy-${r.id}`}
            onClick={(e) => {
              e.stopPropagation();
              onToggle(r.id);
            }}
          >
            <span aria-hidden="true">{open ? "▾" : "▸"}</span>
          </button>
        </td>
        <td>
          <Badge tone={decisionTone(r.decision)} title={r.decision}>
            {DECISION_LABELS[r.decision] ?? r.decision}
          </Badge>
        </td>
        <td>
          <div className="sp-mono x-ellipsis" title={r.subject}>
            {subject || <span className="x-faint">—</span>}
          </div>
          <div className="sp-sub x-ellipsis">{r.tool}</div>
        </td>
        <td>
          <div className="sp-mono x-ellipsis" title={r.ruleId}>
            {r.ruleId || "—"}
          </div>
          <div className="sp-sub x-ellipsis" title={r.wrapped ? "The command ran inside the OS sandbox" : undefined}>
            {r.sandboxMode || "no sandbox"}
            {r.wrapped ? " · sandboxed" : ""}
          </div>
        </td>
        <td style={{ textAlign: "right" }}>
          <Ago ms={r.createdAt} />
        </td>
      </tr>
      {open ? (
        <tr id={detailId} className="sp-detail-row">
          <td />
          <td colSpan={4}>
            <KV
              items={[
                ["Reason", <span key="reason" className="sp-wrap">{r.reason || "—"}</span>],
                ["Subject", <Mono key="subject">{r.subject || "—"}</Mono>],
                ["Tool", <Mono key="tool">{r.tool}</Mono>],
                ["Rule", <Mono key="rule">{r.ruleId || "—"}</Mono>],
                ["Profile", r.profile],
                ["Sandbox", `${r.sandboxMode || "none"}${r.wrapped ? ", ran inside the OS sandbox" : ", not wrapped"}`],
                ["Time", fmtTime(r.createdAt)],
                ["Conversation", showConversation && r.conversationId ? <Mono key="conv" title={r.conversationId}>{shortId(r.conversationId, 16)}</Mono> : undefined],
                ["Audit id", r.id],
              ]}
            />
          </td>
        </tr>
      ) : null}
    </Fragment>
  );
}
