// Records the real result of every tool the views call, against the
// scenario, into tests/fixtures/<tool>[.<variant>].json. The view types in
// ui/*/types.ts are written against these; re-run after changing a Go
// payload:  node tests/host/capture.mjs
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { call, shutdown } from "./agyx.mjs";
import { setupScenario } from "./scenario.mjs";

const out = join(dirname(fileURLToPath(import.meta.url)), "..", "fixtures");
rmSync(out, { recursive: true, force: true });
mkdirSync(out, { recursive: true });

const { sb, client, ids } = await setupScenario();
const norm = (v) =>
  JSON.parse(
    JSON.stringify(v)
      .split(sb.root.replaceAll("\\", "\\\\"))
      .join("$ROOT"),
  );
const save = (name, args, r) => {
  writeFileSync(join(out, `${name}.json`), JSON.stringify(norm({ args, isError: !!r.isError, text: (r.content ?? []).map((c) => c.text ?? "").join("\n"), structuredContent: r.structuredContent ?? null }), null, 2) + "\n");
  console.log(`${r.isError ? "ERR" : "ok "} ${name}`);
};
const cap = async (name, tool, args = {}) => {
  const r = await call(client, sb, tool, args);
  save(name, args, r);
  return r;
};

try {
  const conv = ids.conversation;
  // inline cards (model tools with ui://agy-x/inline)
  await cap("x_checkpoint_list", "x_checkpoint_list", { limit: 5 });
  await cap("x_checkpoint_create", "x_checkpoint_create", { label: "fixture checkpoint" });
  await cap("x_patch_apply", "x_patch_apply", { patch: "--- a/README.md\n+++ b/README.md\n@@ -1,3 +1,3 @@\n # calc\n \n-A tiny module used by the agy-x UI tests.\n+A tiny module used by the agy-x UI tests (patched).\n" });
  await cap("x_patch_apply.dry_run", "x_patch_apply", { dry_run: true, patch: "--- a/README.md\n+++ b/README.md\n@@ -1,3 +1,3 @@\n # calc\n \n-A tiny module used by the agy-x UI tests (patched).\n+A tiny module.\n" });
  await cap("x_rewind.dry_run", "x_rewind", { checkpoint_id: ids.checkpoint, dry_run: true });
  await cap("x_gate_run", "x_gate_run", { all: true });
  await cap("x_policy_explain", "x_policy_explain", { command: "git push --force origin main" });
  await cap("x_policy_explain.path", "x_policy_explain", { tool: "write_to_file", path: "/etc/hosts" });
  await cap("x_worktree_merge.dry_run", "x_worktree_merge", { name: "feat-div", dry_run: true, skip_verify: true });
  await cap("x_btw", "x_btw", { question: "What does calc.go export?" });
  // view openers
  await cap("x_context_xray", "x_context_xray", {});
  await cap("x_dashboard", "x_dashboard", {});
  await cap("x_config_view", "x_config_view", {});
  // app-only data tools
  await cap("app_state.sidepanel", "app_state", { view: "sidepanel" });
  await cap("app_state.dashboard", "app_state", { view: "dashboard" });
  await cap("app_state.inline", "app_state", { view: "inline" });
  await cap("app_xray", "app_xray", { conversation_id: conv });
  await cap("app_transcript_page", "app_transcript_page", { conversation_id: conv, limit: 5 });
  const cps = await cap("app_checkpoints", "app_checkpoints", { limit: 10 });
  await cap("app_diff_page.checkpoint", "app_diff_page", { source: "checkpoint", checkpoint_id: ids.checkpoint, limit: 20 });
  await cap("app_diff_page.worktree", "app_diff_page", { source: "worktree", name: "feat-div", limit: 20 });
  await cap("app_rewind.dry_run", "app_rewind", { checkpoint_id: ids.checkpoint, dry_run: true });
  await cap("app_policy_audit", "app_policy_audit", { limit: 10 });
  await cap("app_profile_set.invalid", "app_profile_set", { profile: "no-such-profile" });
  const mems = await cap("app_memory_list", "app_memory_list", { status: "all", limit: 20 });
  const memId = mems.structuredContent?.data?.memories?.[0]?.ID;
  if (memId != null) {
    await cap("app_memory_audit", "app_memory_audit", { id: memId });
    await cap("app_memory_action.pin", "app_memory_action", { id: memId, action: "pin" });
  }
  await cap("app_worktrees", "app_worktrees", {});
  await cap("app_worktree_action.verify", "app_worktree_action", { name: "feat-div", action: "verify" });
  await cap("app_worktree_action.preflight", "app_worktree_action", { name: "feat-div", action: "preflight" });
  const cfg = await cap("app_config_read", "app_config_read", {});
  const path = cfg.structuredContent?.data?.path;
  await cap("app_config_validate.ok", "app_config_validate", { path, edits: [{ op: "set", path: ["gate", "max_attempts"], value: 4 }] });
  await cap("app_config_validate.bad", "app_config_validate", { path, edits: [{ op: "set", path: ["profile"], value: "no-such-profile" }] });
  await cap("app_config_validate.content", "app_config_validate", { path, content: 'version = 1\nprofile = "dev"\n[gate\n' });
  await cap("app_analytics", "app_analytics", { days: 30 });
  await cap("app_gate_history", "app_gate_history", { conversation_id: conv, limit: 10 });
  await cap("app_lsp_status", "app_lsp_status", {});
  await cap("app_logs_page", "app_logs_page", { limit: 5 });
  await cap("app_ui_state.write", "app_ui_state", { key: "fixture:k", value: { v: { tab: "steps" } } });
  await cap("app_ui_state.read", "app_ui_state", { key: "fixture:k" });
  await cap("app_ui_state.missing", "app_ui_state", { key: "fixture:none" });
  void cps;
  const res = await client.listResources();
  writeFileSync(join(out, "resources.json"), JSON.stringify(norm(res), null, 2) + "\n");
} finally {
  await client.close().catch(() => {});
  shutdown(sb);
}
