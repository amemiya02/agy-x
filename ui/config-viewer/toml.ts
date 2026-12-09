// A TOML 1.0 reader for one purpose: telling which settings the file itself
// defines (as opposed to inherited defaults), so the editor can offer
// "reset" for a key and "delete" for a [[gate.checks]] block that exists in
// the file. It mirrors what the server-side editor can address
// (internal/config/tomledit.go): `key = value` lines in standard tables,
// dotted keys included, and the direct keys of [[array]] blocks. Values are
// decoded so block identifiers (rule id, check name) can be read. The server
// stays the authority on validity; this reader only has to agree on the
// structure of documents the server accepts.

export interface TomlFacts {
  ok: boolean;
  error?: string;
  /** JSON-encoded full paths of keys assigned in standard tables. */
  keys: Set<string>;
  /** JSON-encoded table path → the direct key/values of each [[block]]. */
  arrays: Map<string, Array<Record<string, unknown>>>;
}

export const pathKey = (path: readonly string[]): string => JSON.stringify(path);

class TomlError extends Error {}

const BARE = /[A-Za-z0-9_-]/;

class Reader {
  i = 0;
  readonly s: string;
  constructor(s: string) {
    this.s = s;
  }

  fail(msg: string): never {
    const line = this.s.slice(0, this.i).split("\n").length;
    throw new TomlError(`line ${line}: ${msg}`);
  }
  peek(n = 0): string {
    return this.s[this.i + n] ?? "";
  }
  startsWith(t: string): boolean {
    return this.s.startsWith(t, this.i);
  }
  eof(): boolean {
    return this.i >= this.s.length;
  }
  ws(): void {
    while (this.peek() === " " || this.peek() === "\t") this.i++;
  }
  comment(): void {
    if (this.peek() !== "#") return;
    while (!this.eof() && this.peek() !== "\n") this.i++;
  }
  /** newline accepts \n or \r\n; returns false when none is next. */
  newline(): boolean {
    if (this.peek() === "\n") {
      this.i++;
      return true;
    }
    if (this.peek() === "\r" && this.peek(1) === "\n") {
      this.i += 2;
      return true;
    }
    return false;
  }
  /** blank skips whitespace, comments and newlines (inside arrays). */
  blank(): void {
    for (;;) {
      this.ws();
      this.comment();
      if (!this.newline()) return;
    }
  }
  endOfLine(): void {
    this.ws();
    this.comment();
    if (this.eof()) return;
    if (!this.newline()) this.fail(`unexpected ${JSON.stringify(this.peek())}`);
  }

  key(): string[] {
    const parts: string[] = [];
    for (;;) {
      this.ws();
      const c = this.peek();
      if (c === '"') parts.push(this.basicString());
      else if (c === "'") parts.push(this.literalString());
      else if (BARE.test(c)) {
        const start = this.i;
        while (BARE.test(this.peek())) this.i++;
        parts.push(this.s.slice(start, this.i));
      } else this.fail("expected a key");
      this.ws();
      if (this.peek() !== ".") return parts;
      this.i++;
    }
  }

  basicString(): string {
    this.i++; // opening quote
    let out = "";
    for (;;) {
      const c = this.peek();
      if (c === "" || c === "\n") this.fail("unterminated string");
      this.i++;
      if (c === '"') return out;
      if (c === "\\") out += this.escape();
      else out += c;
    }
  }

  escape(): string {
    const c = this.peek();
    this.i++;
    switch (c) {
      case "b":
        return "\b";
      case "t":
        return "\t";
      case "n":
        return "\n";
      case "f":
        return "\f";
      case "r":
        return "\r";
      case "e":
        return "\x1b";
      case '"':
        return '"';
      case "\\":
        return "\\";
      case "u":
      case "U": {
        const n = c === "u" ? 4 : 8;
        const hex = this.s.slice(this.i, this.i + n);
        if (!/^[0-9A-Fa-f]+$/.test(hex) || hex.length !== n) this.fail("invalid unicode escape");
        this.i += n;
        const cp = parseInt(hex, 16);
        if (cp > 0x10ffff) this.fail("invalid unicode escape");
        return String.fromCodePoint(cp);
      }
    }
    return this.fail(`invalid escape \\${c}`);
  }

