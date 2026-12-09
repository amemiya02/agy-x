// The dashboard in the test host: every tab renders the scenario's data,
// a worktree preflights cleanly, a conflicting merge is refused and the
// refusal still shows the conflicting paths (data on an isError result),
// memories change state through app_memory_action, the selected tab
// survives an abrupt teardown, at most 3 app calls run at once while the
// dashboard boots with slow calls, and the theme follows the host.
import { writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type HostPage } from "./fixtures";

const TABS = ["worktrees", "memory", "analytics", "gates", "system"] as const;

async function mountDashboard(hp: HostPage, extra: { delayMs?: number; theme?: "light" | "dark" } = {}) {
  await hp.mount({ view: "dashboard", tool: "x_dashboard", args: {}, ...extra });
  await expect(hp.ui().getByTestId("view-dashboard")).toBeVisible();
}

async function openTab(hp: HostPage, tab: (typeof TABS)[number]) {
  const ui = hp.ui();
  await ui.getByTestId(`tab-${tab}`).click();
  await expect(ui.getByTestId(`tab-${tab}`)).toHaveAttribute("aria-selected", "true");
}

async function backToWorktrees(hp: HostPage) {
  await openTab(hp, "worktrees");
  await hp.waitPersisted("tab", (v) => v?.tab === "worktrees");
}

test("every dashboard tab renders the scenario's data", async ({ hp }) => {
  await mountDashboard(hp);
  const ui = hp.ui();
  await expect(ui.getByTestId("board-worktrees")).toBeVisible();
  await expect(ui.getByTestId("worktree-feat-div")).toBeVisible();

  await openTab(hp, "memory");
  await expect(ui.getByTestId("table-memory")).toContainText("Run go vet");
  await expect(ui.getByTestId("table-memory")).toContainText("one exported function per arithmetic operation");

  await openTab(hp, "analytics");
  await expect(ui.getByTestId("stats-analytics")).toBeVisible();

  await openTab(hp, "gates");
  // The scenario's first Stop failed the no-todo check.
  await expect(ui.getByTestId("table-gates")).toContainText("no-todo");

  await openTab(hp, "system");
  await expect(ui.getByTestId("system-daemon")).toBeVisible();

  await hp.settled();
  await expect(ui.getByTestId("error")).toHaveCount(0);
  const calls = (await hp.events("call-done")).map((e) => e.detail.name as string);
  for (const name of calls) expect(name, "views call app tools only").toMatch(/^app_/);
  await backToWorktrees(hp);
});

test("a worktree preflights cleanly into its base", async ({ hp }) => {
  await mountDashboard(hp);
  const ui = hp.ui();
  await ui.getByTestId("worktree-feat-div").click();
  await expect(ui.getByTestId("detail-worktree-feat-div")).toBeVisible();
  await ui.getByTestId("action-preflight-feat-div").click();
  await expect(ui.getByTestId("result-preflight-feat-div")).toContainText("clean");
  await expect(ui.getByTestId("error")).toHaveCount(0);
});

test("a conflicting merge is refused and the refusal lists the conflicting paths", async ({ hp, host }) => {
  const name = `clash-${Date.now().toString(36)}`;
  const made = await hp.callModel("x_worktree_create", { name, task: "Rewrite the README", bind: false });
  expect(made.isError, JSON.stringify(made.content)).toBeFalsy();
  // The worktree and its base both change README.md.
  writeFileSync(join(host.sb.ws, ".agy-x", "worktrees", name, "README.md"), "# calc\n\nRewritten in the worktree.\n");
  writeFileSync(join(host.sb.ws, "README.md"), "# calc\n\nRewritten on the base branch.\n");
  host.sb.git("add", "README.md");
  host.sb.git("commit", "-q", "-m", "README on the base branch");
  try {
    await mountDashboard(hp);
    const ui = hp.ui();
    await ui.getByTestId(`worktree-${name}`).click();
    await expect(ui.getByTestId(`detail-worktree-${name}`)).toBeVisible();
    await ui.getByTestId(`action-merge-${name}`).click();
    await ui.getByTestId(`action-merge-${name}-confirm`).click();

    await expect(ui.getByTestId("error")).toContainText("conflict");
    // Without the refusal's data the view could only show the message.
    await expect(ui.getByTestId(`result-merge-${name}`)).toContainText("README.md");
    await expect(ui.getByTestId(`result-merge-${name}`)).toContainText("not merged");
    const merge = (await hp.events("call-done")).find((e) => e.detail.name === "app_worktree_action" && e.detail.args.action === "merge");
    expect(merge?.detail.isError).toBe(true);
    // The record is now in the conflict column.
    await expect(ui.getByTestId("column-conflict")).toContainText(name);
  } finally {
    const r = await hp.callModel("x_worktree_cleanup", { name, force: true });
    expect(r.isError, JSON.stringify(r.content)).toBeFalsy();
  }
});

test("a memory is pinned and unpinned through app_memory_action", async ({ hp }) => {
  await mountDashboard(hp);
  await openTab(hp, "memory");
  const ui = hp.ui();
  const row = ui.getByTestId("table-memory").locator("tr", { hasText: "Run go vet" });
  await row.locator('[data-testid^="action-memory-pin-"]').click();
  await expect(row).toContainText("pinned");
  await row.locator('[data-testid^="action-memory-unpin-"]').click();
  await expect(row.locator('[data-testid^="action-memory-pin-"]')).toBeVisible();
  const acts = (await hp.events("call-done")).filter((e) => e.detail.name === "app_memory_action");
  expect(acts.map((e) => [e.detail.args.action, e.detail.isError])).toEqual([
    ["pin", false],
    ["unpin", false],
  ]);
  await expect(ui.getByTestId("error")).toHaveCount(0);
  await backToWorktrees(hp);
});

test("the selected tab survives an abrupt teardown", async ({ hp }) => {
  await mountDashboard(hp);
  await openTab(hp, "gates");
  await hp.waitPersisted("tab", (v) => v?.tab === "gates");
  await hp.remount(false);
  await expect(hp.ui().getByTestId("tab-gates")).toHaveAttribute("aria-selected", "true");
  await expect(hp.ui().getByTestId("table-gates")).toBeVisible();
  await backToWorktrees(hp);
});

test("with slow app calls the dashboard boots with exactly 3 in flight at most", async ({ hp }) => {
  await mountDashboard(hp, { delayMs: 150 });
  await expect(hp.ui().getByTestId("board-worktrees")).toBeVisible();
  for (const tab of TABS) await openTab(hp, tab);
  await hp.settled();
  const s = await hp.stats();
  test.info().annotations.push({ type: "app calls / host-observed peak", description: `${s.total} / ${s.peak}` });
  expect(s.total).toBeGreaterThan(3);
  expect(s.peak).toBe(3);
  expect((await hp.probe()).queue.peakInFlight).toBe(3);
  await backToWorktrees(hp);
});

test("the dashboard follows the host theme", async ({ hp }) => {
  await mountDashboard(hp, { theme: "light" });
  const look = () => hp.frame().evaluate(() => ({ theme: document.documentElement.dataset.theme, bg: getComputedStyle(document.body).backgroundColor }));
  await expect.poll(async () => (await look()).theme).toBe("light");
  const light = await look();
  await hp.setTheme("dark");
  await expect.poll(async () => (await look()).theme).toBe("dark");
  expect((await look()).bg).not.toBe(light.bg);
});
