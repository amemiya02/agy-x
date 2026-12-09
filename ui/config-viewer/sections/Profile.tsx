// Default profile and the settings of each named profile.
import { useId, useState } from "react";
import { Badge, Section, Table, type Column } from "@shared/ui";
import { BoolField, Fields, SelectField, TextField } from "../fields";
import { useModel } from "../model";
import { APPROVALS, FAIL_MODES, SANDBOX_MODES } from "./options";

const onOff = (v: unknown) => (v === true ? "on" : v === false ? "off" : "inherited");

export function ProfileSection() {
  const m = useModel();
  const names = m.profileNames;
  const pick = useId();
  const active = m.proposed(["profile"]);
  const activeName = active.state === "reset" ? "" : String(active.value ?? "");
  const [chosen, setChosen] = useState<string>("");
  const editing = names.includes(chosen) ? chosen : names.includes(activeName) ? activeName : (names[0] ?? "");

  const field = (name: string, key: string) => {
    const p = m.proposed(["profiles", name, key]);
    return p.state === "reset" ? undefined : p.value;
  };
  const rows = names.map((name) => ({ name }));
  const columns: Column<{ name: string }>[] = [
    {
      key: "name",
      label: "Profile",
      render: (r) => (
        <span className="x-row">
          <code className="x-mono">{r.name}</code>
          {r.name === activeName ? <Badge tone="info">default</Badge> : null}
        </span>
      ),
    },
    { key: "sandbox", label: "Sandbox", render: (r) => String(field(r.name, "sandbox") ?? "inherited") },
    { key: "network", label: "Network", render: (r) => onOff(field(r.name, "network")) },
    { key: "approval", label: "Approval", render: (r) => String(field(r.name, "approval") ?? "inherited") },
    { key: "fail", label: "Fail mode", render: (r) => String(field(r.name, "fail_mode") ?? "inherited") },
    { key: "gate", label: "Gate", render: (r) => onOff(field(r.name, "gate")) },
    { key: "wrap", label: "Sandbox after approval", render: (r) => onOff(field(r.name, "wrap_on_ask")) },
  ];

  const description = (name: string) => {
    const d = field(name, "description");
    return typeof d === "string" && d ? d : undefined;
  };

  return (
    <>
      <Section title="Default profile">
        <Fields>
          <SelectField
            path={["profile"]}
            label="Profile for new sessions"
            options={names.map((n) => ({ value: n, label: n }))}
            hint={description(activeName) ?? "Switch per workspace at any time with /profile."}
          />
        </Fields>
      </Section>
      <Section title={`Profiles (${names.length})`}>
        <Table testId="profiles" columns={columns} rows={rows} rowKey={(r) => r.name} selected={editing} onRowClick={(r) => setChosen(r.name)} empty="No profiles are defined." />
      </Section>
      {editing ? (
        <Section
          title={
            <span className="x-row">
              Profile settings
              <code className="x-mono">{editing}</code>
            </span>
          }
          actions={
            <label className="x-field cv-inline-field" htmlFor={pick}>
              <span className="x-field-label">Profile to edit</span>
              <select id={pick} className="x-input" value={editing} onChange={(e) => setChosen(e.target.value)}>
                {names.map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </label>
          }
        >
          <Fields key={editing}>
            <TextField path={["profiles", editing, "description"]} label="Description" />
            <SelectField path={["profiles", editing, "sandbox"]} label="Sandbox mode" options={SANDBOX_MODES} />
            <SelectField path={["profiles", editing, "approval"]} label="Approval" options={APPROVALS} />
            <SelectField path={["profiles", editing, "fail_mode"]} label="Fail mode" options={FAIL_MODES} />
            <BoolField path={["profiles", editing, "network"]} label="Network access" hint="Commands may reach the network inside the sandbox." />
            <BoolField path={["profiles", editing, "gate"]} label="Quality gate" hint="Run the gate checks when the agent stops." />
            <BoolField path={["profiles", editing, "wrap_on_ask"]} label="Keep sandbox after approval" hint="An approved command still runs inside the OS sandbox." />
          </Fields>
        </Section>
      ) : null}
    </>
  );
}
