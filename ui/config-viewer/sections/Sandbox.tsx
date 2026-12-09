// [sandbox] boundaries, network access per profile and safe commands.
import { Notice, Section } from "@shared/ui";
import { BoolField, Fields, ListField, ParsedField, SelectField } from "../fields";
import { useModel } from "../model";
import { WINDOWS_SHELLS } from "./options";

export function SandboxSection() {
  const m = useModel();
  return (
    <>
      <Section title="Network access">
        <Notice>
          Network access is switched on or off per profile; agy-x.toml has no per-host allow-list. To ask or deny specific network tools, add a rule with the{" "}
          <code className="x-mono">network</code> tool selector.
        </Notice>
        {m.profileNames.length ? (
          <Fields>
            {m.profileNames.map((n) => (
              <BoolField key={n} path={["profiles", n, "network"]} label={`${n}: network access`} />
            ))}
          </Fields>
        ) : (
          <p className="x-muted">No profiles are defined.</p>
        )}
      </Section>
      <Section title="Writable and denied paths">
        <Fields>
          <ListField
            path={["sandbox", "writable_roots"]}
            label="Extra writable roots"
            placeholder="/path/or/$VAR"
            hint="Writable beyond the workspace (and a bound worktree). Variables and ~ are expanded."
          />
          <ListField path={["sandbox", "extra_writable"]} label="Writable tool caches" placeholder="~/.cache" hint="Stay writable in workspace-write mode." />
          <ListField path={["sandbox", "deny_read"]} label="Deny read" placeholder="~/.ssh" hint="Unreadable inside the OS sandbox in every mode except full-access." />
          <ListField
            path={["sandbox", "deny_write"]}
            label="Deny write"
            placeholder=".git/hooks"
            hint="Read-only even inside writable roots; relative paths resolve against each root."
          />
        </Fields>
      </Section>
      <Section title="Limits">
        <Fields>
          <ParsedField path={["sandbox", "command_timeout"]} label="Command timeout" kind="duration" placeholder="0s" hint="Kills sandboxed commands after this long; 0s means no limit." />
          <ParsedField path={["sandbox", "escalation_ttl"]} label="Escalation window" kind="duration" placeholder="10m" hint="How long a sandbox denial can be retried with elevation." />
          <SelectField path={["sandbox", "windows_shell"]} label="Windows shell" options={WINDOWS_SHELLS} hint="Shell that runs commands on Windows." />
        </Fields>
      </Section>
      <Section title="Safe commands">
        <Fields>
          <ListField
            path={["safe_commands"]}
            label="Read-only command prefixes"
            placeholder="git status"
            hint="In the strict profile only these run without a prompt (still inside the sandbox)."
          />
        </Fields>
      </Section>
    </>
  );
}
