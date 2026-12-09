// [[rules]]: the file's rules (add, edit, delete through rule.upsert /
// rule.delete) followed by the managed rules, which are read-only.
import { useState } from "react";
import { Badge, Button, ConfirmButton, Section, Table, decisionTone, type Column } from "@shared/ui";
import { clampText } from "@shared/format";
import { baseRule, managedRules, normalizeRule, userRules } from "../edits";
import { FormBool, FormChecks, FormLines, FormSelect, FormText, fromLines, fromList, summarize, toLines } from "../forms";
import { issuesAt, useModel } from "../model";
import type { PolicyRule, RuleInput } from "../types";
import { DECISIONS, TOOL_SELECTORS } from "./options";

type RowState = "base" | "new" | "edited" | "deleted" | "managed";

interface RuleRow {
  rule: PolicyRule | RuleInput;
  state: RowState;
}

const STATE_BADGE: Partial<Record<RowState, { tone: "info" | "warn" | "danger"; label: string }>> = {
  new: { tone: "info", label: "new" },
  edited: { tone: "info", label: "edited" },
  deleted: { tone: "danger", label: "deleted" },
};

type FormMode = { mode: "new" } | { mode: "edit"; id: string } | { mode: "view"; id: string };

export function RulesSection() {
  const m = useModel();
  const { base } = m.ctx;
  const [form, setForm] = useState<FormMode | null>(null);

  const pending = new Map<string, (typeof m.edits)[number]>();
  for (const e of m.edits) {
    if (e.op === "rule.upsert") pending.set(e.rule.id, e);
    if (e.op === "rule.delete") pending.set(e.id, e);
  }
  const rows: RuleRow[] = userRules(base).map((r) => {
    const e = pending.get(r.id);
    if (e?.op === "rule.delete") return { rule: r, state: "deleted" };
    if (e?.op === "rule.upsert") return { rule: e.rule, state: "edited" };
    return { rule: r, state: "base" };
  });
  for (const [id, e] of pending) {
    if (e.op === "rule.upsert" && !baseRule(base, id)) rows.push({ rule: e.rule, state: "new" });
  }
  const managed = managedRules(base);
  for (const r of managed) rows.push({ rule: r, state: "managed" });
  const userCount = rows.length - managed.length;

  const formRule = (f: FormMode): RuleRow | undefined => (f.mode === "new" ? undefined : rows.find((r) => r.rule.id === f.id));

  const columns: Column<RuleRow>[] = [
    {
      key: "id",
      label: "Rule",
      render: (r) => {
        const issues = issuesAt(m.issues, `rules.${r.rule.id}`);
        const badge = STATE_BADGE[r.state];
        return (
          <div className={r.state === "deleted" ? "cv-rule cv-struck" : "cv-rule"}>
            <span className="x-row">
              <code className="x-mono">{r.rule.id}</code>
              {r.state === "managed" ? <Badge title="Compiled into agy-x; cannot be changed or downgraded from configuration">managed</Badge> : null}
              {badge ? <Badge tone={badge.tone}>{badge.label}</Badge> : null}
              {r.rule.disabled ? <Badge tone="warn">disabled</Badge> : null}
              {issues.length ? (
                <Badge tone={issues.some((i) => i.severity === "error") ? "danger" : "warn"} title={issues.map((i) => i.message).join("\n")}>
                  {issues.length} {issues.length === 1 ? "issue" : "issues"}
                </Badge>
              ) : null}
            </span>
            {r.rule.description ? <span className="x-muted x-small">{clampText(r.rule.description, 140)}</span> : null}
          </div>
        );
      },
    },
    { key: "decision", label: "Decision", render: (r) => <Badge tone={decisionTone(r.rule.decision)}>{r.rule.decision}</Badge> },
    { key: "tools", label: "Tools", render: (r) => summarize(r.rule.tools, 4) },
    { key: "commands", label: "Commands", render: (r) => summarize(r.rule.commands, 2) },
    {
      key: "paths",
      label: "Paths",
      render: (r) => (
        <span className="cv-stack">
          {summarize(r.rule.paths, 2)}
          {r.rule.except_paths?.length ? <span className="x-muted x-small">except {summarize(r.rule.except_paths, 1)}</span> : null}
        </span>
      ),
    },
    {
      key: "reason",
      label: "Reason",
      render: (r) =>
        r.rule.reason ? (
          <span className="x-small" title={r.rule.reason}>
            {clampText(r.rule.reason, 110)}
          </span>
        ) : (
          <span className="x-faint">—</span>
        ),
    },
    {
      key: "actions",
      label: <span className="cv-sr">Actions</span>,
      align: "right",
      render: (r) => {
        const id = r.rule.id;
        if (r.state === "managed") {
          return (
            <Button kind="ghost" title={`View managed rule ${id}`} onClick={() => setForm({ mode: "view", id })}>
              View
            </Button>
          );
        }
        if (r.state === "deleted") {
          return (
            <Button kind="ghost" disabled={m.locked} testId={`action-restore-rule-${id}`} title={`Keep rule ${id}`} onClick={() => m.undo(`rule:${id}`)}>
              Restore
            </Button>
          );
        }
        return (
          <span className="cv-actions">
            <Button kind="ghost" disabled={m.locked} testId={`action-edit-rule-${id}`} title={`Edit rule ${id}`} onClick={() => setForm({ mode: "edit", id })}>
              Edit
            </Button>
            <ConfirmButton
              disabled={m.locked}
              testId={`action-delete-rule-${id}`}
              title={r.state === "new" ? `Discard the new rule ${id}` : `Delete rule ${id} from this file`}
              confirm={r.state === "new" ? "Discard" : "Delete"}
              onConfirm={() => {
                m.stage({ op: "rule.delete", id });
                if (form && form.mode !== "new" && form.id === id) setForm(null);
              }}
            >
              {r.state === "new" ? "Discard" : "Delete"}
            </ConfirmButton>
          </span>
        );
      },
    },
  ];

  const current = form ? formRule(form) : undefined;
  return (
    <Section
      title={`Rules (${userCount} in this file, ${managed.length} managed)`}
      actions={
        <Button testId="action-add-rule" disabled={m.locked || form?.mode === "new"} onClick={() => setForm({ mode: "new" })}>
          Add rule
        </Button>
      }
    >
      <p className="x-muted x-small cv-lead">
        A rule matches when every matcher it sets (tools, commands, paths) matches. Rules in this file come first; managed rules are built in and always apply.
      </p>
      {form && (form.mode === "new" || current) ? (
        <RuleForm
          key={form.mode === "new" ? "new" : `${form.mode}:${form.id}`}
          mode={form.mode}
          initial={current?.rule}
          onClose={() => setForm(null)}
        />
      ) : null}
      <Table testId="rules" columns={columns} rows={rows} rowKey={(r) => `${r.state === "managed" ? "m" : "u"}:${r.rule.id}`} empty="No rules." />
    </Section>
  );
}

