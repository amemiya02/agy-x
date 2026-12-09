// [worktree] settings for parallel worktree orchestration.
import { Section } from "@shared/ui";
import { Fields, ListField, ParsedField, TextField } from "../fields";
import { useModel } from "../model";

export function WorktreeSection() {
  const m = useModel();
  const checks = (m.ctx.base.gate.checks ?? []).map((c) => c.name);
  return (
    <Section title="Worktrees">
      <Fields>
        <TextField path={["worktree", "dir"]} label="Directory" mono placeholder=".agy-x/worktrees" hint="Where worktrees are created, relative to the workspace." />
        <TextField path={["worktree", "branch_prefix"]} label="Branch prefix" mono placeholder="agy-x/" hint="Prepended to every worktree branch name; must not be empty." />
        <ParsedField path={["worktree", "max_active"]} label="Max active worktrees" kind="int" hint="Active, verified or conflicted worktrees allowed at once." />
        <ListField
          path={["worktree", "verify_checks"]}
          label="Verification checks"
          placeholder="go-test"
          suggestions={checks}
          hint="Gate checks a worktree verification runs; empty runs every applicable check."
        />
      </Fields>
    </Section>
  );
}
