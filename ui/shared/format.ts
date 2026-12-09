// Formatting helpers shared by every view. Pure functions, no locale state.

export function fmtBytes(n: number | undefined | null): string {
  if (n == null || !Number.isFinite(n)) return "—";
  const a = Math.abs(n);
  if (a < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  const show = (v: number) => (v >= 99.95 ? v.toFixed(0) : v.toFixed(1));
  let v = a / 1024;
  let i = 0;
  // Move up a unit when the rounded value would read 1024.
  while (Number(show(v)) >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${n < 0 ? "-" : ""}${show(v)} ${units[i]}`;
}

/** fmtDuration renders milliseconds; each unit is chosen after rounding, so
 * a value never shows as "60 s" or "1m 60s". */
export function fmtDuration(ms: number | undefined | null): string {
  if (ms == null || !Number.isFinite(ms)) return "—";
  if (ms < 0) return `-${fmtDuration(-ms)}`;
  if (ms < 1) return `${ms.toFixed(2)} ms`;
  if (ms < 999.5) return `${Math.round(ms)} ms`;
  if (ms < 9950) return `${(ms / 1000).toFixed(1)} s`;
  const total = Math.round(ms / 1000);
  if (total < 60) return `${total} s`;
  const m = Math.floor(total / 60);
  if (m < 60) return `${m}m ${total % 60}s`;
  return `${Math.floor(m / 60)}h ${m % 60}m`;
}

/** fmtAgo renders a past epoch-millisecond time relative to now. */
export function fmtAgo(ms: number | undefined | null, now: number = Date.now()): string {
  if (!ms) return "—";
  const d = Math.max(0, now - ms) / 1000;
  if (d < 45) return "just now";
  if (d < 3600) return `${Math.round(d / 60)}m ago`;
  if (d < 86400) return `${Math.round(d / 3600)}h ago`;
  if (d < 7 * 86400) return `${Math.round(d / 86400)}d ago`;
  return new Date(ms).toISOString().slice(0, 10);
}

export function fmtTime(ms: number | undefined | null): string {
  if (!ms) return "—";
  const d = new Date(ms);
  const pad = (x: number) => String(x).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fmtTokens(n: number | undefined | null): string {
  if (n == null || !Number.isFinite(n)) return "—";
  const a = Math.abs(n);
  if (a < 999.5) return String(Math.round(n));
  if (a < 9_950) return `${(n / 1000).toFixed(1)}k`;
  if (a < 999_500) return `${(n / 1000).toFixed(0)}k`;
  if (a < 9_995_000) return `${(n / 1_000_000).toFixed(2)}M`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

export function fmtUSD(n: number | undefined | null): string {
  if (n == null || !Number.isFinite(n)) return "—";
  if (n === 0) return "$0";
  if (Math.abs(n) < 0.01) return `$${n.toFixed(4)}`;
  if (Math.abs(n) < 100) return `$${n.toFixed(2)}`;
  return `$${Math.round(n).toLocaleString("en-US")}`;
}

export function fmtPct(x: number | undefined | null, digits = 0): string {
  if (x == null || !Number.isFinite(x)) return "—";
  return `${(x * 100).toFixed(digits)}%`;
}

export function shortId(id: string | undefined | null, n = 8): string {
  return id ? id.slice(0, n) : "—";
}

export function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** clampText cuts s to max characters on a code-point boundary. */
export function clampText(s: string, max: number): string {
  const cps = Array.from(s);
  return cps.length <= max ? s : `${cps.slice(0, max).join("")}…`;
}
