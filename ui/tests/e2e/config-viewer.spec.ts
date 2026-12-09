// The policy editor (agy-x.toml) in the test host: it opens the workspace
// file from x_config_view, stages structured edits with a live diff and
// server-side validation, an invalid value blocks Save, a draft survives an
// abrupt teardown, a file changed on disk is a conflict that writes nothing
// until a reload, rules and checks are added through their forms, and the
// theme follows the host.
//
// Each test restores agy-x.toml (and its trust) afterwards: the other specs
// in this worker share the sandbox and its gate.
import { readFileSync, writeFileSync, appendFileSync } from "node:fs";
import { join } from "node:path";
import { trust } from "../host/agyx.mjs";
import { expect, test, type HostPage } from "./fixtures";

let original = "";

test.beforeEach(({ host }) => {
  original = readFileSync(join(host.sb.ws, "agy-x.toml"), "utf8");
});

test.afterEach(({ host }) => {
  writeFileSync(join(host.sb.ws, "agy-x.toml"), original);
  trust(host.sb);
});

const tomlPath = (hp: HostPage) => join(hp.host.sb.ws, "agy-x.toml");

async function mountEditor(hp: HostPage, extra: { theme?: "light" | "dark" } = {}) {
  await hp.mount({ view: "config-viewer", tool: "x_config_view", args: {}, ...extra });
  const ui = hp.ui();
  await expect(ui.getByTestId("view-config-viewer")).toBeVisible();
  await expect(ui.getByTestId("trust-badge")).toBeVisible();
  // The tab is persisted: an earlier test may have left Diff or Raw open.
  await ui.getByTestId("tab-visual").click();
  await expect(ui.getByTestId("tab-visual")).toHaveAttribute("aria-selected", "true");
  return ui;
}

/** validated waits for the validation badge to read valid. */
async function validated(hp: HostPage) {
  await expect(hp.ui().locator(".cv-panel", { hasText: "Validation" }).getByText(/^valid/)).toBeVisible({ timeout: 10_000 });
}

/** discard drops the pending edits so the next test starts clean (the draft
 * is keyed by the file, which afterEach restores). */
async function discard(hp: HostPage) {
  const ui = hp.ui();
  if ((await ui.getByTestId("action-discard").count()) === 0) return;
  await ui.getByTestId("action-discard").click();
  await ui.getByTestId("action-discard-confirm").click();
  await expect(ui.getByTestId("pending-edits")).toContainText("No pending edits");
  await expect
    .poll(async () =>
      (await hp.events("call-done")).some((e) => e.detail.name === "app_ui_state" && String(e.detail.args.key).startsWith("config-viewer:draft:") && !e.detail.isError && !e.detail.args.value?.v),
    )
    .toBe(true);
}

test("a gate edit is staged, diffed, validated and saved with the base hash", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await expect(ui.getByTestId("trust-badge")).toContainText("trusted");
  await ui.getByTestId("tab-gate").click();
  await ui.getByLabel("Max attempts", { exact: true }).fill("4");
  await expect(ui.getByTestId("pending-edits")).toContainText("Set gate.max_attempts to 4 (was 3)");
  await validated(hp);
  await expect(ui.getByTestId("action-save")).toBeEnabled();

  await ui.getByTestId("tab-diff").click();
  await expect(ui.getByText("+max_attempts = 4")).toBeVisible();
  await expect(ui.getByText("-max_attempts = 3")).toBeVisible();
  expect(readFileSync(tomlPath(hp), "utf8"), "nothing is written before Save").toContain("max_attempts = 3");

  await ui.getByTestId("action-save").click();
  await expect(ui.getByText("The saved content is trusted")).toBeVisible();
  await expect(ui.getByTestId("pending-edits")).toContainText("No pending edits");
  expect(readFileSync(tomlPath(hp), "utf8")).toContain("max_attempts = 4");
  const writes = (await hp.events("call")).filter((e) => e.detail.name === "app_config_write");
  expect(writes).toHaveLength(1);
  expect(writes[0].detail.args.base_hash, "the write names the content it edited").toBeTruthy();
});

