// Uncontrolled-by-the-model inputs for the rule and check forms: the form
// keeps its own state and stages one upsert when submitted.
import { useId, type ReactNode } from "react";

export const toLines = (xs: string[] | null | undefined): string => (xs ?? []).join("\n");
export const fromLines = (s: string): string[] =>
  s
    .split("\n")
    .map((x) => x.trim())
    .filter(Boolean);
export const fromList = (s: string): string[] =>
  s
    .split(/[,\n]/)
    .map((x) => x.trim())
    .filter(Boolean);

export function FormText({
  label,
  value,
  onChange,
  placeholder,
  mono,
  hint,
  readOnly,
  required,
  wide,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  placeholder?: string;
  mono?: boolean;
  hint?: ReactNode;
  readOnly?: boolean;
  required?: boolean;
  wide?: boolean;
}) {
  const id = useId();
  return (
    <div className={wide ? "cv-field cv-field-wide" : "cv-field"}>
      <label htmlFor={id} className="cv-label">
        {label}
      </label>
      <input
        id={id}
        className={mono ? "x-input mono" : "x-input"}
        value={value}
        placeholder={placeholder}
        readOnly={readOnly}
        required={required}
        aria-describedby={hint ? `${id}-hint` : undefined}
        spellCheck={false}
        onChange={(e) => onChange(e.target.value)}
      />
      {hint ? (
        <span id={`${id}-hint`} className="cv-note">
          {hint}
        </span>
      ) : null}
    </div>
  );
}

export function FormLines({ label, value, onChange, placeholder, hint }: { label: string; value: string; onChange: (v: string) => void; placeholder?: string; hint?: ReactNode }) {
  const id = useId();
  const n = fromLines(value).length;
  return (
    <div className="cv-field">
      <div className="cv-field-top">
        <label htmlFor={id} className="cv-label">
          {label}
        </label>
        <span className="x-faint x-small">{n ? n : ""}</span>
      </div>
      <textarea
        id={id}
        className="x-input mono cv-lines"
        value={value}
        placeholder={placeholder}
        rows={Math.min(8, Math.max(3, value.split("\n").length + 1))}
        aria-describedby={`${id}-hint`}
        spellCheck={false}
        onChange={(e) => onChange(e.target.value)}
      />
      <span id={`${id}-hint`} className="cv-note">
        {hint ?? "One per line."}
      </span>
    </div>
  );
}

export function FormSelect({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: string;
  options: Array<{ value: string; label: string; note?: string }>;
  onChange: (v: string) => void;
}) {
  const id = useId();
  const note = options.find((o) => o.value === value)?.note;
  return (
    <div className="cv-field">
      <label htmlFor={id} className="cv-label">
        {label}
      </label>
      <select id={id} className="x-input" value={value} aria-describedby={note ? `${id}-note` : undefined} onChange={(e) => onChange(e.target.value)}>
        {options.some((o) => o.value === value) ? null : <option value={value}>{value || "choose"}</option>}
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
      {note ? (
        <span id={`${id}-note`} className="cv-note">
          {note}
        </span>
      ) : null}
    </div>
  );
}

/** FormChecks is a labelled group of checkboxes over a set of names. */
export function FormChecks({ label, names, value, onChange, hint }: { label: string; names: string[]; value: string[]; onChange: (v: string[]) => void; hint?: ReactNode }) {
  const id = useId();
  return (
    <fieldset className="cv-field cv-field-wide cv-checks" aria-describedby={hint ? `${id}-hint` : undefined}>
      <legend className="cv-label">{label}</legend>
      <div className="cv-check-row">
        {names.map((n) => (
          <label key={n} className="cv-check">
            <input type="checkbox" checked={value.includes(n)} onChange={(e) => onChange(e.target.checked ? [...value, n] : value.filter((x) => x !== n))} />
            <code className="x-mono">{n}</code>
          </label>
        ))}
      </div>
      {hint ? (
        <span id={`${id}-hint`} className="cv-note">
          {hint}
        </span>
      ) : null}
    </fieldset>
  );
}

export function FormBool({ label, value, onChange, hint }: { label: string; value: boolean; onChange: (v: boolean) => void; hint?: ReactNode }) {
  const id = useId();
  return (
    <div className="cv-field cv-field-bool">
      <label className="cv-check" htmlFor={id}>
        <input id={id} type="checkbox" checked={value} aria-describedby={hint ? `${id}-hint` : undefined} onChange={(e) => onChange(e.target.checked)} />
        <span>{label}</span>
      </label>
      {hint ? (
        <span id={`${id}-hint`} className="cv-note">
          {hint}
        </span>
      ) : null}
    </div>
  );
}

/** summarize renders the first few entries of a list and how many more. */
export function summarize(xs: string[] | null | undefined, n = 3): ReactNode {
  const list = xs ?? [];
  if (!list.length) return <span className="x-faint">—</span>;
  const head = list.slice(0, n);
  return (
    <span title={list.join("\n")}>
      {head.map((x, i) => (
        <span key={i}>
          {i ? ", " : null}
          <code className="x-mono">{x}</code>
        </span>
      ))}
      {list.length > n ? <span className="x-muted"> +{list.length - n} more</span> : null}
    </span>
  );
}
