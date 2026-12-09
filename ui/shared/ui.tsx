// Small component kit shared by every view. No third-party UI library: the
// views ship as single self-contained documents under a strict CSP.
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { fmtAgo, fmtBytes, fmtDuration, fmtTime } from "./format";

export type Tone = "neutral" | "info" | "ok" | "warn" | "danger";

export function Badge({ tone = "neutral", children, title }: { tone?: Tone; children: ReactNode; title?: string }) {
  return (
    <span className={`x-badge x-${tone}`} title={title}>
      {children}
    </span>
  );
}

/** Button runs onClick and shows a busy state while its promise is pending. */
export function Button({
  children,
  onClick,
  kind = "default",
  disabled,
  title,
  type = "button",
  testId,
}: {
  children: ReactNode;
  onClick?: () => void | Promise<unknown>;
  kind?: "default" | "primary" | "danger" | "ghost";
  disabled?: boolean;
  title?: string;
  type?: "button" | "submit";
  testId?: string;
}) {
  const [busy, setBusy] = useState(false);
  const live = useRef(true);
  useEffect(() => () => void (live.current = false), []);
  return (
    <button
      type={type}
      className={`x-btn x-btn-${kind}`}
      disabled={disabled || busy}
      aria-busy={busy || undefined}
      title={title}
      data-testid={testId}
      onClick={async () => {
        if (!onClick) return;
        const r = onClick();
        if (r && typeof (r as Promise<unknown>).then === "function") {
          setBusy(true);
          try {
            await r;
          } finally {
            if (live.current) setBusy(false);
          }
        }
      }}
    >
      {busy ? <span className="x-spin" aria-hidden="true" /> : null}
      {children}
    </button>
  );
}

/** ConfirmButton asks for a second click before a destructive action. */
export function ConfirmButton({
  children,
  confirm = "Confirm",
  onConfirm,
  kind = "danger",
  disabled,
  title,
  testId,
}: {
  children: ReactNode;
  confirm?: ReactNode;
  onConfirm: () => void | Promise<unknown>;
  kind?: "default" | "primary" | "danger";
  disabled?: boolean;
  title?: string;
  /** The first button gets testId, the confirming one `${testId}-confirm`. */
  testId?: string;
}) {
  const [armed, setArmed] = useState(false);
  useEffect(() => {
    if (!armed) return;
    const t = setTimeout(() => setArmed(false), 4000);
    return () => clearTimeout(t);
  }, [armed]);
  if (!armed) {
    return (
      <Button kind={kind === "danger" ? "default" : kind} disabled={disabled} title={title} testId={testId} onClick={() => setArmed(true)}>
        {children}
      </Button>
    );
  }
  return (
    <span className="x-confirm">
      <Button
        kind={kind}
        testId={testId ? `${testId}-confirm` : undefined}
        onClick={async () => {
          try {
            await onConfirm();
          } finally {
            setArmed(false);
          }
        }}
      >
        {confirm}
      </Button>
      <Button kind="ghost" onClick={() => setArmed(false)}>
        Cancel
      </Button>
    </span>
  );
}

export interface TabDef {
  id: string;
  label: ReactNode;
  count?: number;
}

export function Tabs({ tabs, value, onChange }: { tabs: TabDef[]; value: string; onChange: (id: string) => void }) {
  return (
    <div className="x-tabs" role="tablist">
      {tabs.map((t) => (
        <button
          key={t.id}
          type="button"
          role="tab"
          aria-selected={t.id === value}
          data-testid={`tab-${t.id}`}
          className={t.id === value ? "x-tab x-tab-on" : "x-tab"}
          onClick={() => onChange(t.id)}
        >
          {t.label}
          {t.count != null ? <span className="x-tab-count">{t.count}</span> : null}
        </button>
      ))}
    </div>
  );
}

export interface Column<T> {
  key: string;
  label: ReactNode;
  render: (row: T) => ReactNode;
  align?: "left" | "right";
  width?: string;
}