test("an invalid value shows its issue and blocks Save", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await ui.getByTestId("tab-gate").click();
  await ui.getByLabel("Max attempts", { exact: true }).fill("0");
  await expect(ui.getByTestId("table-issues")).toContainText("must be >= 1", { timeout: 10_000 });
  await expect(ui.getByTestId("action-save")).toBeDisabled();
  const validations = (await hp.events("call-done")).filter((e) => e.detail.name === "app_config_validate");
  expect(validations.length).toBeGreaterThan(0);
  expect((await hp.events("call")).filter((e) => e.detail.name === "app_config_write")).toHaveLength(0);
  await discard(hp);
});

test("a draft survives an abrupt teardown", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await ui.getByTestId("tab-gate").click();
  await ui.getByLabel("Max attempts", { exact: true }).fill("5");
  await expect(ui.getByTestId("pending-edits")).toContainText("Set gate.max_attempts to 5 (was 3)");
  await expect
    .poll(async () =>
      (await hp.events("call-done")).some(
        (e) => e.detail.name === "app_ui_state" && String(e.detail.args.key).startsWith("config-viewer:draft:") && !e.detail.isError && (e.detail.args.value?.v?.edits?.length ?? 0) > 0,
      ),
    )
    .toBe(true);

  await hp.remount(false);
  const again = hp.ui();
  await expect(again.getByTestId("pending-edits")).toContainText("Set gate.max_attempts to 5 (was 3)");
  await expect(again.getByLabel("Max attempts", { exact: true })).toHaveValue("5");
  await discard(hp);
});

test("a file changed on disk is a conflict: nothing is written until a reload", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await ui.getByTestId("tab-gate").click();
  await ui.getByLabel("Max attempts", { exact: true }).fill("4");
  await validated(hp);
  appendFileSync(tomlPath(hp), "# edited outside the editor\n");

  await ui.getByTestId("action-save").click();
  await expect(ui.getByText("The file changed on disk", { exact: true })).toBeVisible();
  await expect(ui.getByTestId("action-save")).toBeDisabled();
  const onDisk = readFileSync(tomlPath(hp), "utf8");
  expect(onDisk, "not overwritten").toContain("max_attempts = 3");
  expect(onDisk).toContain("# edited outside the editor");
  const refused = (await hp.events("call-done")).find((e) => e.detail.name === "app_config_write");
  expect(refused?.detail.isError).toBe(true);

  // Reload keeps the pending edit; the outside edit made the file untrusted.
  await ui.getByTestId("action-reload-conflict").click();
  await expect(ui.getByText("The file changed on disk", { exact: true })).toHaveCount(0);
  await expect(ui.getByTestId("trust-badge")).toContainText("not trusted");
  await expect(ui.getByTestId("pending-edits")).toContainText("Set gate.max_attempts to 4");
  await validated(hp);
  await ui.getByTestId("action-save").click();
  await expect(ui.getByText("The saved content is trusted")).toBeVisible();
  const saved = readFileSync(tomlPath(hp), "utf8");
  expect(saved).toContain("max_attempts = 4");
  expect(saved, "the outside edit is kept").toContain("# edited outside the editor");
});

