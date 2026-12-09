// Pending-edit bookkeeping: every visual change becomes one config.Edit
// (internal/config/edits.go). Edits that target the same thing coalesce
// (the latest wins, in place), and an edit that would leave the file as it
// is (a value set back to what it was, deleting a key the file does not
// define) is dropped, so the list only shows real changes.
import { blockIds, pathKey, readToml, type TomlFacts } from "./toml";
import type { AgyConfig, CheckInput, ConfigEdit, EditValue, GateCheck, PolicyRule, RuleInput } from "./types";

export const RULE_TABLE = ["rules"];
export const CHECK_TABLE = ["gate", "checks"];

/** FileFacts is what the file itself defines (vs inherited defaults). */
export interface FileFacts {
  toml: TomlFacts;
  rules: Set<string>;
  checks: Set<string>;
}

export function fileFacts(content: string): FileFacts {
  const toml = readToml(content);
  return { toml, rules: blockIds(toml, RULE_TABLE, "id"), checks: blockIds(toml, CHECK_TABLE, "name") };
}

export interface EditContext {
  base: AgyConfig;
  file: FileFacts;
}

// ---- values ----------------------------------------------------------------

export function getIn(obj: unknown, path: readonly string[]): unknown {
  let o: unknown = obj;
  for (const k of path) {
    if (o == null || typeof o !== "object") return undefined;
    o = (o as Record<string, unknown>)[k];
  }
  return o;
}

const UNITS: Record<string, number> = { ns: 1, us: 1e3, "µs": 1e3, "μs": 1e3, ms: 1e6, s: 1e9, m: 60e9, h: 3600e9 };
const SEGMENT = /(\d+\.?\d*|\.\d+)(ns|us|µs|μs|ms|s|m|h)/y;

/** parseDuration parses a Go duration string (time.ParseDuration) to
 * nanoseconds; null when it is not one. "0" is accepted, as by the server. */
export function parseDuration(input: string): number | null {
  let s = input.trim();
  let sign = 1;
  if (s.startsWith("-") || s.startsWith("+")) {
    if (s[0] === "-") sign = -1;
    s = s.slice(1);
  }
  if (s === "0") return 0;
  if (s === "") return null;
  let total = 0;
  let i = 0;
  while (i < s.length) {
    SEGMENT.lastIndex = i;
    const m = SEGMENT.exec(s);
    if (!m) return null;
    total += parseFloat(m[1]) * UNITS[m[2]];
    i = SEGMENT.lastIndex;
  }
  return sign * total;
}

export type ValueKind = "text" | "int" | "float" | "duration" | "bool" | "list";

export function sameValue(a: unknown, b: unknown, kind?: ValueKind): boolean {
  if (kind === "duration" && typeof a === "string" && typeof b === "string") {
    const x = parseDuration(a);
    const y = parseDuration(b);
    return x !== null && x === y;
  }
  if (Array.isArray(a) || Array.isArray(b)) {
    const x = Array.isArray(a) ? a : a == null ? [] : null;
    const y = Array.isArray(b) ? b : b == null ? [] : null;
    return !!x && !!y && x.length === y.length && x.every((v, i) => v === y[i]);
  }
  return a === b;
}

// ---- rules and checks --------------------------------------------------------

const clean = (xs: string[] | null | undefined): string[] | undefined => {
  const out = (xs ?? []).map((s) => s.trim()).filter(Boolean);
  return out.length ? out : undefined;
};
const cleanText = (s: string | undefined): string | undefined => (s && s.trim() ? s.trim() : undefined);

/** normalizeRule is the rule as an upsert writes it (empty fields absent). */
export function normalizeRule(r: RuleInput | PolicyRule): RuleInput {
  const out: RuleInput = { id: r.id.trim(), decision: r.decision };
  const description = cleanText(r.description);
  const reason = cleanText(r.reason);
  if (description) out.description = description;
  if (reason) out.reason = reason;
  const tools = clean(r.tools);
  const commands = clean(r.commands);
  const paths = clean(r.paths);
  const except = clean(r.except_paths);
  const profiles = clean(r.profiles);
  if (tools) out.tools = tools;
  if (commands) out.commands = commands;
  if (paths) out.paths = paths;
  if (except) out.except_paths = except;
  if (profiles) out.profiles = profiles;
  if (r.disabled) out.disabled = true;
  return out;
}

