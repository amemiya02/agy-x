// Playwright fixtures for the host-emulation tests.
//
// `host` (one per worker): the scenario sandbox, the real agy-x server and
// the HTTP test host (tests/host/server.mjs).
// `hp` (one per test): the host page, with guards that every test checks
// when it ends: no CSP violation (console, securitypolicyviolation in the
// frame, report-uri), no request outside the test host, no uncaught page
// error, at most 3 app calls in flight (host-observed and in the view's own
// queue).
import { test as base, expect, type Frame, type FrameLocator, type Page } from "@playwright/test";
import { startHost } from "../host/server.mjs";
// Type-only: the window.__agyx and window.agyxHost declarations.
import type {} from "../../shared/probe";
import type {} from "../host/page";

export type ViewName = "inline" | "sidepanel" | "dashboard" | "config-viewer";

export interface MountOptions {
  view: ViewName;
  tool?: string;
  args?: Record<string, unknown>;
  result?: Record<string, unknown>;
  theme?: "light" | "dark";
  width?: number;
  delayMs?: number;
}

export interface HostEvent {
  t: number;
  frame: number;
  type: string;
  detail?: any;
}

export interface Probe {
  view: string;
  ready: boolean;
  calls: number;
  failedCalls: number;
  persisted: number;
  errors: string[];
  marks: Record<string, number>;
  queue: { inFlight: number; peakInFlight: number; pending: number };
  csp: string[];
}

type Host = Awaited<ReturnType<typeof startHost>>;

// Installed in every frame before its scripts run: CSP violations the
// document sees, kept on window for the guard.
const CSP_LISTENER = () => {
  const w = window as unknown as { __cspViolations?: string[] };
  w.__cspViolations = [];
  document.addEventListener("securitypolicyviolation", (e) => {
    w.__cspViolations!.push(`${e.violatedDirective} ${e.blockedURI || "inline"} ${e.sourceFile ?? ""}:${e.lineNumber ?? ""}`);
  });
};

export class HostPage {
  n = 0;
  readonly external: string[] = [];
  readonly consoleCsp: string[] = [];
  readonly pageErrors: string[] = [];
  /** Probes of the frames this test mounted, read before each teardown. */
  readonly probes: Probe[] = [];

  constructor(
    readonly page: Page,
    readonly host: Host,
  ) {}

  /** mount mounts a view and waits until it booted (probe ready). */
  async mount(opts: MountOptions): Promise<Frame> {
    if (this.n) await this.snapshot();
    this.n = await this.page.evaluate((o) => window.agyxHost.mount(o as never), opts);
    return this.waitReady(opts.view);
  }

  async remount(graceful = true): Promise<Frame> {
    const view = await this.viewName();
    await this.snapshot();
    this.n = await this.page.evaluate((g) => window.agyxHost.remount(g), graceful);
    return this.waitReady(view);
  }

  async teardown(graceful = true): Promise<void> {
    await this.snapshot();
    await this.page.evaluate((g) => window.agyxHost.teardown(g), graceful);
    this.n = 0;
  }

  async setTheme(theme: "light" | "dark"): Promise<void> {
    await this.page.evaluate((t) => window.agyxHost.setTheme(t), theme);
  }

  /** frame returns the mounted view's frame (for evaluate). */
  frame(): Frame {
    const f = this.page.frames().find((x) => /\/frame\/[a-z-]+\.html\?n=(\d+)$/.exec(x.url())?.[1] === String(this.n));
    if (!f) throw new Error(`frame ${this.n} not found`);
    return f;
  }

  /** ui locates elements inside the mounted view. */
  ui(): FrameLocator {
    return this.page.frameLocator(`iframe[data-n="${this.n}"]`);
  }

  async probe(): Promise<Probe> {
    return this.frame().evaluate(() => {
      const p = window.__agyx!;
      const w = window as unknown as { __cspViolations?: string[] };
      return { ...p, queue: p.queue(), errors: [...p.errors], marks: { ...p.marks }, csp: [...(w.__cspViolations ?? [])] } as never;
    });
  }

  async events(type?: string): Promise<HostEvent[]> {
    const all = (await this.page.evaluate(() => window.agyxHost.events())) as HostEvent[];
    return all.filter((e) => e.frame === this.n && (!type || e.type === type));
  }

  async stats(): Promise<{ inFlight: number; peak: number; total: number }> {
    return this.page.evaluate(() => window.agyxHost.stats());
  }

  /** callModel runs a tool through the host's client (as the model would). */
  async callModel(name: string, args: Record<string, unknown> = {}): Promise<any> {
    return this.page.evaluate(([n, a]) => window.agyxHost.call(n, a), [name, args] as const);
  }

