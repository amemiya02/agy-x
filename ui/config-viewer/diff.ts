// Line diff (Myers O(ND)) rendered as a unified patch for DiffView. Config
// files are small; a pathological input falls back to "replace everything"
// rather than spending unbounded memory.

type Tag = " " | "-" | "+";

interface Line {
  text: string;
  /** The last line of a file that does not end with a newline. */
  noEol: boolean;
}

interface Op {
  t: Tag;
  line: Line;
}

export interface UnifiedDiff {
  patch: string;
  added: number;
  removed: number;
}

const CONTEXT = 3;
const MAX_EDIT_DISTANCE = 2000;

function splitLines(s: string): Line[] {
  if (s === "") return [];
  const parts = s.split("\n");
  const eol = parts[parts.length - 1] === "";
  if (eol) parts.pop();
  return parts.map((text, i) => ({ text: text.endsWith("\r") ? text.slice(0, -1) : text, noEol: !eol && i === parts.length - 1 }));
}

const same = (a: Line, b: Line) => a.text === b.text && a.noEol === b.noEol;

/** myers returns the edit script of a → b, or null past maxD edits. */
function myers(a: Line[], b: Line[], maxD: number): Op[] | null {
  const n = a.length;
  const m = b.length;
  const max = n + m;
  const off = max + 1;
  const v = new Int32Array(2 * max + 3);
  const trace: Int32Array[] = [];
  let found = false;
  for (let d = 0; d <= max; d++) {
    if (d > maxD) return null;
    trace.push(v.slice(off - d - 1, off + d + 2));
    for (let k = -d; k <= d; k += 2) {
      let x = k === -d || (k !== d && v[off + k - 1] < v[off + k + 1]) ? v[off + k + 1] : v[off + k - 1] + 1;
      let y = x - k;
      while (x < n && y < m && same(a[x], b[y])) {
        x++;
        y++;
      }
      v[off + k] = x;
      if (x >= n && y >= m) {
        found = true;
        break;
      }
    }
    if (found) break;
  }
  const ops: Op[] = [];
  let x = n;
  let y = m;
  for (let d = trace.length - 1; d >= 0; d--) {
    const t = trace[d];
    const at = (k: number) => t[k + d + 1];
    const k = x - y;
    const prevK = k === -d || (k !== d && at(k - 1) < at(k + 1)) ? k + 1 : k - 1;
    const prevX = at(prevK);
    const prevY = prevX - prevK;
    while (x > prevX && y > prevY) {
      ops.push({ t: " ", line: a[x - 1] });
      x--;
      y--;
    }
    if (d > 0) {
      if (x === prevX) ops.push({ t: "+", line: b[prevY] });
      else ops.push({ t: "-", line: a[prevX] });
    }
    x = prevX;
    y = prevY;
  }
  return ops.reverse();
}

function script(a: Line[], b: Line[]): Op[] {
  let p = 0;
  while (p < a.length && p < b.length && same(a[p], b[p])) p++;
  let s = 0;
  while (s < a.length - p && s < b.length - p && same(a[a.length - 1 - s], b[b.length - 1 - s])) s++;
  const midA = a.slice(p, a.length - s);
  const midB = b.slice(p, b.length - s);
  const mid = myers(midA, midB, MAX_EDIT_DISTANCE) ?? [
    ...midA.map((line): Op => ({ t: "-", line })),
    ...midB.map((line): Op => ({ t: "+", line })),
  ];
  return [
    ...a.slice(0, p).map((line): Op => ({ t: " ", line })),
    ...mid,
    ...a.slice(a.length - s).map((line): Op => ({ t: " ", line })),
  ];
}

/** unifiedDiff renders a → b as a unified diff with 3 lines of context;
 * the patch is empty when the contents are equal. */
export function unifiedDiff(a: string, b: string, labelA: string, labelB: string): UnifiedDiff {
  if (a === b) return { patch: "", added: 0, removed: 0 };
  const ops = script(splitLines(a), splitLines(b));
  // Line numbers before each op (0-based counts of consumed lines).
  const aAt: number[] = [];
  const bAt: number[] = [];
  let ai = 0;
  let bi = 0;
  let added = 0;
  let removed = 0;
  for (const op of ops) {
    aAt.push(ai);
    bAt.push(bi);
    if (op.t !== "+") ai++;
    if (op.t !== "-") bi++;
    if (op.t === "+") added++;
    if (op.t === "-") removed++;
  }
  if (added === 0 && removed === 0) return { patch: "", added, removed };
  const out: string[] = [`--- ${labelA}`, `+++ ${labelB}`];
  let i = 0;
  while (i < ops.length) {
    while (i < ops.length && ops[i].t === " ") i++;
    if (i >= ops.length) break;
    const start = Math.max(0, i - CONTEXT);
    let end = i;
    for (;;) {
      while (end < ops.length && ops[end].t !== " ") end++;
      let j = end;
      while (j < ops.length && ops[j].t === " ") j++;
      if (j < ops.length && j - end <= 2 * CONTEXT) {
        end = j;
        continue;
      }
      end = Math.min(ops.length, end + CONTEXT);
      break;
    }
    const hunk = ops.slice(start, end);
    const aCount = hunk.filter((o) => o.t !== "+").length;
    const bCount = hunk.filter((o) => o.t !== "-").length;
    const aStart = aCount === 0 ? aAt[start] : aAt[start] + 1;
    const bStart = bCount === 0 ? bAt[start] : bAt[start] + 1;
    out.push(`@@ -${aStart},${aCount} +${bStart},${bCount} @@`);
    for (const o of hunk) {
      out.push(o.t + o.line.text);
      if (o.line.noEol) out.push("\\ No newline at end of file");
    }
    i = end;
  }
  return { patch: out.join("\n"), added, removed };
}
