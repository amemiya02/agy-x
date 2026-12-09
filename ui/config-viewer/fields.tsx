// Field controls bound to one config path. Each change stages a `set`
// edit (coalesced per path); Reset stages a `delete` for a key the file
// defines; Undo drops the pending edit for the path.
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { Badge } from "@shared/ui";
import { editKey, inFile, parseDuration, sameValue, type ValueKind } from "./edits";
import { issuesAt, useModel } from "./model";
import type { EditValue } from "./types";

const dotted = (path: readonly string[]) => path.join(".");

/** FieldMeta shows where the value comes from and offers Undo / Reset. */
function FieldMeta({ path, label }: { path: string[]; label: string }) {
  const m = useModel();
  const p = m.proposed(path);
  const defined = inFile(m.ctx, path);
  return (
    <span className="cv-meta">
      {p.state === "set" ? <Badge tone="info">edited</Badge> : null}
      {p.state === "reset" ? (
        <Badge tone="warn" title="Removed from this file on save; the inherited value applies">
          reset
        </Badge>
      ) : null}
      {p.state === "base" && defined ? <Badge title="Set in this file (overrides the built-in default)">file</Badge> : null}
      {p.state !== "base" ? (
        <button type="button" className="cv-link" disabled={m.locked} aria-label={`Undo the change to ${label}`} onClick={() => m.undo(editKey({ op: "delete", path }))}>
          Undo
        </button>
      ) : defined ? (
        <button
          type="button"
          className="cv-link"
          disabled={m.locked}
          aria-label={`Reset ${label} to the inherited value`}
          title="Remove this key from the file so the inherited value applies"
          onClick={() => m.reset(path)}
        >
          Reset
        </button>
      ) : null}
    </span>
  );
}

/** FieldNote shows the local parse error, else the first server issue for
 * the path, else the hint. */
function FieldNote({ id, path, error, hint }: { id: string; path: string[]; error?: string; hint?: ReactNode }) {
  const m = useModel();
  const issue = issuesAt(m.issues, dotted(path))[0];
  if (error) {
    return (
      <span id={id} className="cv-note cv-note-error" role="alert">
        {error}
      </span>
    );
  }
  if (issue) {
    return (
      <span id={id} className={issue.severity === "error" ? "cv-note cv-note-error" : "cv-note cv-note-warn"}>
        {issue.message}
      </span>
    );
  }
  return hint ? (
    <span id={id} className="cv-note">
      {hint}
    </span>
  ) : null;
}

function Shell({ id, path, label, children, note }: { id: string; path: string[]; label: string; children: ReactNode; note: ReactNode }) {
  return (
    <div className="cv-field">
      <div className="cv-field-top">
        <label htmlFor={id} className="cv-label">
          {label}
        </label>
        <FieldMeta path={path} label={label} />
      </div>
      {children}
      {note}
    </div>
  );
}

export function TextField({ path, label, hint, placeholder, mono }: { path: string[]; label: string; hint?: ReactNode; placeholder?: string; mono?: boolean }) {
  const m = useModel();
  const id = useId();
  const p = m.proposed(path);
  const value = p.state === "reset" ? "" : String(p.value ?? "");
  return (
    <Shell id={id} path={path} label={label} note={<FieldNote id={`${id}-note`} path={path} hint={hint} />}>
      <input
        id={id}
        className={mono ? "x-input mono" : "x-input"}
        value={value}
        placeholder={p.state === "reset" ? "inherited value" : placeholder}
        aria-describedby={`${id}-note`}
        disabled={m.locked}
        spellCheck={false}
        onChange={(e) => m.set(path, e.target.value, "text")}
      />
    </Shell>
  );
}

type Parsed = { ok: true; value: EditValue } | { ok: false; error: string };

function parseAs(text: string, kind: "int" | "float" | "duration"): Parsed {
  const t = text.trim();
  if (kind === "duration") {
    return parseDuration(t) === null ? { ok: false, error: "Enter a duration such as 90s, 15m or 1h30m." } : { ok: true, value: t };
  }
  if (kind === "int") {
    return /^[+-]?\d+$/.test(t) && Number.isSafeInteger(Number(t)) ? { ok: true, value: Number(t) } : { ok: false, error: "Enter a whole number." };
  }
  return /^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/.test(t) ? { ok: true, value: Number(t) } : { ok: false, error: "Enter a number." };
}

/** ParsedField edits numbers and durations: the text is kept locally while
 * it does not parse, and only a parsed value becomes an edit. */
export function ParsedField({ path, label, kind, hint, placeholder }: { path: string[]; label: string; kind: "int" | "float" | "duration"; hint?: ReactNode; placeholder?: string }) {
  const m = useModel();
  const id = useId();
  const p = m.proposed(path);
  const shown = p.state === "reset" ? "" : p.value == null ? "" : String(p.value);
  const [text, setText] = useState(shown);
  const [error, setError] = useState<string>();
  // Follow outside changes (undo, reload) unless the text already means
  // the same value (90s vs 1m30s).
  useEffect(() => {
    setText((t) => {
      const v = parseAs(t, kind);
      return p.state !== "reset" && v.ok && sameValue(v.value, p.value, kind) ? t : shown;
    });
    setError(undefined);
  }, [shown, p.state, kind]);
  return (
    <Shell id={id} path={path} label={label} note={<FieldNote id={`${id}-note`} path={path} error={error} hint={hint} />}>
      <input
        id={id}
        className="x-input mono cv-num"
        inputMode={kind === "duration" ? "text" : kind === "int" ? "numeric" : "decimal"}
        value={text}
        placeholder={p.state === "reset" ? "inherited value" : placeholder}
        aria-invalid={error ? true : undefined}
        aria-describedby={`${id}-note`}
        disabled={m.locked}
        spellCheck={false}
        onChange={(e) => {
          const t = e.target.value;
          setText(t);
          const v = parseAs(t, kind);
          if (!v.ok) {
            setError(v.error);
            return;
          }
          setError(undefined);
          m.set(path, v.value, kind as ValueKind);
        }}
      />
    </Shell>
  );
}

