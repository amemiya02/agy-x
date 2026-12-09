// Dashboard-local helpers the shared kit does not provide: ISO-time and
// nanosecond formatting, a debounced value, opaque-cursor paging, labelled
// checkbox and textarea controls, gate check rows, and the dashboard context
// (workspace, refresh registration, tab counts).
import { createContext, useContext, useEffect, useId, useRef, useState, type ReactNode } from "react";
import type { ToolState } from "@shared/boot";
import { fmtAgo, fmtDuration, fmtTime } from "@shared/format";
import { Badge, Pager, statusTone, type Tone } from "@shared/ui";
import type { AppStateData, DashboardTab, GateCheck } from "./types";

// ---- time and numbers ---------------------------------------------------------

/** isoMs parses an ISO-8601 time; Go's zero time and junk give undefined. */
export function isoMs(s: string | null | undefined): number | undefined {
  if (!s) return undefined;
  const t = Date.parse(s);
  return Number.isFinite(t) && t > 0 ? t : undefined;
}

/** AgoIso renders an ISO time relative to now, the exact time on hover. */
export function AgoIso({ iso }: { iso: string | null | undefined }) {
  const ms = isoMs(iso);
  if (ms === undefined) return <span className="x-faint">—</span>;
  return (
    <time dateTime={iso ?? undefined} title={fmtTime(ms)}>
      {fmtAgo(ms)}
    </time>
  );
}

/** AgoMs renders an epoch-ms time relative to now (0 = never). */
export function AgoMs({ ms }: { ms: number | null | undefined }) {
  if (!ms) return <span className="x-faint">—</span>;
  return (
    <time dateTime={new Date(ms).toISOString()} title={fmtTime(ms)}>
      {fmtAgo(ms)}
    </time>
  );
}

/** fmtNs formats a Go time.Duration (nanoseconds). */
export function fmtNs(ns: number | null | undefined): string {
  return ns == null ? "—" : fmtDuration(ns / 1e6);
}

/** fmtUptime formats whole seconds of uptime. */
export function fmtUptime(sec: number | null | undefined): string {
  if (sec == null || !Number.isFinite(sec)) return "—";
  return sec < 60 ? `${Math.max(0, Math.round(sec))} s` : fmtDuration(sec * 1000);
}

/** fmtClock renders an epoch-ms time as local YYYY-MM-DD HH:MM:SS. */
export function fmtClock(ms: number): string {
  const d = new Date(ms);
  const p = (x: number) => String(x).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

/** fmtInt formats a count with thousands separators. */
export function fmtInt(n: number | null | undefined): string {
  return n == null || !Number.isFinite(n) ? "—" : Math.round(n).toLocaleString("en-US");
}

/** hashKey shortens a workspace path for persisted keys (≤ 200 bytes). */
export function hashKey(s: string): string {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return (h >>> 0).toString(36);
}

/** sumCounts adds the values of a status -> count map, skipping keys. */
export function sumCounts(m: Record<string, number> | null | undefined, skip: string[] = []): number | undefined {
  if (!m) return undefined;
  let n = 0;
  for (const [k, v] of Object.entries(m)) if (!skip.includes(k) && Number.isFinite(v)) n += v;
  return n;
}

// ---- hooks -------------------------------------------------------------------------

/** useDebounced follows value after it stopped changing for ms. */
export function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = useState(value);
  useEffect(() => {
    if (Object.is(v, value)) return;
    const t = setTimeout(() => setV(value), ms);
    return () => clearTimeout(t);
  }, [value, ms, v]);
  return v;
}

// ---- opaque-cursor paging ----------------------------------------------------------

/** A page position is the stack of cursors that led to it ("" = first
 * page), so Prev needs no knowledge of the cursor format. */
export type CursorStack = string[];

export const FIRST_PAGE: CursorStack = [""];

export function currentCursor(stack: CursorStack | undefined): string {
  return stack && stack.length ? stack[stack.length - 1] : "";
}

export function isFirstPage(stack: CursorStack | undefined): boolean {
  return !stack || stack.length <= 1;
}

/** CursorPager drives the kit Pager from a cursor stack. */
export function CursorPager({
  stack,
  limit,
  count,
  next,
  onChange,
}: {
  stack: CursorStack;
  limit: number;
  /** rows on the current page */
  count: number;
  /** the page's nextCursor ("" = last page) */
  next: string;
  onChange: (stack: CursorStack) => void;
}) {
  const depth = Math.max(0, stack.length - 1);
  const offset = depth * limit;
  return (
    <Pager
      offset={offset}
      limit={limit}
      total={next ? undefined : offset + count}
      hasMore={!!next}
      onChange={(off) => {
        if (off > offset && next) onChange([...stack, next]);
        else if (off < offset) onChange(stack.length > 1 ? stack.slice(0, -1) : FIRST_PAGE);
      }}
    />
  );
}

