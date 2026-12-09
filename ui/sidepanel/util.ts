// Sidepanel helpers: payload guards, unit conversions and persisted cursor
// paging (the daemon's cursors are opaque, so a page is a stack of the
// cursors that led to it).
import { useCallback, useMemo } from "react";
import type { Bridge } from "@shared/bridge";
import { usePersistent } from "@shared/persist";
import type { CheckpointRow, XRayReport } from "./types";

/** list turns a Go nil slice (null) into an empty array. */
export function list<T>(x: T[] | null | undefined): T[] {
  return Array.isArray(x) ? x : [];
}

/** nsToMs converts a Go time.Duration (nanoseconds) to milliseconds. */
export function nsToMs(ns: number | undefined | null): number | undefined {
  return ns == null || !Number.isFinite(ns) ? undefined : ns / 1e6;
}

/** isoMs parses an ISO-8601 time; Go's zero time and junk give undefined. */
export function isoMs(s: string | undefined | null): number | undefined {
  if (!s) return undefined;
  const t = Date.parse(s);
  return Number.isFinite(t) && t > 0 ? t : undefined;
}

/** fmtClock renders epoch milliseconds as local HH:MM:SS. */
export function fmtClock(ms: number | undefined | null): string {
  if (!ms) return "—";
  const d = new Date(ms);
  const pad = (x: number) => String(x).padStart(2, "0");
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/** relPath shows p relative to the workspace root when it is inside it. */
export function relPath(p: string | undefined | null, root: string | undefined | null): string {
  if (!p) return "";
  if (!root) return p;
  const r = root.replace(/[\\/]+$/, "");
  if (p === r) return ".";
  if (p.startsWith(`${r}/`) || p.startsWith(`${r}\\`)) return p.slice(r.length + 1);
  return p;
}

/** targetsOf splits a step target: model responses carry a JSON array of
 * their calls' targets, tool outputs a single path or command. */
export function targetsOf(target: string | undefined | null): string[] {
  if (!target) return [];
  if (target.startsWith("[")) {
    try {
      const v: unknown = JSON.parse(target);
      if (Array.isArray(v)) return v.filter((x): x is string => typeof x === "string" && x !== "");
    } catch {
      // not JSON: fall through and show it as written
    }
  }
  return [target];
}

export function isReport(x: unknown): x is XRayReport {
  if (!x || typeof x !== "object") return false;
  const r = x as Partial<XRayReport>;
  return typeof r.conversationId === "string" && Array.isArray(r.composition) && !!r.totals && typeof r.totals === "object";
}

export function isCheckpointRow(x: unknown): x is CheckpointRow {
  if (!x || typeof x !== "object") return false;
  const c = x as Partial<CheckpointRow>;
  return typeof c.id === "string" && c.id !== "" && typeof c.label === "string" && typeof c.kind === "string";
}

const MAX_STACK = 1000;

function validStack(x: unknown): x is string[] {
  return Array.isArray(x) && x.length > 0 && x.length <= MAX_STACK && x.every((s) => typeof s === "string");
}

export interface CursorPages {
  /** Cursor of the current page ("" = first page). */
  cursor: string;
  /** Zero-based page number. */
  page: number;
  /** False until the persisted stack was read. */
  restored: boolean;
  next: (nextCursor: string) => void;
  prev: () => void;
  first: () => void;
}

/** useCursorPages keeps the cursors that led to the current page under key,
 * so reopening the view returns to the same page. */
export function useCursorPages(bridge: Bridge, key: string): CursorPages {
  const [raw, setRaw, restored] = usePersistent<string[]>(bridge, key, [""]);
  const stack = validStack(raw) ? raw : [""];
  const cursor = stack[stack.length - 1];
  const page = stack.length - 1;
  const next = useCallback(
    (nextCursor: string) => {
      if (!nextCursor) return;
      setRaw((s) => {
        const cur = validStack(s) ? s : [""];
        // A second Next while the page loads would push the same cursor.
        if (cur.length >= MAX_STACK || cur[cur.length - 1] === nextCursor) return cur;
        return [...cur, nextCursor];
      });
    },
    [setRaw],
  );
  const prev = useCallback(() => setRaw((s) => (validStack(s) && s.length > 1 ? s.slice(0, -1) : [""])), [setRaw]);
  const first = useCallback(() => setRaw([""]), [setRaw]);
  return useMemo(() => ({ cursor, page, restored, next, prev, first }), [cursor, page, restored, next, prev, first]);
}

/** pagerProps maps cursor paging onto the kit's offset Pager. */
export function pagerProps(pages: CursorPages, limit: number, got: number, nextCursor: string, total?: number) {
  const offset = pages.page * limit;
  return {
    offset,
    limit,
    total: total ?? (nextCursor ? undefined : offset + got),
    // A full last page still gets a cursor; a known total settles it.
    hasMore: nextCursor !== "" && (total == null || offset + got < total),
    onChange: (o: number) => (o > offset ? pages.next(nextCursor) : pages.prev()),
  };
}