export function normalizeCheck(c: CheckInput | GateCheck): CheckInput {
  const out: CheckInput = { name: c.name.trim(), match: clean(c.match) ?? [], command: c.command.trim() };
  const languages = clean(c.languages);
  const profiles = clean(c.profiles);
  const requireFile = cleanText(c.require_file);
  if (languages) out.languages = languages;
  if (requireFile) out.require_file = requireFile;
  const t = c.timeout?.trim();
  if (t && parseDuration(t) !== 0) out.timeout = t;
  if (profiles) out.profiles = profiles;
  if (c.disabled) out.disabled = true;
  return out;
}

function sameRule(a: RuleInput, b: RuleInput): boolean {
  return JSON.stringify(normalizeRule(a)) === JSON.stringify(normalizeRule(b));
}

function sameCheck(a: CheckInput, b: CheckInput): boolean {
  const x = normalizeCheck(a);
  const y = normalizeCheck(b);
  const tx = x.timeout ? parseDuration(x.timeout) : 0;
  const ty = y.timeout ? parseDuration(y.timeout) : 0;
  delete x.timeout;
  delete y.timeout;
  return tx === ty && JSON.stringify(x) === JSON.stringify(y);
}

export const userRules = (c: AgyConfig): PolicyRule[] => (c.rules ?? []).filter((r) => !r.managed);
export const managedRules = (c: AgyConfig): PolicyRule[] => (c.rules ?? []).filter((r) => r.managed);
export const baseRule = (c: AgyConfig, id: string): PolicyRule | undefined => userRules(c).find((r) => r.id === id);
export const baseCheck = (c: AgyConfig, name: string): GateCheck | undefined => (c.gate.checks ?? []).find((k) => k.name === name);

// ---- staging -----------------------------------------------------------------

/** editKey identifies what an edit targets; edits with one key coalesce. */
export function editKey(e: ConfigEdit): string {
  switch (e.op) {
    case "set":
    case "delete":
      return `kv:${pathKey(e.path)}`;
    case "rule.upsert":
      return `rule:${e.rule.id}`;
    case "rule.delete":
      return `rule:${e.id}`;
    case "check.upsert":
      return `check:${e.check.name}`;
    case "check.delete":
      return `check:${e.id}`;
  }
}

export const inFile = (ctx: EditContext, path: readonly string[]) => ctx.file.toml.keys.has(pathKey(path));

/** isNoop reports whether e would leave the file as loaded. */
export function isNoop(e: ConfigEdit, ctx: EditContext, kind?: ValueKind): boolean {
  switch (e.op) {
    case "set":
      return sameValue(e.value, getIn(ctx.base, e.path), kind);
    case "delete":
      return !inFile(ctx, e.path);
    case "rule.upsert": {
      const b = baseRule(ctx.base, e.rule.id);
      return !!b && sameRule(e.rule, b);
    }
    case "rule.delete":
      return !baseRule(ctx.base, e.id);
    case "check.upsert": {
      const b = baseCheck(ctx.base, e.check.name);
      return !!b && sameCheck(e.check, { ...b, match: b.match ?? [] });
    }
    case "check.delete":
      return !ctx.file.checks.has(e.id);
  }
}

/** stageEdit adds e to the pending list: it replaces an edit with the same
 * target in place, and a change back to the loaded state removes it. */
export function stageEdit(edits: ConfigEdit[], e: ConfigEdit, ctx: EditContext, kind?: ValueKind): ConfigEdit[] {
  const k = editKey(e);
  const idx = edits.findIndex((x) => editKey(x) === k);
  if (isNoop(e, ctx, kind)) return idx >= 0 ? edits.filter((_, i) => i !== idx) : edits;
  if (idx >= 0) {
    const next = edits.slice();
    next[idx] = e;
    return next;
  }
  return [...edits, e];
}

// ---- proposed values ---------------------------------------------------------

export type Proposed = { state: "base"; value: unknown } | { state: "set"; value: unknown } | { state: "reset" };

/** proposedAt is the value the visual editor shows for path. A pending
 * delete has no known value: the inherited one applies after saving. */
export function proposedAt(edits: ConfigEdit[], base: AgyConfig, path: readonly string[]): Proposed {
  const k = `kv:${pathKey(path)}`;
  const e = edits.find((x) => editKey(x) === k);
  if (e?.op === "set") return { state: "set", value: e.value };
  if (e?.op === "delete") return { state: "reset" };
  return { state: "base", value: getIn(base, path) };
}

// ---- labels ------------------------------------------------------------------

export function fmtValue(v: unknown): string {
  if (Array.isArray(v)) {
    if (v.length === 0) return "[]";
    const s = `[${v.map((x) => JSON.stringify(x)).join(", ")}]`;
    return s.length <= 60 ? s : `[${v.length} items]`;
  }
  if (typeof v === "string") return v.length <= 60 ? JSON.stringify(v) : `${JSON.stringify(v.slice(0, 57))}…`;
  if (v === undefined || v === null) return "unset";
  return String(v);
}