  literalString(): string {
    this.i++;
    const end = this.s.indexOf("'", this.i);
    const nl = this.s.indexOf("\n", this.i);
    if (end < 0 || (nl >= 0 && nl < end)) this.fail("unterminated string");
    const out = this.s.slice(this.i, end);
    this.i = end + 1;
    return out;
  }

  multiBasic(): string {
    this.i += 3;
    this.newline(); // a newline right after the delimiter is trimmed
    let out = "";
    for (;;) {
      if (this.eof()) this.fail("unterminated multi-line string");
      if (this.startsWith('"""')) {
        // Up to two quotes may sit right before the closing delimiter.
        let q = 3;
        while (this.peek(q) === '"' && q < 5) q++;
        out += '"'.repeat(q - 3);
        this.i += q;
        return out;
      }
      const c = this.peek();
      if (c === "\\") {
        // Line-ending backslash trims the newline and following whitespace.
        let j = this.i + 1;
        while (this.s[j] === " " || this.s[j] === "\t") j++;
        if (this.s[j] === "\n" || (this.s[j] === "\r" && this.s[j + 1] === "\n")) {
          this.i = j;
          for (;;) {
            if (this.newline()) continue;
            if (this.peek() !== " " && this.peek() !== "\t") break;
            this.i++;
          }
          continue;
        }
        this.i++;
        out += this.escape();
        continue;
      }
      out += c;
      this.i++;
    }
  }

  multiLiteral(): string {
    this.i += 3;
    this.newline();
    const end = this.s.indexOf("'''", this.i);
    if (end < 0) this.fail("unterminated multi-line string");
    let close = end;
    while (this.s[close + 3] === "'" && close - end < 2) close++;
    const out = this.s.slice(this.i, close);
    this.i = close + 3;
    return out;
  }

  value(): unknown {
    const c = this.peek();
    if (this.startsWith('"""')) return this.multiBasic();
    if (c === '"') return this.basicString();
    if (this.startsWith("'''")) return this.multiLiteral();
    if (c === "'") return this.literalString();
    if (c === "[") return this.array();
    if (c === "{") return this.inlineTable();
    if (this.startsWith("true") && !BARE.test(this.peek(4))) {
      this.i += 4;
      return true;
    }
    if (this.startsWith("false") && !BARE.test(this.peek(5))) {
      this.i += 5;
      return false;
    }
    return this.scalar();
  }

  array(): unknown[] {
    this.i++;
    const out: unknown[] = [];
    for (;;) {
      this.blank();
      if (this.peek() === "]") {
        this.i++;
        return out;
      }
      out.push(this.value());
      this.blank();
      if (this.peek() === ",") {
        this.i++;
        continue;
      }
      if (this.peek() === "]") {
        this.i++;
        return out;
      }
      this.fail("expected , or ] in array");
    }
  }

  inlineTable(): Record<string, unknown> {
    this.i++;
    const out: Record<string, unknown> = {};
    this.blank();
    if (this.peek() === "}") {
      this.i++;
      return out;
    }
    for (;;) {
      this.blank();
      const k = this.key();
      if (this.peek() !== "=") this.fail("expected = in inline table");
      this.i++;
      this.ws();
      assign(out, k, this.value(), () => this.fail(`duplicate key ${k.join(".")}`));
      this.blank();
      if (this.peek() === ",") {
        this.i++;
        continue;
      }
      if (this.peek() === "}") {
        this.i++;
        return out;
      }
      this.fail("expected , or } in inline table");
    }
  }

