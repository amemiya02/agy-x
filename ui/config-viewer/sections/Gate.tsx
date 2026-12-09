// [gate] settings and [[gate.checks]]. Checks merge by name across layers:
// a built-in check (not in this file) can be overridden or disabled with an
// upsert but not deleted; a check block in this file can be removed.
import { useState } from "react";
import { Badge, Button, ConfirmButton, Section, Table, type Column } from "@shared/ui";
import { baseCheck, normalizeCheck, parseDuration } from "../edits";
import { BoolField, Fields, ParsedField } from "../fields";
import { FormBool, FormChecks, FormLines, FormText, fromLines, fromList, summarize, toLines } from "../forms";
import { issuesAt, useModel } from "../model";
import type { CheckInput, ConfigIssue, GateCheck } from "../types";

type RowState = "base" | "new" | "edited" | "deleted";

interface CheckRow {
  check: GateCheck | CheckInput;
  state: RowState;
  /** The file has a [[gate.checks]] block with this name. */
  inFile: boolean;
  issues: ConfigIssue[];
}

type FormMode = { mode: "new" } | { mode: "edit"; name: string };

const asInput = (c: GateCheck | CheckInput): CheckInput => normalizeCheck({ ...c, match: c.match ?? [] });

export function GateSection() {
  const m = useModel();
  const { base, file } = m.ctx;
  const [form, setForm] = useState<FormMode | null>(null);

  const pending = new Map<string, (typeof m.edits)[number]>();
  for (const e of m.edits) {
    if (e.op === "check.upsert") pending.set(e.check.name, e);
    if (e.op === "check.delete") pending.set(e.id, e);
  }
  const rows: CheckRow[] = (base.gate.checks ?? []).map((c) => {
    const e = pending.get(c.name);
    const inFile = file.checks.has(c.name);
    if (e?.op === "check.delete") return { check: c, state: "deleted", inFile, issues: [] };
    if (e?.op === "check.upsert") return { check: e.check, state: "edited", inFile, issues: [] };
    return { check: c, state: "base", inFile, issues: [] };
  });
  for (const [name, e] of pending) {
    if (e.op === "check.upsert" && !baseCheck(base, name)) rows.push({ check: e.check, state: "new", inFile: false, issues: [] });
  }
  // Issues address checks by index in the merged list (gate.checks[i]).
  // Without pending removals that list is these rows in order: overrides
  // keep their place and new blocks merge in at the end.
  if (![...pending.values()].some((e) => e.op === "check.delete")) {
    rows.forEach((r, i) => (r.issues = issuesAt(m.issues, `gate.checks[${i}]`)));
  }

  const toggle = (r: CheckRow) => m.stage({ op: "check.upsert", check: { ...asInput(r.check), disabled: !r.check.disabled } });

  const columns: Column<CheckRow>[] = [
    {
      key: "name",
      label: "Check",
      render: (r) => {
        const issues = r.issues;
        return (
          <span className={r.state === "deleted" ? "x-row cv-struck" : "x-row"}>
            <code className="x-mono">{r.check.name}</code>
            {r.state === "new" ? <Badge tone="info">new</Badge> : null}
            {r.state === "edited" ? <Badge tone="info">edited</Badge> : null}
            {r.state === "deleted" ? <Badge tone="danger">removed</Badge> : null}
            {r.state !== "new" ? (
              r.inFile ? (
                <Badge title="Defined in this file">file</Badge>
              ) : (
                <Badge title="Built-in check; changes are saved as an override in this file">built-in</Badge>
              )
            ) : null}
            {r.check.disabled ? <Badge tone="warn">disabled</Badge> : null}
            {issues.length ? (
              <Badge tone={issues.some((i) => i.severity === "error") ? "danger" : "warn"} title={issues.map((i) => i.message).join("\n")}>
                {issues.length} {issues.length === 1 ? "issue" : "issues"}
              </Badge>
            ) : null}
          </span>
        );
      },
    },
    {
      key: "command",
      label: "Command",
      render: (r) => (
        <code className="x-mono" title={r.check.command}>
          {r.check.command}
        </code>
      ),
    },
    { key: "match", label: "Files", render: (r) => summarize(r.check.match, 2) },
    {
      key: "when",
      label: "Requires",
      render: (r) => (
        <span className="cv-stack">
          {r.check.languages?.length ? summarize(r.check.languages, 2) : null}
          {r.check.require_file ? (
            <span className="x-small">
              <code className="x-mono">{r.check.require_file}</code>
            </span>
          ) : null}
          {!r.check.languages?.length && !r.check.require_file ? <span className="x-faint">—</span> : null}
        </span>
      ),
    },
    { key: "timeout", label: "Timeout", align: "right", render: (r) => <span className="x-num">{r.check.timeout && parseDuration(r.check.timeout) ? r.check.timeout : "gate default"}</span> },
    {
      key: "actions",
      label: <span className="cv-sr">Actions</span>,
      align: "right",
      render: (r) => {
        const name = r.check.name;
        if (r.state === "deleted") {
          return (
            <Button kind="ghost" disabled={m.locked} testId={`action-restore-check-${name}`} title={`Keep check ${name}`} onClick={() => m.undo(`check:${name}`)}>
              Restore
            </Button>
          );
        }
        return (
          <span className="cv-actions">
            <Button kind="ghost" disabled={m.locked} testId={`action-edit-check-${name}`} title={`Edit check ${name}`} onClick={() => setForm({ mode: "edit", name })}>
              Edit
            </Button>
            <Button kind="ghost" disabled={m.locked} testId={`action-toggle-check-${name}`} title={r.check.disabled ? `Enable check ${name}` : `Disable check ${name}`} onClick={() => toggle(r)}>
              {r.check.disabled ? "Enable" : "Disable"}
            </Button>
            {r.inFile || r.state === "new" ? (
              <ConfirmButton
                disabled={m.locked}
                testId={`action-delete-check-${name}`}
                title={r.state === "new" ? `Discard the new check ${name}` : `Remove the ${name} block from this file; a built-in check with this name, if any, applies again`}
                confirm={r.state === "new" ? "Discard" : "Remove"}
                onConfirm={() => {
                  m.stage({ op: "check.delete", id: name });
                  if (form?.mode === "edit" && form.name === name) setForm(null);
                }}
              >
                {r.state === "new" ? "Discard" : "Remove"}
              </ConfirmButton>
            ) : null}
          </span>
        );
      },
    },
  ];

  const current = form?.mode === "edit" ? rows.find((r) => r.check.name === form.name) : undefined;
  return (
    <>
      <Section title="Quality gate">
        <Fields>
          <BoolField path={["gate", "enabled"]} label="Gate enabled" hint="Runs the checks that match the changed files when the agent stops." />
          <ParsedField path={["gate", "max_attempts"]} label="Max attempts" kind="int" hint="Failed runs before the gate lets the agent stop." />
          <ParsedField path={["gate", "timeout"]} label="Timeout" kind="duration" placeholder="2m" hint="Default per-check timeout." />
          <ParsedField path={["gate", "max_report_bytes"]} label="Max report bytes" kind="int" hint="Failure output sent back to the agent." />
        </Fields>
      </Section>
      <Section
        title={`Checks (${rows.length})`}
        actions={
          <Button testId="action-add-check" disabled={m.locked || form?.mode === "new"} onClick={() => setForm({ mode: "new" })}>
            Add check
          </Button>
        }
      >
        <p className="x-muted x-small cv-lead">
          Command templates may use <code className="x-mono">{"{files}"}</code> <code className="x-mono">{"{dirs}"}</code> <code className="x-mono">{"{packages}"}</code>{" "}
          <code className="x-mono">{"{root}"}</code>. Built-in checks can be overridden or disabled here, not deleted.
        </p>
        {form && (form.mode === "new" || current) ? (
          <CheckForm key={form.mode === "new" ? "new" : `edit:${form.name}`} mode={form.mode} initial={current?.check} onClose={() => setForm(null)} />
        ) : null}
        <Table testId="checks" columns={columns} rows={rows} rowKey={(r) => r.check.name} empty="No gate checks. Add one to run it when the agent stops." />
      </Section>
    </>
  );
}