/** describeEdit is the one-line summary shown in the pending list. */
export function describeEdit(e: ConfigEdit, ctx: EditContext): string {
  switch (e.op) {
    case "set": {
      const was = getIn(ctx.base, e.path);
      return `Set ${e.path.join(".")} to ${fmtValue(e.value)}${was !== undefined ? ` (was ${fmtValue(was)})` : ""}`;
    }
    case "delete":
      return `Reset ${e.path.join(".")}: remove it from this file so the inherited value applies`;
    case "rule.upsert": {
      const b = baseRule(ctx.base, e.rule.id);
      if (!b) return `Add rule ${e.rule.id} (${e.rule.decision})`;
      if (!!b.disabled !== !!e.rule.disabled && sameRule({ ...b, disabled: e.rule.disabled }, e.rule)) {
        return `${e.rule.disabled ? "Disable" : "Enable"} rule ${e.rule.id}`;
      }
      return `Update rule ${e.rule.id}${b.decision !== e.rule.decision ? ` (${b.decision} → ${e.rule.decision})` : ""}`;
    }
    case "rule.delete":
      return `Delete rule ${e.id}`;
    case "check.upsert": {
      const b = baseCheck(ctx.base, e.check.name);
      if (!b) return `Add check ${e.check.name}`;
      if (!!b.disabled !== !!e.check.disabled && sameCheck({ ...b, match: b.match ?? [], disabled: e.check.disabled }, e.check)) {
        return `${e.check.disabled ? "Disable" : "Enable"} check ${e.check.name}`;
      }
      return `Update check ${e.check.name}${ctx.file.checks.has(e.check.name) ? "" : " (overrides the built-in check)"}`;
    }
    case "check.delete":
      return `Remove check ${e.id} from this file`;
  }
}

// ---- persisted drafts ----------------------------------------------------------

const isStrings = (v: unknown): v is string[] => Array.isArray(v) && v.every((x) => typeof x === "string");
const isValue = (v: unknown): v is EditValue =>
  typeof v === "string" || typeof v === "boolean" || (typeof v === "number" && Number.isFinite(v)) || isStrings(v);

/** sanitizeEdits keeps the well-formed edits of a restored draft. */
export function sanitizeEdits(raw: unknown): ConfigEdit[] {
  if (!Array.isArray(raw)) return [];
  const out: ConfigEdit[] = [];
  for (const e of raw) {
    if (!e || typeof e !== "object") continue;
    const x = e as Record<string, unknown>;
    switch (x.op) {
      case "set":
        if (isStrings(x.path) && x.path.length && isValue(x.value)) out.push({ op: "set", path: x.path, value: x.value });
        break;
      case "delete":
        if (isStrings(x.path) && x.path.length) out.push({ op: "delete", path: x.path });
        break;
      case "rule.upsert": {
        const r = x.rule as RuleInput | undefined;
        if (r && typeof r.id === "string" && r.id && typeof r.decision === "string") out.push({ op: "rule.upsert", rule: normalizeRule(r) });
        break;
      }
      case "check.upsert": {
        const c = x.check as CheckInput | undefined;
        if (c && typeof c.name === "string" && c.name && typeof c.command === "string") out.push({ op: "check.upsert", check: normalizeCheck(c) });
        break;
      }
      case "rule.delete":
      case "check.delete":
        if (typeof x.id === "string" && x.id) out.push({ op: x.op, id: x.id });
        break;
    }
  }
  return out;
}

/** stateKey turns a file path into a short app_ui_state key suffix (keys
 * are capped at 200 bytes; paths are not). */
export function stateKey(path: string): string {
  let h1 = 0x811c9dc5;
  let h2 = 0x01000193 ^ path.length;
  for (let i = 0; i < path.length; i++) {
    const c = path.charCodeAt(i);
    h1 = Math.imul(h1 ^ c, 16777619);
    h2 = Math.imul(h2 ^ c, 2246822519);
  }
  return `${(h1 >>> 0).toString(36)}${(h2 >>> 0).toString(36)}`;
}

/** jsonBytes over-estimates the bytes app_ui_state stores for value (non-ASCII
 * may arrive \u-escaped). */
export function jsonBytes(value: unknown): number {
  const s = JSON.stringify({ v: value });
  let n = 0;
  for (let i = 0; i < s.length; i++) n += s.charCodeAt(i) < 0x80 ? 1 : 6;
  return n;
}