  /** scalar reads a number, special float or date/time token. */
  scalar(): unknown {
    const start = this.i;
    while (/[0-9A-Za-z_:.+-]/.test(this.peek())) this.i++;
    let tok = this.s.slice(start, this.i);
    // A date may be followed by a space and a time (RFC 3339 with a space).
    if (/^\d{4}-\d{2}-\d{2}$/.test(tok) && this.peek() === " " && /\d/.test(this.peek(1))) {
      const t0 = this.i + 1;
      let j = t0;
      while (/[0-9:.+Z-]/i.test(this.s[j] ?? "")) j++;
      tok += " " + this.s.slice(t0, j);
      this.i = j;
    }
    if (!tok) this.fail("expected a value");
    if (/^\d{4}-\d{2}-\d{2}|^\d{2}:\d{2}/.test(tok)) return tok; // date/time kept as text
    const t = tok.replace(/_/g, "");
    if (/^[+-]?(inf|nan)$/.test(t)) return t.includes("nan") ? NaN : t.startsWith("-") ? -Infinity : Infinity;
    if (/^0x[0-9A-Fa-f]+$/.test(t)) return parseInt(t.slice(2), 16);
    if (/^0o[0-7]+$/.test(t)) return parseInt(t.slice(2), 8);
    if (/^0b[01]+$/.test(t)) return parseInt(t.slice(2), 2);
    if (/^[+-]?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?$/.test(t)) return Number(t);
    return this.fail(`invalid value ${JSON.stringify(tok)}`);
  }
}

function assign(obj: Record<string, unknown>, key: string[], v: unknown, dup: () => never): void {
  let o = obj;
  for (let i = 0; i < key.length - 1; i++) {
    const k = key[i];
    const next = o[k];
    if (next === undefined) {
      const t: Record<string, unknown> = {};
      o[k] = t;
      o = t;
    } else if (next && typeof next === "object" && !Array.isArray(next)) {
      o = next as Record<string, unknown>;
    } else dup();
  }
  const last = key[key.length - 1];
  if (last in o) dup();
  o[last] = v;
}

/** readToml extracts the file facts; a document it cannot read yields
 * ok: false and empty facts (the server reports the actual error). */
export function readToml(src: string): TomlFacts {
  const keys = new Set<string>();
  const arrays = new Map<string, Array<Record<string, unknown>>>();
  const r = new Reader(src.charCodeAt(0) === 0xfeff ? src.slice(1) : src);
  let table: string[] = [];
  let block: Record<string, unknown> | null = null;
  try {
    for (;;) {
      r.blank();
      if (r.eof()) break;
      if (r.peek() === "[") {
        const isArray = r.peek(1) === "[";
        r.i += isArray ? 2 : 1;
        const path = r.key();
        if (isArray ? !r.startsWith("]]") : r.peek() !== "]") r.fail("unterminated table header");
        r.i += isArray ? 2 : 1;
        r.endOfLine();
        table = path;
        if (isArray) {
          const k = pathKey(path);
          block = {};
          const list = arrays.get(k) ?? [];
          list.push(block);
          arrays.set(k, list);
        } else block = null;
        continue;
      }
      const k = r.key();
      if (r.peek() !== "=") r.fail("expected =");
      r.i++;
      r.ws();
      const v = r.value();
      r.endOfLine();
      if (block) {
        if (k.length === 1) block[k[0]] = v;
      } else keys.add(pathKey([...table, ...k]));
    }
  } catch (e) {
    if (e instanceof TomlError) return { ok: false, error: e.message, keys: new Set(), arrays: new Map() };
    throw e;
  }
  return { ok: true, keys, arrays };
}

/** blockIds lists the string values of key in the [[path]] blocks. */
export function blockIds(f: TomlFacts, path: string[], key: string): Set<string> {
  const out = new Set<string>();
  for (const b of f.arrays.get(pathKey(path)) ?? []) {
    const v = b[key];
    if (typeof v === "string") out.add(v);
  }
  return out;
}
