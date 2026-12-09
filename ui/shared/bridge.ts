import "./nojit";
import {
  App,
  applyDocumentTheme,
  applyHostStyleVariables,
  type McpUiHostContext,
} from "@modelcontextprotocol/ext-apps";
import { CallQueue } from "./queue";
import { mark, probe, recordError } from "./probe";
import type { CallResult, ToolEnvelope } from "./types";

export type ViewName = "inline" | "sidepanel" | "dashboard" | "config-viewer";

export type ToolResult = {
  content?: Array<{ type: string; text?: string }>;
  structuredContent?: unknown;
  isError?: boolean;
};

/** HostEvents holds the host's tool notifications for this view. They can
 * arrive right after connect(), before React has mounted, so they are
 * buffered here; each change replaces the object (an immutable snapshot for
 * useSyncExternalStore). */
export interface HostEvents {
  readonly input?: Record<string, unknown>;
  readonly result?: { envelope: ToolEnvelope; raw: ToolResult; text: string };
  readonly cancelled: boolean;
  readonly theme?: string;
}

export interface Bridge {
  app: App;
  view: ViewName;
  queue: CallQueue;
  /** call runs an app tool through the 3-concurrency queue. */
  call<T = unknown>(name: string, args?: Record<string, unknown>): Promise<CallResult<T>>;
  /** persist stores value under this view's key; it resolves false when
   * the write failed (the failure is also recorded in the probe). */
  persist(key: string, value: unknown): Promise<boolean>;
  restore<T = unknown>(key: string): Promise<{ found: boolean; value?: T }>;
  events(): HostEvents;
  subscribe(fn: () => void): () => void;
  /** onFlush registers work that must run before the frame may go away
   * (pending persistence). Returns an unregister function. */
  onFlush(fn: () => void): () => void;
  hostContext(): McpUiHostContext | undefined;
  canMessage(): boolean;
  canUpdateContext(): boolean;
  canOpenLinks(): boolean;
  openLink(url: string): Promise<void>;
  sendMessage(text: string): Promise<boolean>;
}

export function textOf(r: ToolResult): string {
  return (r.content ?? []).map((c) => c.text ?? "").join("\n");
}

/** applyContext applies the host theme and style variables and returns the
 * theme it applied, if any. */