function CheckForm({ mode, initial, onClose }: { mode: FormMode["mode"]; initial?: GateCheck | CheckInput; onClose: () => void }) {
  const m = useModel();
  const [name, setName] = useState(initial?.name ?? "");
  const [command, setCommand] = useState(initial?.command ?? "");
  const [match, setMatch] = useState(toLines(initial?.match));
  const [languages, setLanguages] = useState((initial?.languages ?? []).join(", "));
  const [requireFile, setRequireFile] = useState(initial?.require_file ?? "");
  const initialTimeout = initial?.timeout && parseDuration(initial.timeout) ? initial.timeout : "";
  const [timeout, setTimeoutText] = useState(initialTimeout);
  const [profiles, setProfiles] = useState(initial?.profiles ?? []);
  const [disabled, setDisabled] = useState(!!initial?.disabled);
  const [error, setError] = useState<string>();

  // Not a <form> submit: MCP App frames are sandboxed without allow-forms,
  // which blocks form submission (and its submit event) entirely.
  const submit = () => {
    const t = timeout.trim();
    if (t && parseDuration(t) === null) return setError("Timeout must be a duration such as 90s or 2m, or empty for the gate default.");
    const check = normalizeCheck({
      name,
      command,
      match: fromLines(match),
      languages: fromList(languages),
      require_file: requireFile,
      timeout: t,
      profiles,
      disabled,
    });
    if (!check.name) return setError("The check needs a name.");
    if (!check.command) return setError("The check needs a command.");
    if (!check.match.length) return setError("Add at least one file glob.");
    if (mode === "new") {
      const taken = (m.ctx.base.gate.checks ?? []).some((c) => c.name === check.name) || m.edits.some((e) => e.op === "check.upsert" && e.check.name === check.name);
      if (taken) return setError(`A check named ${check.name} exists; edit that check instead.`);
    }
    m.stage({ op: "check.upsert", check });
    onClose();
  };

  const title = mode === "new" ? "New check" : `Edit check ${initial?.name}`;
  return (
    <section className="cv-form" role="form" aria-label={title} data-testid="check-form">
      <h4>{title}</h4>
      <div className="cv-fields">
        <FormText label="Name" value={name} onChange={setName} mono required readOnly={mode !== "new"} />
        <FormText label="Timeout" value={timeout} onChange={setTimeoutText} mono placeholder="gate default" hint="A duration such as 90s; empty uses the gate timeout." />
        <FormText label="Command" value={command} onChange={setCommand} mono required wide placeholder="go vet {packages}" />
        <FormLines label="File globs" value={match} onChange={setMatch} placeholder="**/*.go" hint="The check runs when a changed file matches; one glob per line." />
        <FormText label="Languages" value={languages} onChange={setLanguages} mono placeholder="go, typescript" hint="Comma separated." />
        <FormText label="Required file" value={requireFile} onChange={setRequireFile} mono placeholder="go.mod" hint="Only runs when this file exists at the root." />
        {m.profileNames.length ? <FormChecks label="Only in profiles" names={m.profileNames} value={profiles} onChange={setProfiles} hint="None checked: the check runs in every profile." /> : null}
        <FormBool label="Disabled" value={disabled} onChange={setDisabled} />
      </div>
      {error ? (
        <p className="cv-note cv-note-error" role="alert">
          {error}
        </p>
      ) : null}
      <div className="cv-form-actions">
        <Button kind="primary" testId="action-stage-check" onClick={submit}>
          {mode === "new" ? "Add to pending edits" : "Update pending edits"}
        </Button>
        <Button kind="ghost" testId="action-cancel-check" onClick={onClose}>
          Cancel
        </Button>
      </div>
    </section>
  );
}
