// The review column: the pending edits (undo per edit) and the validation
// result of the content the editor proposes.
import { Skeleton } from "@shared/boot";
import { Badge, Button, ConfirmButton, ErrorBox, Table, type Column } from "@shared/ui";
import { plural } from "@shared/format";
import { describeEdit, editKey, type EditContext } from "./edits";
import type { ValidationState } from "./hooks";
import type { ConfigEdit, ConfigIssue } from "./types";

export function PendingEdits({
  edits,
  ctx,
  locked,
  onUndo,
  onDiscard,
  tooLarge,
}: {
  edits: ConfigEdit[];
  ctx: EditContext;
  locked: boolean;
  onUndo: (index: number) => void;
  onDiscard: () => void;
  tooLarge: boolean;
}) {
  return (
    <section className="cv-panel" data-testid="pending-edits" aria-labelledby="cv-pending-title">
      <header className="x-section-head">
        <h3 id="cv-pending-title">
          Pending edits <span className="x-tab-count">{edits.length}</span>
        </h3>
        {edits.length ? (
          <ConfirmButton testId="action-discard" disabled={locked} confirm={`Discard ${plural(edits.length, "edit")}`} onConfirm={onDiscard}>
            Discard all
          </ConfirmButton>
        ) : null}
      </header>
      {edits.length ? (
        <ol className="cv-pending">
          {edits.map((e, i) => (
            <li key={editKey(e)}>
              <span className="cv-pending-n x-num">{i + 1}</span>
              <span className="x-grow cv-pending-text">{describeEdit(e, ctx)}</span>
              <Button kind="ghost" disabled={locked} testId={`action-undo-${i}`} title="Undo this edit" onClick={() => onUndo(i)}>
                Undo
              </Button>
            </li>
          ))}
        </ol>
      ) : (
        <p className="x-muted x-small cv-panel-empty">No pending edits. Changes you make in the visual editor are listed here for review before saving.</p>
      )}
      {tooLarge ? <p className="cv-note cv-note-warn">This draft is over 60 KiB, so it is not kept when the view closes. Save or discard it before closing.</p> : null}
    </section>
  );
}

export type Verdict =
  | { kind: "current" }
  | { kind: "pending" }
  | { kind: "ok"; warnings: number }
  | { kind: "invalid"; errors: number; warnings: number }
  | { kind: "failed"; error: string };

export function verdictOf(v: ValidationState, showsCurrent: boolean): Verdict {
  if (v.status === "error") return { kind: "failed", error: v.error ?? "Validation failed." };
  if (v.status === "done" && v.data) {
    const issues = v.data.issues ?? [];
    const errors = issues.filter((i) => i.severity === "error").length;
    const warnings = issues.length - errors;
    return v.data.valid && errors === 0 ? { kind: "ok", warnings } : { kind: "invalid", errors: Math.max(errors, 1), warnings };
  }
  return showsCurrent ? { kind: "current" } : { kind: "pending" };
}

function VerdictBadge({ verdict, running }: { verdict: Verdict; running: boolean }) {
  if (running) return <Badge tone="info">validating…</Badge>;
  switch (verdict.kind) {
    case "current":
      return <Badge>current file</Badge>;
    case "pending":
      return <Badge tone="info">waiting</Badge>;
    case "ok":
      return <Badge tone="ok">{verdict.warnings ? `valid, ${plural(verdict.warnings, "warning")}` : "valid"}</Badge>;
    case "invalid":
      return <Badge tone="danger">{plural(verdict.errors, "error")}</Badge>;
    case "failed":
      return <Badge tone="danger">not validated</Badge>;
  }
}

interface IssueRow extends ConfigIssue {
  n: number;
}

export function Validation({
  verdict,
  running,
  issues,
  filePath,
  onRetry,
  subject,
}: {
  verdict: Verdict;
  running: boolean;
  /** null while the issues of the proposed content are not known yet. */
  issues: ConfigIssue[] | null;
  filePath: string;
  onRetry: () => Promise<unknown>;
  subject: string;
}) {
  const columns: Column<IssueRow>[] = [
    {
      key: "severity",
      label: "Severity",
      render: (r) => <Badge tone={r.severity === "error" ? "danger" : "warn"}>{r.severity}</Badge>,
    },
    {
      key: "path",
      label: "Path",
      render: (r) => (r.path === filePath ? <span className="x-muted">file</span> : r.path ? <code className="x-mono">{r.path}</code> : <span className="x-faint">—</span>),
    },
    { key: "message", label: "Message", render: (r) => <span className="cv-msg">{r.message}</span> },
  ];
  return (
    <section className="cv-panel" aria-labelledby="cv-validation-title" aria-live="polite">
      <header className="x-section-head">
        <h3 id="cv-validation-title">Validation</h3>
        <VerdictBadge verdict={verdict} running={running} />
      </header>
      <p className="x-muted x-small cv-panel-sub">{subject}</p>
      {verdict.kind === "failed" ? <ErrorBox error={verdict.error} onRetry={onRetry} /> : null}
      {verdict.kind === "failed" ? null : issues === null ? (
        <Skeleton lines={2} />
      ) : (
        <Table testId="issues" columns={columns} rows={issues.map((x, n) => ({ ...x, n }))} rowKey={(r) => String(r.n)} empty="No issues." />
      )}
    </section>
  );
}