  /** waitPersisted waits until the view's latest completed write of key
   * (without the view prefix) to app_ui_state succeeded with a value match
   * accepts: eager persistence means it lands before any teardown. Only the
   * latest counts. An earlier write of the same value (a view selecting its
   * tab at boot) would end the wait while the write that matters is still
   * on its way, and a teardown then loses it. Writes of one key complete in
   * order (Persister). */
  async waitPersisted(key: string, match: (v: any) => boolean): Promise<void> {
    const view = await this.viewName();
    await this.waitPersistedWhere((k) => k === `${view}:${key}`, match);
  }

  /** waitPersistedPrefix is waitPersisted for the latest write of any key
   * that starts with prefix (without the view prefix), for keys that carry
   * a hash, such as a draft keyed by its file. */
  async waitPersistedPrefix(prefix: string, match: (v: any) => boolean): Promise<void> {
    const view = await this.viewName();
    await this.waitPersistedWhere((k) => k.startsWith(`${view}:${prefix}`), match);
  }

  private async waitPersistedWhere(keyOK: (key: string) => boolean, match: (v: any) => boolean): Promise<void> {
    await expect
      .poll(async () => {
        const writes = (await this.events("call-done")).filter(
          (e) => e.detail.name === "app_ui_state" && keyOK(String(e.detail.args.key)) && e.detail.args.value !== undefined,
        );
        const last = writes[writes.length - 1];
        return !!last && !last.detail.isError && match(last.detail.args.value?.v);
      })
      .toBe(true);
  }

  /** settled waits until the view has no app call in flight or queued. */
  async settled(): Promise<void> {
    await expect
      .poll(async () => {
        const [s, p] = await Promise.all([this.stats(), this.probe()]);
        return s.inFlight + p.queue.inFlight + p.queue.pending;
      })
      .toBe(0);
  }

  private async viewName(): Promise<ViewName> {
    const f = this.frame();
    return (await f.evaluate(() => window.__agyx!.view)) as ViewName;
  }

  private async waitReady(view: ViewName): Promise<Frame> {
    await expect.poll(() => this.frameIfAny()?.evaluate(() => !!window.__agyx?.ready).catch(() => false) ?? false).toBe(true);
    const f = this.frame();
    expect(await f.evaluate(() => window.__agyx!.view)).toBe(view);
    return f;
  }

  private frameIfAny(): Frame | undefined {
    try {
      return this.frame();
    } catch {
      return undefined;
    }
  }

  /** snapshot keeps the mounted frame's probe for the end-of-test guard. */
  private async snapshot(): Promise<void> {
    const f = this.frameIfAny();
    if (!f) return;
    const p = await this.probe().catch(() => undefined);
    if (p) this.probes.push(p);
  }

  /** guard asserts the invariants every test shares. */
  async guard(cspMark: number): Promise<void> {
    await this.snapshot();
    const stats = await this.stats().catch(() => ({ inFlight: 0, peak: 0, total: 0 }));
    expect(this.external, "requests outside the test host").toEqual([]);
    expect(this.host.unexpected, "unexpected requests to the test host").toEqual([]);
    expect(this.consoleCsp, "CSP violations on the console").toEqual([]);
    expect(this.host.cspReports.slice(cspMark), "CSP violation reports").toEqual([]);
    expect(this.probes.flatMap((p) => p.csp), "securitypolicyviolation in a view").toEqual([]);
    expect(this.pageErrors, "uncaught errors").toEqual([]);
    expect(stats.peak, "host-observed app calls in flight").toBeLessThanOrEqual(3);
    for (const p of this.probes) expect(p.queue.peakInFlight, `${p.view} queue peak`).toBeLessThanOrEqual(3);
  }
}

export const test = base.extend<{ hp: HostPage }, { host: Host }>({
  host: [
    // eslint-disable-next-line no-empty-pattern
    async ({}, use) => {
      const h = await startHost();
      try {
        await use(h);
      } finally {
        await h.close();
      }
    },
    { scope: "worker", timeout: 180_000 },
  ],
  hp: async ({ page, host }, use) => {
    const hp = new HostPage(page, host);
    const origin = host.url;
    await page.route("**/*", (route) => {
      const u = route.request().url();
      if (u.startsWith(`${origin}/`)) return route.continue();
      hp.external.push(u);
      return route.abort("blockedbyclient");
    });
    page.on("console", (m) => {
      const t = m.text();
      if (/Content Security Policy|Refused to (load|execute|apply|connect|frame|evaluate)/i.test(t)) hp.consoleCsp.push(t);
    });
    page.on("pageerror", (e) => hp.pageErrors.push(String(e?.stack ?? e)));
    await page.addInitScript(CSP_LISTENER);
    const cspMark = host.cspReports.length;
    host.unexpected.length = 0;
    await page.goto(`${origin}/host.html`);
    await expect(page.locator("html[data-host-ready]")).toHaveCount(1);
    await use(hp);
    await hp.guard(cspMark);
  },
});

export { expect };