// ---- controls ------------------------------------------------------------------------

export function Checkbox({
  checked,
  onChange,
  children,
  testId,
}: {
  checked: boolean;
  onChange: (v: boolean) => void;
  children: ReactNode;
  testId?: string;
}) {
  return (
    <label className="x-check">
      <input type="checkbox" checked={checked} data-testid={testId} onChange={(e) => onChange(e.target.checked)} />
      <span>{children}</span>
    </label>
  );
}

export function TextArea({
  value,
  onChange,
  label,
  rows = 4,
  maxLength,
  testId,
}: {
  value: string;
  onChange: (v: string) => void;
  label: string;
  rows?: number;
  maxLength?: number;
  testId?: string;
}) {
  const id = useId();
  return (
    <label className="x-field dash-block" htmlFor={id}>
      <span className="x-field-label">{label}</span>
      <textarea
        id={id}
        className="x-input dash-textarea"
        rows={rows}
        value={value}
        maxLength={maxLength}
        data-testid={testId}
        onChange={(e) => onChange(e.target.value)}
      />
    </label>
  );
}

// ---- gate checks -----------------------------------------------------------------------

export function checkTone(s: string | undefined): Tone {
  switch (s) {
    case "timeout":
      return "danger";
    case "released":
      return "warn";
    default:
      return statusTone(s);
  }
}

/** GateChecks lists per-check results: status, exit code, duration, files,
 * command, the skip/error reason and the captured output. */
export function GateChecks({ checks }: { checks: GateCheck[] | null | undefined }) {
  if (!checks || checks.length === 0) return <p className="x-muted x-small">No checks ran.</p>;
  return (
    <ul className="dash-checks">
      {checks.map((c, i) => (
        <li key={`${c.name}-${i}`} className="dash-check">
          <div className="x-row">
            <Badge tone={checkTone(c.status)}>{c.status}</Badge>
            <strong>{c.name}</strong>
            <span className="x-muted x-small x-num">exit {c.exit_code}</span>
            <span className="x-muted x-small x-num">{fmtNs(c.duration)}</span>
            {c.files && c.files.length ? (
              <span className="x-muted x-small" title={c.files.join("\n")}>
                {c.files.length === 1 ? c.files[0] : `${c.files.length} files`}
              </span>
            ) : null}
          </div>
          <code className="x-mono x-small dash-cmd">$ {c.command}</code>
          {c.reason ? <div className="x-small x-muted">{c.reason}</div> : null}
          {c.output ? <pre className="x-pre x-small dash-out">{c.output}</pre> : null}
        </li>
      ))}
    </ul>
  );
}

// ---- dashboard context ------------------------------------------------------------------

export interface DashContextValue {
  /** workspace root; "" when the daemon has none for this view */
  ws: string;
  /** short hash of ws for persisted keys */
  wsKey: string;
  /** app_state {view:"dashboard"}, loaded once by the shell */
  appState: ToolState<AppStateData>;
  /** registerRefresh sets what the header's Refresh runs for the open tab. */
  registerRefresh: (fn: () => Promise<unknown>) => () => void;
  /** setCount sets the count shown on a tab (undefined hides it). */
  setCount: (tab: DashboardTab, n: number | undefined) => void;
}

export const DashContext = createContext<DashContextValue | null>(null);

export function useDash(): DashContextValue {
  const v = useContext(DashContext);
  if (!v) throw new Error("useDash outside the dashboard shell");
  return v;
}

/** useRefresh registers the open tab's reload with the header button. */
export function useRefresh(fn: () => Promise<unknown>): void {
  const { registerRefresh } = useDash();
  const ref = useRef(fn);
  ref.current = fn;
  useEffect(() => registerRefresh(() => ref.current()), [registerRefresh]);
}

/** useTabCount reports a tab count to the shell. */
export function useTabCount(tab: DashboardTab, n: number | undefined): void {
  const { setCount } = useDash();
  useEffect(() => {
    if (n !== undefined) setCount(tab, n);
  }, [setCount, tab, n]);
}

/** Stat is one labelled number card. */
export function Stat({ label, value, hint }: { label: ReactNode; value: ReactNode; hint?: ReactNode }) {
  return (
    <div className="x-card dash-stat">
      <div className="x-stat-value">{value}</div>
      <div className="x-stat-label">{label}</div>
      {hint ? <div className="x-faint x-small">{hint}</div> : null}
    </div>
  );
}