export function BoolField({ path, label, hint }: { path: string[]; label: string; hint?: ReactNode }) {
  const m = useModel();
  const id = useId();
  const ref = useRef<HTMLInputElement>(null);
  const p = m.proposed(path);
  useEffect(() => {
    if (ref.current) ref.current.indeterminate = p.state === "reset";
  }, [p.state]);
  return (
    <div className="cv-field cv-field-bool">
      <div className="cv-field-top">
        <label className="cv-check" htmlFor={id}>
          <input
            ref={ref}
            id={id}
            type="checkbox"
            checked={p.state !== "reset" && p.value === true}
            aria-describedby={`${id}-note`}
            disabled={m.locked}
            onChange={(e) => m.set(path, e.target.checked, "bool")}
          />
          <span>{label}</span>
        </label>
        <FieldMeta path={path} label={label} />
      </div>
      <FieldNote id={`${id}-note`} path={path} hint={hint} />
    </div>
  );
}

export interface Option {
  value: string;
  label: string;
  /** What the value means; shown under the select while it is chosen. */
  note?: string;
}

export function SelectField({ path, label, options, hint }: { path: string[]; label: string; options: Option[]; hint?: ReactNode }) {
  const m = useModel();
  const id = useId();
  const p = m.proposed(path);
  const value = p.state === "reset" ? "" : String(p.value ?? "");
  const chosen = options.find((o) => o.value === value);
  const known = !!chosen;
  return (
    <Shell id={id} path={path} label={label} note={<FieldNote id={`${id}-note`} path={path} hint={chosen?.note ?? hint} />}>
      <select id={id} className="x-input" value={value} aria-describedby={`${id}-note`} disabled={m.locked} onChange={(e) => m.set(path, e.target.value, "text")}>
        {p.state === "reset" ? (
          <option value="" disabled>
            inherited value
          </option>
        ) : null}
        {!known && value !== "" ? <option value={value}>{value} (not a known value)</option> : null}
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
    </Shell>
  );
}

/** ListField edits an array of strings as removable items plus an input
 * that adds one (Enter or Add). */
export function ListField({
  path,
  label,
  hint,
  placeholder,
  suggestions,
}: {
  path: string[];
  label: string;
  hint?: ReactNode;
  placeholder?: string;
  suggestions?: string[];
}) {
  const m = useModel();
  const id = useId();
  const p = m.proposed(path);
  const items = p.state === "reset" ? [] : Array.isArray(p.value) ? (p.value as string[]) : [];
  const [text, setText] = useState("");
  const [error, setError] = useState<string>();
  const add = () => {
    const v = text.trim();
    if (!v) return;
    if (items.includes(v)) {
      setError(`${v} is already in the list.`);
      return;
    }
    setError(undefined);
    setText("");
    m.set(path, [...items, v], "list");
  };
  return (
    <div className="cv-field cv-field-wide">
      <div className="cv-field-top">
        <label htmlFor={id} className="cv-label">
          {label}
        </label>
        <span className="x-faint x-small">{p.state === "reset" ? "inherited" : items.length}</span>
        <FieldMeta path={path} label={label} />
      </div>
      {items.length ? (
        <ul className="cv-chips" aria-label={`${label}: ${items.length} ${items.length === 1 ? "entry" : "entries"}`}>
          {items.map((it, i) => (
            <li key={`${i}:${it}`} className="cv-chip">
              <code>{it}</code>
              <button
                type="button"
                className="cv-chip-x"
                aria-label={`Remove ${it} from ${label}`}
                disabled={m.locked}
                onClick={() => m.set(path, items.filter((_, j) => j !== i), "list")}
              >
                ×
              </button>
            </li>
          ))}
        </ul>
      ) : (
        <span className="x-faint x-small">{p.state === "reset" ? "Removed from this file: the inherited list applies." : "Empty."}</span>
      )}
      <div className="cv-add">
        <input
          id={id}
          className="x-input mono x-grow"
          value={text}
          placeholder={placeholder ?? "Add an entry"}
          list={suggestions?.length ? `${id}-list` : undefined}
          aria-describedby={`${id}-note`}
          disabled={m.locked}
          spellCheck={false}
          onChange={(e) => {
            setText(e.target.value);
            setError(undefined);
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              add();
            }
          }}
        />
        {suggestions?.length ? (
          <datalist id={`${id}-list`}>
            {suggestions.map((s) => (
              <option key={s} value={s} />
            ))}
          </datalist>
        ) : null}
        <button type="button" className="x-btn" disabled={m.locked || !text.trim()} aria-label={`Add to ${label}`} onClick={add}>
          Add
        </button>
      </div>
      <FieldNote id={`${id}-note`} path={path} error={error} hint={hint} />
    </div>
  );
}

export function Fields({ children }: { children: ReactNode }) {
  return <div className="cv-fields">{children}</div>;
}