function RuleForm({ mode, initial, onClose }: { mode: FormMode["mode"]; initial?: PolicyRule | RuleInput; onClose: () => void }) {
  const m = useModel();
  const readOnly = mode === "view";
  const [id, setId] = useState(initial?.id ?? "");
  const [description, setDescription] = useState(initial?.description ?? "");
  const [decision, setDecision] = useState(initial?.decision ?? "ask");
  const [reason, setReason] = useState(initial?.reason ?? "");
  const initialTools = initial?.tools ?? [];
  const [tools, setTools] = useState(initialTools.filter((t) => TOOL_SELECTORS.includes(t)));
  const [extraTools, setExtraTools] = useState(initialTools.filter((t) => !TOOL_SELECTORS.includes(t)).join(", "));
  const [commands, setCommands] = useState(toLines(initial?.commands));
  const [paths, setPaths] = useState(toLines(initial?.paths));
  const [except, setExcept] = useState(toLines(initial?.except_paths));
  const [profiles, setProfiles] = useState(initial?.profiles ?? []);
  const [disabled, setDisabled] = useState(!!initial?.disabled);
  const [error, setError] = useState<string>();

  // Not a <form> submit: MCP App frames are sandboxed without allow-forms,
  // which blocks form submission (and its submit event) entirely.
  const submit = () => {
    if (readOnly) return;
    const rule = normalizeRule({
      id,
      description,
      decision,
      reason,
      tools: [...tools, ...fromList(extraTools)],
      commands: fromLines(commands),
      paths: fromLines(paths),
      except_paths: fromLines(except),
      profiles,
      disabled,
    });
    if (!rule.id) return setError("The rule needs an id.");
    if (rule.id.startsWith("managed.")) return setError("Ids starting with managed. are reserved for built-in rules.");
    if (mode === "new") {
      const taken = userRules(m.ctx.base).some((r) => r.id === rule.id) || m.edits.some((e) => e.op === "rule.upsert" && e.rule.id === rule.id);
      if (taken) return setError(`A rule with id ${rule.id} exists; edit that rule instead.`);
    }
    if (!rule.tools && !rule.commands && !rule.paths) return setError("Set at least one matcher: tools, commands or paths.");
    m.stage({ op: "rule.upsert", rule });
    onClose();
  };

  const title = mode === "new" ? "New rule" : mode === "edit" ? `Edit rule ${initial?.id}` : `Managed rule ${initial?.id} (read-only)`;
  return (
    <section className="cv-form" role="form" aria-label={title} data-testid="rule-form">
      <h4>{title}</h4>
      <fieldset className="cv-plain" disabled={readOnly}>
        <div className="cv-fields">
          <FormText label="Id" value={id} onChange={setId} mono required readOnly={mode !== "new"} hint={mode === "new" ? "Unique; it identifies the rule's [[rules]] block." : undefined} />
          <FormSelect label="Decision" value={decision} options={DECISIONS} onChange={setDecision} />
          <FormText label="Description" value={description} onChange={setDescription} wide />
          <FormText label="Reason" value={reason} onChange={setReason} wide hint="Shown to the agent and the user when the rule decides." />
          <FormChecks label="Tools" names={TOOL_SELECTORS} value={tools} onChange={setTools} />
          <FormText label="Other tool names" value={extraTools} onChange={setExtraTools} mono wide placeholder="mcp_server_tool, other_tool" hint="MCP or host tool names, comma separated." />
          <FormLines label="Commands" value={commands} onChange={setCommands} placeholder="git push --force" hint="Command prefixes, one per line." />
          <FormLines label="Paths" value={paths} onChange={setPaths} placeholder="**/.env" hint="Glob patterns, one per line." />
          <FormLines label="Except paths" value={except} onChange={setExcept} placeholder="**/.env.example" hint="Globs excluded from Paths, one per line." />
          {m.profileNames.length ? <FormChecks label="Only in profiles" names={m.profileNames} value={profiles} onChange={setProfiles} hint="None checked: the rule applies in every profile." /> : null}
          <FormBool label="Disabled" value={disabled} onChange={setDisabled} hint="Keep the rule in the file but switch it off." />
        </div>
      </fieldset>
      {error ? (
        <p className="cv-note cv-note-error" role="alert">
          {error}
        </p>
      ) : null}
      <div className="cv-form-actions">
        {readOnly ? null : (
          <Button kind="primary" testId="action-stage-rule" onClick={submit}>
            {mode === "new" ? "Add to pending edits" : "Update pending edits"}
          </Button>
        )}
        <Button kind="ghost" testId="action-cancel-rule" onClick={onClose}>
          {readOnly ? "Close" : "Cancel"}
        </Button>
      </div>
    </section>
  );
}
