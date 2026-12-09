// The inline result card in the test host: every card kind renders from a
// real tool result, the first size-changed leaves within 20 ms of mount
// (enforced with AGYX_UI_TIMING=1; the view's own share always),
// the card stays within 150 px collapsed / 800 px expanded, the expand
// state survives the frame being torn down, card actions run app tools,
// and the theme follows the host.
import { existsSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type HostPage } from "./fixtures";

const CARDS = [
  { tool: "x_checkpoint_list", args: { limit: 5 }, card: "checkpoints" },
  {
    tool: "x_patch_apply",
    args: { dry_run: true, patch: "--- a/notes.txt\n+++ b/notes.txt\n@@ -1,3 +1,3 @@\n line one\n-line two, done\n+line two, previewed\n line three\n" },
    card: "patch",
  },
  { tool: "x_rewind", args: { dry_run: true }, card: "rewind" },
  { tool: "x_gate_run", args: { all: true }, card: "gate" },
  { tool: "x_policy_explain", args: { command: "git push --force origin main" }, card: "policy" },
  { tool: "x_worktree_merge", args: { name: "feat-div", dry_run: true, skip_verify: true }, card: "worktree-merge" },
  { tool: "x_btw", args: { question: "What does calc.go export?" }, card: "btw" },
] as const;

async function frameHeight(hp: HostPage): Promise<number> {
  return hp.page.evaluate((n) => document.querySelector(`iframe[data-n="${n}"]`)!.getBoundingClientRect().height, hp.n);
}

for (const c of CARDS) {
  test(`inline ${c.card} card renders ${c.tool} and sizes itself within 20 ms`, async ({ hp }) => {
    await hp.mount({ view: "inline", tool: c.tool, args: c.args });
    const ui = hp.ui();
    await expect(ui.getByTestId(`card-${c.card}`)).toBeVisible();
    await expect(ui.getByTestId("view-inline")).toHaveAttribute("data-card", c.card);
    await expect(ui.getByTestId("error")).toHaveCount(0);

    const p = await hp.probe();
    expect(p.marks.skeleton, "skeleton mark").toBeGreaterThan(0);
    const firstSize = p.marks["size-changed"] - p.marks.skeleton;
    const handshake = p.marks.connected - p.marks["app-created"];
    test.info().annotations.push({ type: "first size-changed after mount (ms)", description: firstSize.toFixed(2) });
    test.info().annotations.push({ type: "of which the SDK setup (ms)", description: (p.marks["app-created"] - p.marks.skeleton).toFixed(2) });
    test.info().annotations.push({ type: "of which the host handshake (ms)", description: handshake.toFixed(2) });
    expect(firstSize).toBeGreaterThanOrEqual(0);
    // The handshake is the host's latency (Chromium delivering the frame's
    // first postMessage, then the reply), most of the 20 ms and the part a
    // loaded machine stretches. The view's own share stays far below one
    // animation frame, so waiting for a frame or for data shows here.
    expect(firstSize - handshake, "the view's own time to its first size (ms)").toBeLessThanOrEqual(10);
    if (process.env.AGYX_UI_TIMING === "1") expect(firstSize).toBeLessThanOrEqual(20);
    else expect(firstSize).toBeLessThanOrEqual(500);
    const sizes = await hp.events("size");
    expect(sizes.length).toBeGreaterThan(0);
    expect(sizes[0].detail.height).toBeGreaterThan(0);

    await hp.settled();
    const h = await frameHeight(hp);
    expect(h).toBeGreaterThan(0);
    expect(h).toBeLessThanOrEqual(150);
    expect(p.errors).toEqual([]);
  });
}