export function Table<T>({
  columns,
  rows,
  rowKey,
  empty,
  onRowClick,
  selected,
  testId,
}: {
  columns: Column<T>[];
  rows: T[];
  rowKey: (row: T) => string;
  empty?: ReactNode;
  onRowClick?: (row: T) => void;
  selected?: string;
  /** table-<testId> on the table, empty-<testId> on its empty state. */
  testId?: string;
}) {
  if (rows.length === 0) return <Empty testId={testId}>{empty ?? "Nothing here yet."}</Empty>;
  return (
    <div className="x-table-wrap" data-testid={testId ? `table-${testId}` : undefined}>
      <table className="x-table">
        <thead>
          <tr>
            {columns.map((c) => (
              <th key={c.key} style={{ textAlign: c.align ?? "left", width: c.width }}>
                {c.label}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => {
            const k = rowKey(r);
            return (
              <tr
                key={k}
                className={[onRowClick ? "x-clickable" : "", selected === k ? "x-selected" : ""].join(" ").trim() || undefined}
                onClick={onRowClick ? () => onRowClick(r) : undefined}
              >
                {columns.map((c) => (
                  <td key={c.key} style={{ textAlign: c.align ?? "left" }}>
                    {c.render(r)}
                  </td>
                ))}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export function Empty({ children, testId }: { children: ReactNode; testId?: string }) {
  return (
    <div className="x-empty" data-testid={testId ? `empty-${testId}` : undefined}>
      {children}
    </div>
  );
}

export function ErrorBox({ error, onRetry }: { error?: string; onRetry?: () => void | Promise<unknown> }) {
  if (!error) return null;
  return (
    <div className="x-error" role="alert" data-testid="error">
      <span>{error}</span>
      {onRetry ? (
        <Button kind="ghost" onClick={onRetry}>
          Retry
        </Button>
      ) : null}
    </div>
  );
}

export function Notice({ tone = "info", children }: { tone?: Tone; children: ReactNode }) {
  return <div className={`x-notice x-${tone}`}>{children}</div>;
}

/** Pager pages by offset. total may be unknown (hasMore drives Next). */
export function Pager({
  offset,
  limit,
  total,
  hasMore,
  onChange,
}: {
  offset: number;
  limit: number;
  total?: number;
  hasMore?: boolean;
  onChange: (offset: number) => void;
}) {
  const end = total != null ? Math.min(offset + limit, total) : offset + limit;
  const more = hasMore ?? (total != null ? end < total : false);
  if (offset === 0 && !more) return null;
  return (
    <div className="x-pager">
      <Button kind="ghost" disabled={offset === 0} onClick={() => onChange(Math.max(0, offset - limit))}>
        ‹ Prev
      </Button>
      <span className="x-muted">
        {offset + 1}–{end}
        {total != null ? ` of ${total}` : ""}
      </span>
      <Button kind="ghost" disabled={!more} onClick={() => onChange(offset + limit)}>
        Next ›
      </Button>
    </div>
  );
}

export function Section({ title, actions, children }: { title: ReactNode; actions?: ReactNode; children: ReactNode }) {
  return (
    <section className="x-section">
      <header className="x-section-head">
        <h3>{title}</h3>
        {actions ? <div className="x-row">{actions}</div> : null}
      </header>
      {children}
    </section>
  );
}

/** KV renders label/value pairs; undefined values are skipped. */
export function KV({ items }: { items: Array<[ReactNode, ReactNode | undefined | null]> }) {
  return (
    <dl className="x-kv">
      {items
        .filter(([, v]) => v !== undefined && v !== null && v !== "")
        .map(([k, v], i) => (
          <div key={i} className="x-kv-row">
            <dt>{k}</dt>
            <dd>{v}</dd>
          </div>
        ))}
    </dl>
  );
}

/** Meter is a labelled proportion bar (value of max). */
export function Meter({ value, max, tone = "info", label }: { value: number; max: number; tone?: Tone; label?: string }) {
  const pct = max > 0 ? Math.max(0, Math.min(1, value / max)) : 0;
  return (
    <div className="x-meter" role="meter" aria-valuemin={0} aria-valuemax={max} aria-valuenow={value} aria-label={label}>
      <div className={`x-meter-fill x-fill-${tone}`} style={{ width: `${(pct * 100).toFixed(1)}%` }} />
    </div>
  );
}

/** StackBar shows parts of a whole as one bar with a legend. */
export function StackBar({ parts }: { parts: Array<{ label: string; value: number; tone?: Tone }> }) {
  const total = parts.reduce((a, p) => a + Math.max(0, p.value), 0);
  return (
    <div>
      <div className="x-stack" aria-hidden="true">
        {parts.map((p, i) =>
          p.value > 0 && total > 0 ? (
            <div key={i} className={`x-stack-part x-fill-${p.tone ?? "info"} x-shade-${i % 6}`} style={{ width: `${(p.value / total) * 100}%` }} title={`${p.label}: ${p.value}`} />
          ) : null,
        )}
      </div>
      <ul className="x-legend">
        {parts.map((p, i) => (
          <li key={i}>
            <span className={`x-dot x-fill-${p.tone ?? "info"} x-shade-${i % 6}`} />
            {p.label} <span className="x-muted">{total > 0 ? `${Math.round((p.value / total) * 100)}%` : "—"}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

export function Toolbar({ children }: { children: ReactNode }) {
  return <div className="x-toolbar">{children}</div>;
}

export function Select<V extends string>({
  value,
  options,
  onChange,
  label,
}: {
  value: V;
  options: Array<{ value: V; label: string }>;
  onChange: (v: V) => void;
  label: string;
}) {
  const id = useId();
  return (
    <label className="x-field" htmlFor={id}>
      <span className="x-field-label">{label}</span>
      <select id={id} className="x-input" value={value} onChange={(e) => onChange(e.target.value as V)}>
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
    </label>
  );
}

export function TextInput({
  value,
  onChange,
  label,
  placeholder,
  mono,
  type = "text",
}: {
  value: string;
  onChange: (v: string) => void;
  label?: string;
  placeholder?: string;
  mono?: boolean;
  type?: "text" | "search" | "number";
}) {
  const id = useId();
  const input = (
    <input
      id={id}
      type={type}
      className={mono ? "x-input mono" : "x-input"}
      value={value}
      placeholder={placeholder}
      aria-label={label ? undefined : placeholder}
      onChange={(e) => onChange(e.target.value)}
    />
  );
  if (!label) return input;
  return (
    <label className="x-field" htmlFor={id}>
      <span className="x-field-label">{label}</span>
      {input}
    </label>
  );
}

export function Mono({ children, title }: { children: ReactNode; title?: string }) {
  return (
    <code className="x-mono" title={title}>
      {children}
    </code>
  );
}

export const Bytes = ({ n }: { n?: number | null }) => <span title={n != null ? `${n} bytes` : undefined}>{fmtBytes(n)}</span>;
export const Duration = ({ ms }: { ms?: number | null }) => <span>{fmtDuration(ms)}</span>;
export const Ago = ({ ms }: { ms?: number | null }) => <time title={fmtTime(ms)}>{fmtAgo(ms)}</time>;

/** DiffView renders a unified diff with file headers and hunk markers. */
export function DiffView({ patch, maxLines = 4000 }: { patch: string; maxLines?: number }) {
  if (!patch.trim()) return <Empty>No changes.</Empty>;
  const lines = patch.split("\n");
  const shown = lines.slice(0, maxLines);
  return (
    <div className="x-diff" role="region" aria-label="Diff">
      {shown.map((l, i) => {
        let cls = "x-dl";
        if (l.startsWith("diff --git ") || l.startsWith("+++ ") || l.startsWith("--- ") || l.startsWith("index ") || l.startsWith("new file") || l.startsWith("deleted file")) cls += " x-dl-head";
        else if (l.startsWith("@@")) cls += " x-dl-hunk";
        else if (l.startsWith("+")) cls += " x-dl-add";
        else if (l.startsWith("-")) cls += " x-dl-del";
        return (
          <div key={i} className={cls}>
            {l || " "}
          </div>
        );
      })}
      {lines.length > maxLines ? <div className="x-dl x-muted">… {lines.length - maxLines} more lines</div> : null}
    </div>
  );
}

/** Expander toggles content; open state is controlled (persist it). */
export function Expander({ open, onToggle, summary, children }: { open: boolean; onToggle: (open: boolean) => void; summary: ReactNode; children: ReactNode }) {
  return (
    <div className="x-expander">
      <button type="button" className="x-expander-head" aria-expanded={open} onClick={() => onToggle(!open)}>
        <span className="x-caret" aria-hidden="true">
          {open ? "▾" : "▸"}
        </span>
        {summary}
      </button>
      {open ? <div className="x-expander-body">{children}</div> : null}
    </div>
  );
}

export function decisionTone(d: string | undefined): Tone {
  switch (d) {
    case "allow":
      return "ok";
    case "ask":
    case "force_ask":
      return "warn";
    case "deny":
      return "danger";
    default:
      return "neutral";
  }
}

export function statusTone(s: string | undefined): Tone {
  switch (s) {
    case "pass":
    case "passed":
    case "ok":
    case "merged":
    case "active":
    case "pinned":
    case "verified":
      return "ok";
    case "fail":
    case "failed":
    case "error":
    case "conflict":
    case "conflicts":
      return "danger";
    case "warn":
    case "stale":
    case "pending":
    case "open":
    case "skipped":
      return "warn";
    case "running":
    case "created":
      return "info";
    default:
      return "neutral";
  }
}
