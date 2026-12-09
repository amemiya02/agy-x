// The X-Ray side panel in the test host: it renders x_context_xray's
// report for the scenario's conversation, every tab loads its data with
// app-only tools, the selected tab and checkpoint survive an abrupt
// teardown, a rewind preview runs without changing files, profiles switch
// through app_profile_set, at most 3 app calls run at once even when every
// call is slow, and the theme follows the host.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type HostPage } from "./fixtures";

const TABS = ["context", "steps", "checkpoints", "policy", "profile"] as const;

async function mountPanel(hp: HostPage, extra: { delayMs?: number; theme?: "light" | "dark" } = {}) {
  await hp.mount({ view: "sidepanel", tool: "x_context_xray", args: {}, ...extra });
  await expect(hp.ui().getByTestId("view-sidepanel")).toBeVisible();
}

async function openTab(hp: HostPage, tab: (typeof TABS)[number]) {
  const ui = hp.ui();
  await ui.getByTestId(`tab-${tab}`).click();
  await expect(ui.getByTestId(`tab-${tab}`)).toHaveAttribute("aria-selected", "true");
}

test("side panel renders the X-ray report of the scenario's conversation", async ({ hp }) => {
  await mountPanel(hp);
  const ui = hp.ui();
  await expect(ui.getByTestId("tab-context")).toHaveAttribute("aria-selected", "true");
  await expect(ui.getByTestId("table-composition")).toBeVisible();
  // The scenario reads calc.go twice: the repeat table names it.
  await expect(ui.getByTestId("table-repeats")).toContainText("calc.go");
  await expect(ui.getByTestId("table-offenders")).toBeVisible();
  await expect(ui.getByTestId("error")).toHaveCount(0);
  await hp.settled();
  expect((await hp.probe()).errors).toEqual([]);
});

test("every side panel tab loads without an error", async ({ hp }) => {
  await mountPanel(hp);
  const ui = hp.ui();
  for (const tab of TABS) {
    await openTab(hp, tab);
    await hp.settled();
    await expect(ui.getByTestId("error"), `${tab} tab`).toHaveCount(0);
  }
  // The policy tab lists the scenario's decisions, the forced push among them.
  await openTab(hp, "policy");
  await expect(ui.getByTestId("table-policy")).toContainText("git push --force");
  await openTab(hp, "profile");
  await expect(ui.getByTestId("list-profiles")).toContainText("dev");
  const calls = (await hp.events("call-done")).map((e) => e.detail.name as string);
  for (const name of calls) expect(name, "views call app tools only").toMatch(/^app_/);
});

test("the selected tab survives an abrupt teardown and a graceful one", async ({ hp }) => {
  await mountPanel(hp);
  await openTab(hp, "policy");
  await hp.waitPersisted("tab", (v) => v === "policy");
  await hp.remount(false);
  await expect(hp.ui().getByTestId("tab-policy")).toHaveAttribute("aria-selected", "true");
  await expect(hp.ui().getByTestId("table-policy")).toBeVisible();

  await openTab(hp, "steps");
  await hp.waitPersisted("tab", (v) => v === "steps");
  await hp.settled();
  await hp.remount(true);
  await expect(hp.ui().getByTestId("tab-steps")).toHaveAttribute("aria-selected", "true");
  // Leave the default for the next test in this worker.
  await openTab(hp, "context");
  await hp.waitPersisted("tab", (v) => v === "context");
});

test("a checkpoint's diff and rewind preview load and change no file", async ({ hp, host }) => {
  const notes = join(host.sb.ws, "notes.txt");
  const before = readFileSync(notes, "utf8");
  await mountPanel(hp);
  await openTab(hp, "checkpoints");
  const ui = hp.ui();
  const first = ui.locator('[data-testid^="action-select-checkpoint-"]').first();
  await expect(first).toBeVisible();
  await first.click();
  await expect(ui.getByTestId("diff-checkpoint")).toBeVisible();
  await ui.getByTestId("action-rewind-preview").click();
  await expect(ui.getByTestId("rewind-preview")).toBeVisible();
  await hp.settled();
  await expect(ui.getByTestId("error")).toHaveCount(0);
  expect(readFileSync(notes, "utf8")).toBe(before);
  const rewinds = (await hp.events("call-done")).filter((e) => e.detail.name === "app_rewind");
  expect(rewinds.length).toBeGreaterThan(0);
  for (const r of rewinds) expect(r.detail.args.dry_run, "the preview is a dry run").toBe(true);

  // The selection is persisted too.
  await hp.remount(false);
  await expect(hp.ui().getByTestId("tab-checkpoints")).toHaveAttribute("aria-selected", "true");
  await expect(hp.ui().getByTestId("diff-checkpoint")).toBeVisible();
  await hp.ui().getByTestId("action-close-checkpoint").click();
  await openTab(hp, "context");
  await hp.waitPersisted("tab", (v) => v === "context");
});

test("a profile switch goes through app_profile_set and switches back", async ({ hp }) => {
  await mountPanel(hp);
  await openTab(hp, "profile");
  const ui = hp.ui();
  await ui.getByTestId("action-profile-strict").click();
  await expect(ui.getByTestId("profile-result")).toContainText("strict");
  const active = await hp.callModel("x_profile", {});
  expect(JSON.stringify(active.structuredContent ?? active)).toContain("strict");
  await ui.getByTestId("action-profile-dev").click();
  await expect(ui.getByTestId("profile-result")).toContainText("dev");
  const sets = (await hp.events("call-done")).filter((e) => e.detail.name === "app_profile_set");
  expect(sets.map((e) => e.detail.isError)).toEqual([false, false]);
  await openTab(hp, "context");
  await hp.waitPersisted("tab", (v) => v === "context");
});

test("with slow app calls the panel never has more than 3 in flight", async ({ hp }) => {
  await mountPanel(hp, { delayMs: 120 });
  for (const tab of TABS) await openTab(hp, tab);
  await hp.settled();
  const s = await hp.stats();
  test.info().annotations.push({ type: "app calls / host-observed peak", description: `${s.total} / ${s.peak}` });
  expect(s.total).toBeGreaterThan(3);
  expect(s.peak).toBe(3);
  const p = await hp.probe();
  expect(p.queue.peakInFlight).toBe(3);
  await openTab(hp, "context");
  await hp.waitPersisted("tab", (v) => v === "context");
});

test("the side panel follows the host theme", async ({ hp }) => {
  await mountPanel(hp, { theme: "dark" });
  const look = () => hp.frame().evaluate(() => ({ theme: document.documentElement.dataset.theme, bg: getComputedStyle(document.body).backgroundColor }));
  await expect.poll(async () => (await look()).theme).toBe("dark");
  const dark = await look();
  await hp.setTheme("light");
  await expect.poll(async () => (await look()).theme).toBe("light");
  expect((await look()).bg).not.toBe(dark.bg);
});