test("inline card expands to at most 800 px and the expand state survives an abrupt teardown", async ({ hp }) => {
  // Enough rows that the list overflows the collapsed card.
  for (let i = 0; i < 6; i++) await hp.callModel("x_checkpoint_create", { label: `expand test ${i}` });
  await hp.mount({ view: "inline", tool: "x_checkpoint_list", args: { limit: 50 } });
  const ui = hp.ui();
  await expect(ui.getByTestId("card-checkpoints")).toBeVisible();
  await expect(ui.getByTestId("action-expand")).toHaveText("Show more");
  // Even transiently before the overflow clamp settles, a collapsed card must
  // never report a height above 150 px.
  const collapsedSizes = (await hp.events("size")).map((e) => e.detail.height);
  for (const h of collapsedSizes) expect(h, `collapsed size events ${JSON.stringify(collapsedSizes)}`).toBeLessThanOrEqual(150);
  expect(await frameHeight(hp)).toBeLessThanOrEqual(150);

  await ui.getByTestId("action-expand").click();
  await expect(ui.getByTestId("action-expand")).toHaveText("Show less");
  await expect.poll(() => frameHeight(hp)).toBeGreaterThan(150);
  expect(await frameHeight(hp)).toBeLessThanOrEqual(800);
  // Eager persistence: the write is done before anything tears the frame down.
  await expect
    .poll(async () =>
      (await hp.events("call-done")).some(
        (e) => e.detail.name === "app_ui_state" && String(e.detail.args.key).startsWith("inline:expanded:") && e.detail.args.value?.v === true && !e.detail.isError,
      ),
    )
    .toBe(true);

  // No ui/resource-teardown: the frame just disappears, as when the chat
  // virtualizes the message away.
  await hp.remount(false);
  const again = hp.ui();
  await expect(again.getByTestId("card-checkpoints")).toBeVisible();
  await expect(again.getByTestId("action-expand")).toHaveText("Show less");
  await expect.poll(() => frameHeight(hp)).toBeGreaterThan(150);

  await again.getByTestId("action-expand").click();
  await expect(again.getByTestId("action-expand")).toHaveText("Show more");
  await expect.poll(() => frameHeight(hp)).toBeLessThanOrEqual(150);
  await hp.settled();
  await hp.remount(true);
  await expect(hp.ui().getByTestId("action-expand")).toHaveText("Show more");
});

test("inline patch card rewinds the change through app_rewind and undoes the rewind", async ({ hp, host }) => {
  const name = `e2e-note-${Date.now()}.md`;
  const file = join(host.sb.ws, name);
  await hp.mount({
    view: "inline",
    tool: "x_patch_apply",
    args: { patch: `--- /dev/null\n+++ b/${name}\n@@ -0,0 +1,2 @@\n+# e2e\n+written by the inline card test\n` },
  });
  const ui = hp.ui();
  await expect(ui.getByTestId("card-patch")).toBeVisible();
  await expect(ui.getByTestId("card-patch")).toContainText("applied");
  expect(existsSync(file)).toBe(true);

  await ui.getByTestId("action-rewind").click();
  await ui.getByTestId("action-rewind-confirm").click();
  await expect(ui.getByTestId("rewind-outcome")).toContainText("rewound");
  await expect.poll(() => existsSync(file)).toBe(false);

  await ui.getByTestId("action-undo-rewind").click();
  await ui.getByTestId("action-undo-rewind-confirm").click();
  await expect.poll(() => existsSync(file)).toBe(true);
  await expect(ui.getByTestId("error")).toHaveCount(0);
});

test("inline card follows the host theme (setHostContext)", async ({ hp }) => {
  await hp.mount({ view: "inline", tool: "x_policy_explain", args: { command: "go test ./..." }, theme: "light" });
  await expect(hp.ui().getByTestId("card-policy")).toBeVisible();
  const look = () =>
    hp.frame().evaluate(() => ({
      theme: document.documentElement.dataset.theme,
      fg: getComputedStyle(document.body).color,
    }));
  await expect.poll(async () => (await look()).theme).toBe("light");
  const light = await look();
  await hp.setTheme("dark");
  await expect.poll(async () => (await look()).theme).toBe("dark");
  const dark = await look();
  expect(dark.fg).not.toBe(light.fg);
  await hp.setTheme("light");
  await expect.poll(async () => (await look()).fg).toBe(light.fg);
});
