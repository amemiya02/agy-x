// [memory] settings for two-stage memory.
import { Section } from "@shared/ui";
import { BoolField, Fields, ParsedField } from "../fields";

export function MemorySection() {
  return (
    <>
      <Section title="Memory">
        <Fields>
          <BoolField path={["memory", "enabled"]} label="Memory enabled" />
          <BoolField path={["memory", "require_approval"]} label="Require approval" hint="Every new memory starts pending until a person approves it." />
          <ParsedField path={["memory", "top_k"]} label="Memories injected" kind="int" hint="Best matches injected per prompt (0 to 50)." />
          <ParsedField path={["memory", "max_inject_bytes"]} label="Max injected bytes" kind="int" hint="Budget for injected memories (0 to 32768)." />
        </Fields>
      </Section>
      <Section title="Governance">
        <Fields>
          <ParsedField path={["memory", "govern_interval"]} label="Govern interval" kind="duration" placeholder="30m" hint="How often the daemon governs memories (consolidate, prune, stale, archive)." />
          <ParsedField path={["memory", "staging_threshold"]} label="Staging threshold" kind="int" hint="Unprocessed staged memories that trigger a governance run early." />
          <ParsedField path={["memory", "min_utility"]} label="Minimum utility" kind="float" hint="Active and pending memories below this utility are pruned." />
          <ParsedField path={["memory", "stale_after"]} label="Stale after" kind="duration" placeholder="72h" hint="Grace period after a memory's evidence goes missing before it turns stale." />
          <ParsedField path={["memory", "archive_after"]} label="Archive after" kind="duration" placeholder="720h" hint="How long a memory stays stale before it is archived." />
        </Fields>
      </Section>
    </>
  );
}