function applyContext(ctx: McpUiHostContext | undefined): string | undefined {
  if (!ctx) return undefined;
  if (ctx.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
  if (!ctx.theme) return undefined;
  applyDocumentTheme(ctx.theme);
  document.documentElement.dataset.theme = ctx.theme;
  return ctx.theme;
}

/** measure returns the document's content size the way the SDK does. */
function measure(): { width: number; height: number } {
  const el = document.documentElement;
  const prev = el.style.height;
  el.style.height = "max-content";
  const height = Math.ceil(el.getBoundingClientRect().height);
  el.style.height = prev;
  return { width: Math.ceil(window.innerWidth), height };
}

/** autoSize sends size-changed now, then on every content resize
 * (coalesced to one per animation frame, only when the size changed). */
function autoSize(app: App): () => void {
  let last = { width: -1, height: -1 };
  let queued = false;
  const send = () => {
    const s = measure();
    if (s.width === last.width && s.height === last.height) return;
    last = s;
    if (!probe().marks["size-changed"]) mark("size-changed");
    app.sendSizeChanged(s).catch(recordError);
  };
  send();
  const ro = new ResizeObserver(() => {
    if (queued) return;
    queued = true;
    requestAnimationFrame(() => {
      queued = false;
      send();
    });
  });
  ro.observe(document.documentElement);
  ro.observe(document.body);
  return () => ro.disconnect();
}

/** createBridge connects to the host. Handlers are registered before
 * connect() so no notification is missed. */
export async function createBridge(view: ViewName, autoResize = true): Promise<Bridge> {
  const p = probe();
  p.view = view;
  // The SDK's own auto-resize waits for an animation frame before its first
  // size-changed (late, or never in a throttled background frame); the
  // bridge measures and sends the first size right after the handshake.
  const app = new App({ name: `agy-x-${view}`, version: "0.1.0" }, {}, { autoResize: false });
  const queue = new CallQueue();
  p.queue = () => ({ inFlight: queue.inFlight, peakInFlight: queue.peakInFlight, pending: queue.pending });
  let ev: HostEvents = { cancelled: false };
  const subs = new Set<() => void>();
  const flushers = new Set<() => void>();
  const update = (patch: Partial<HostEvents>) => {
    ev = { ...ev, ...patch };
    subs.forEach((fn) => fn());
  };
  const flush = () =>
    flushers.forEach((fn) => {
      try {
        fn();
      } catch (e) {
        recordError(e);
      }
    });

  app.ontoolinput = (params) => {
    update({ input: (params.arguments ?? {}) as Record<string, unknown> });
  };
  app.ontoolresult = (r) => {
    const raw = r as unknown as ToolResult;
    mark("toolresult");
    update({ result: { envelope: (raw.structuredContent ?? {}) as ToolEnvelope, raw, text: textOf(raw) }, cancelled: false });
  };
  app.ontoolcancelled = () => {
    update({ cancelled: true });
  };
  app.onhostcontextchanged = (ctx) => {
    const theme = applyContext(ctx as McpUiHostContext);
    if (theme) update({ theme });
  };
  app.onteardown = async () => {
    flush();
    return {};
  };
  // There is no reliable teardown event: flush whenever the frame may be
  // hidden or discarded.
  window.addEventListener("pagehide", flush);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") flush();
  });

  mark("app-created");
  await app.connect();
  mark("connected");
  if (autoResize) autoSize(app);
  const theme = applyContext(app.getHostContext());
  if (theme) update({ theme });

  const call = async <T,>(name: string, args: Record<string, unknown> = {}): Promise<CallResult<T>> =>
    queue.run(async () => {
      p.calls++;
      try {
        const r = (await app.callServerTool({ name, arguments: args })) as unknown as ToolResult;
        const env = (r.structuredContent ?? {}) as ToolEnvelope<T>;
        if (r.isError) {
          p.failedCalls++;
          // A refusal can carry data (a merge's conflicting paths, a gate's
          // failed checks): keep it so the view can show why.
          return { ok: false, data: env.data as T | undefined, text: textOf(r), error: env.error || textOf(r) || `${name} failed` };
        }
        return { ok: true, data: (env.data ?? (r.structuredContent as T)) as T, text: textOf(r) };
      } catch (e) {
        p.failedCalls++;
        recordError(e);
        return { ok: false, text: "", error: e instanceof Error ? e.message : String(e) };
      }
    });

  const caps = () => app.getHostCapabilities() as Record<string, unknown> | undefined;
  return {
    app,
    view,
    queue,
    call,
    // Eager persistence: the iframe can vanish at any time (no teardown
    // event). Values are wrapped ({v}) so that null and false persist too
    // (app_ui_state reads when value is absent or null).
    async persist(key, value) {
      const r = await call("app_ui_state", { key: `${view}:${key}`, value: { v: value ?? null } });
      if (r.ok) p.persisted++;
      else recordError(`persist ${key}: ${r.error}`);
      return r.ok;
    },
    async restore<T,>(key: string) {
      const r = await call<{ value?: { v?: T } }>("app_ui_state", { key: `${view}:${key}` });
      if (!r.ok || !r.data?.value || typeof r.data.value !== "object" || !("v" in r.data.value)) return { found: false };
      return { found: true, value: r.data.value.v as T };
    },
    events: () => ev,
    subscribe(fn) {
      subs.add(fn);
      return () => subs.delete(fn);
    },
    onFlush(fn) {
      flushers.add(fn);
      return () => flushers.delete(fn);
    },
    hostContext: () => app.getHostContext(),
    canMessage: () => !!caps()?.message,
    canUpdateContext: () => !!caps()?.updateModelContext,
    canOpenLinks: () => !!caps()?.openLinks,
    async openLink(url) {
      if (!caps()?.openLinks) return;
      await app.openLink({ url });
    },
    async sendMessage(text) {
      if (!caps()?.message) return false;
      try {
        const r = await app.sendMessage({ role: "user", content: [{ type: "text", text }] });
        return !(r as { isError?: boolean }).isError;
      } catch (e) {
        recordError(e);
        return false;
      }
    },
  };
}