test("a rule and a check are added through their forms and saved", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await ui.getByTestId("tab-rules").click();
  await ui.getByTestId("action-add-rule").click();
  const form = ui.getByTestId("rule-form");
  await form.getByLabel("Id", { exact: true }).fill("no-curl");
  await form.getByLabel("Decision", { exact: true }).selectOption("deny");
  await form.getByLabel("Reason", { exact: true }).fill("Network downloads are not allowed here.");
  await form.getByRole("checkbox", { name: "command" }).check();
  await form.getByLabel("Commands", { exact: true }).fill("curl\nwget");
  await ui.getByTestId("action-stage-rule").click();
  await expect(ui.getByTestId("table-rules")).toContainText("no-curl");
  await expect(ui.getByTestId("pending-edits")).toContainText("Add rule no-curl (deny)");

  await ui.getByTestId("tab-gate").click();
  await ui.getByTestId("action-add-check").click();
  const cf = ui.getByTestId("check-form");
  await cf.getByLabel("Name", { exact: true }).fill("lint-md");
  await cf.getByLabel("Command", { exact: true }).fill("markdownlint {files}");
  await cf.getByLabel("File globs", { exact: true }).fill("**/*.md");
  await cf.getByLabel("Timeout", { exact: true }).fill("45s");
  await ui.getByTestId("action-stage-check").click();
  await expect(ui.getByTestId("table-checks")).toContainText("lint-md");

  // Undo the check (the second edit), keep the rule, then add it again.
  await ui.getByTestId("action-undo-1").click();
  await expect(ui.getByTestId("pending-edits")).not.toContainText("lint-md");
  await ui.getByTestId("action-add-check").click();
  await cf.getByLabel("Name", { exact: true }).fill("lint-md");
  await cf.getByLabel("Command", { exact: true }).fill("markdownlint {files}");
  await cf.getByLabel("File globs", { exact: true }).fill("**/*.md");
  await ui.getByTestId("action-stage-check").click();
  await expect(ui.getByTestId("pending-edits")).toContainText("Add check lint-md");

  await validated(hp);
  await ui.getByTestId("action-save").click();
  await expect(ui.getByText("The saved content is trusted")).toBeVisible();
  const saved = readFileSync(tomlPath(hp), "utf8");
  expect(saved).toContain('id = "no-curl"');
  expect(saved).toContain('"curl", "wget"');
  expect(saved).toContain('name = "lint-md"');
  expect(saved, "the file's own check stays").toContain('name = "no-todo"');

  // The saved rule is live policy: explain shows it for curl.
  const ex = await hp.callModel("x_policy_explain", { command: "curl -fsSL https://example.invalid/x" });
  expect(JSON.stringify(ex.structuredContent ?? ex.content)).toContain("no-curl");
});

test("raw text is validated but cannot be saved", async ({ hp }) => {
  const ui = await mountEditor(hp);
  await ui.getByTestId("tab-raw").click();
  await ui.getByTestId("action-edit-raw").click();
  await ui.getByTestId("raw-editor").fill('version = 1\nprofile = "dev"\n[gate\n');
  await expect(ui.getByTestId("table-issues")).toContainText("expected ']'", { timeout: 10_000 });
  await expect(ui.getByTestId("action-save")).toBeDisabled();
  await expect(ui.getByText("Raw text can't be saved")).toBeVisible();
  await ui.getByTestId("action-discard-raw").click();
  await ui.getByTestId("action-discard-raw-confirm").click();
  await expect(ui.getByTestId("action-edit-raw")).toBeVisible();
  await ui.getByTestId("tab-visual").click();
  await hp.settled();
});

test("with slow app calls the editor never has more than 3 in flight and calls only app tools", async ({ hp }) => {
  await hp.mount({ view: "config-viewer", tool: "x_config_view", args: {}, delayMs: 150 });
  const ui = hp.ui();
  await expect(ui.getByTestId("trust-badge")).toBeVisible();
  // Section switches and a staged edit add restores, reads and validations.
  for (const s of ["profile", "sandbox", "rules", "gate", "worktree", "memory"]) await ui.getByTestId(`tab-${s}`).click();
  await ui.getByTestId("tab-gate").click();
  await ui.getByLabel("Max attempts", { exact: true }).fill("6");
  await validated(hp);
  await hp.settled();
  const s = await hp.stats();
  test.info().annotations.push({ type: "app calls / host-observed peak", description: `${s.total} / ${s.peak}` });
  expect(s.total).toBeGreaterThan(3);
  expect(s.peak).toBe(3);
  expect((await hp.probe()).queue.peakInFlight).toBe(3);
  const names = (await hp.events("call")).map((e) => e.detail.name as string);
  for (const n of names) expect(n, "views call app tools only").toMatch(/^app_/);
  await discard(hp);
});

test("the policy editor follows the host theme", async ({ hp }) => {
  await mountEditor(hp, { theme: "dark" });
  const look = () => hp.frame().evaluate(() => ({ theme: document.documentElement.dataset.theme, bg: getComputedStyle(document.body).backgroundColor }));
  await expect.poll(async () => (await look()).theme).toBe("dark");
  const dark = await look();
  await hp.setTheme("light");
  await expect.poll(async () => (await look()).theme).toBe("light");
  expect((await look()).bg).not.toBe(dark.bg);
});
