// The test host page: it plays Antigravity's part for one view at a time.
// Each view is mounted in a sandboxed iframe (opaque origin) whose document
// the host server serves with the production CSP, and connected with the
// ext-apps AppBridge over postMessage. tools/call from the view is proxied
// to the real `agy-x mcp-server` through the host server's /rpc endpoint.
// Tests drive it through window.agyxHost.
import { AppBridge, PostMessageTransport } from "@modelcontextprotocol/ext-apps/app-bridge";

type Json = Record<string, unknown>;

export interface MountOptions {
  view: "inline" | "sidepanel" | "dashboard" | "config-viewer";
  /** The model tool whose result the view renders (sent after initialize). */
  tool?: string;
  args?: Json;
  /** A result to send instead of calling tool (a remount re-sends the
   * stored result of the same chat message). */
  result?: Json;
  theme?: "light" | "dark";
  width?: number;
  /** Delay every proxied app call by this long, so a burst overlaps. */
  delayMs?: number;
}

export interface HostEvent {
  t: number;
  frame: number;
  type: string;
  detail?: unknown;
}

interface Mounted {
  n: number;
  opts: MountOptions;
  iframe: HTMLIFrameElement;
  bridge: AppBridge;
  tool?: Json;
}

const INLINE_MIN = 150;
const INLINE_MAX = 800;

const events: HostEvent[] = [];
let seq = 0;
let current: Mounted | undefined;
let inFlight = 0;
let peak = 0;
let total = 0;
let toolList: Array<Json> | undefined;

function log(frame: number, type: string, detail?: unknown) {
  events.push({ t: performance.now(), frame, type, detail });
}

async function rpc(method: string, params: Json): Promise<Json> {
  const r = await fetch("/rpc", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ method, params }),
  });
  const body = (await r.json()) as { result?: Json; error?: string };
  if (body.error) throw new Error(body.error);
  return body.result ?? {};
}

async function toolInfo(name: string): Promise<Json | undefined> {
  if (!toolList) toolList = ((await rpc("tools/list", {})).tools ?? []) as Array<Json>;
  return toolList.find((t) => t.name === name);
}

function context(opts: MountOptions, tool: Json | undefined, n: number): Json {
  return {
    theme: opts.theme ?? "light",
    displayMode: opts.view === "inline" ? "inline" : "fullscreen",
    availableDisplayModes: ["inline", "fullscreen"],
    platform: "desktop",
    locale: "en-US",
    timeZone: "UTC",
    containerDimensions: opts.view === "inline" ? { width: opts.width ?? 720, maxHeight: INLINE_MAX } : { width: opts.width ?? 900, height: 760 },
    ...(tool ? { toolInfo: { id: `call-${n}`, tool } } : {}),
  };
}

async function mount(opts: MountOptions): Promise<number> {
  if (current) await teardown();
  const n = ++seq;
  inFlight = 0;
  peak = 0;
  total = 0;
  // The tool ran before the card exists: fetch its result first.
  let result = opts.result;
  if (!result && opts.tool) result = await rpc("tools/call", { name: opts.tool, arguments: opts.args ?? {} });
  const tool = opts.tool ? await toolInfo(opts.tool) : undefined;

  const iframe = document.createElement("iframe");
  iframe.setAttribute("sandbox", "allow-scripts");
  iframe.dataset.testid = `frame-${opts.view}`;
  iframe.dataset.n = String(n);
  iframe.title = opts.view;
  iframe.style.border = "0";
  iframe.style.display = "block";
  iframe.style.width = `${opts.width ?? (opts.view === "inline" ? 720 : 900)}px`;
  iframe.style.height = opts.view === "inline" ? `${INLINE_MIN}px` : "760px";
  document.getElementById("stage")!.append(iframe);

  const bridge = new AppBridge(
    null,
    { name: "agyx-test-host", version: "1.0.0" },
    {
      openLinks: {},
      serverTools: {},
      serverResources: {},
      logging: {},
      updateModelContext: { text: {} },
      message: { text: {} },
    },
    { hostContext: context(opts, tool, n) as never },
  );
  bridge.oncalltool = async (params) => {
    // Only the current mount's calls count: mount() resets the counters, and
    // a call of a view torn down abruptly can still finish after that.
    const counted = n === seq;
    if (counted) {
      inFlight++;
      total++;
      if (inFlight > peak) peak = inFlight;
    }
    log(n, "call", { name: params.name, args: params.arguments ?? {} });
    try {
      if (opts.delayMs) await new Promise((r) => setTimeout(r, opts.delayMs));
      const r = await rpc("tools/call", params as unknown as Json);
      log(n, "call-done", { name: params.name, args: params.arguments ?? {}, isError: !!r.isError });
      return r as never;
    } catch (e) {
      log(n, "call-done", { name: params.name, args: params.arguments ?? {}, error: String(e) });
      throw e;
    } finally {
      if (counted && n === seq) inFlight--;
    }
  };
  bridge.onsizechange = ({ width, height }) => {
    log(n, "size", { width, height });
    if (opts.view === "inline" && height != null) {
      iframe.style.height = `${Math.max(1, Math.min(INLINE_MAX, Math.ceil(height)))}px`;
    }
  };
  bridge.oninitialized = () => {
    log(n, "initialized");
    if (!opts.tool) return;
    void bridge.sendToolInput({ arguments: opts.args ?? {} });
    if (result) void bridge.sendToolResult(result as never);
  };
  bridge.onmessage = async (p) => {
    log(n, "message", p);
    return {};
  };
  bridge.onopenlink = async (p) => {
    log(n, "openlink", p);
    return {};
  };
  bridge.onupdatemodelcontext = async (p) => {
    log(n, "context", p);
    return {};
  };
  bridge.onloggingmessage = (p) => log(n, "log", p);
  bridge.onrequestteardown = () => log(n, "request-teardown");
  // Listen before the document loads, so ui/initialize is not missed.
  await bridge.connect(new PostMessageTransport(iframe.contentWindow!, iframe.contentWindow!));
  iframe.src = `/frame/${opts.view}.html?n=${n}`;
  current = { n, opts: { ...opts, result }, iframe, bridge, tool };
  log(n, "mount", { view: opts.view });
  return n;
}

/** teardown asks the view to finish (ui/resource-teardown, bounded) and
 * removes the frame, as a host does when the chat scrolls away. */
async function teardown(graceful = true): Promise<void> {
  const m = current;
  if (!m) return;
  current = undefined;
  if (graceful) {
    await Promise.race([m.bridge.teardownResource({}).catch(() => undefined), new Promise((r) => setTimeout(r, 1000))]);
  }
  m.iframe.remove();
  await m.bridge.close().catch(() => undefined);
  log(m.n, "teardown", { graceful });
}

/** remount mounts the same view with the same stored tool result again. */
async function remount(graceful = true): Promise<number> {
  const m = current;
  if (!m) throw new Error("nothing mounted");
  await teardown(graceful);
  return mount(m.opts);
}

function setTheme(theme: "light" | "dark") {
  const m = current;
  if (!m) throw new Error("nothing mounted");
  document.documentElement.dataset.theme = theme;
  m.opts.theme = theme;
  // setHostContext replaces the whole context; the view is sent only the
  // fields that changed (theme).
  m.bridge.setHostContext(context(m.opts, m.tool, m.n) as never);
  log(m.n, "theme", { theme });
}

declare global {
  interface Window {
    agyxHost: {
      mount: typeof mount;
      teardown: typeof teardown;
      remount: typeof remount;
      setTheme: typeof setTheme;
      events: () => HostEvent[];
      stats: () => { inFlight: number; peak: number; total: number; frame: number };
      call: (name: string, args?: Json) => Promise<Json>;
    };
  }
}

window.agyxHost = {
  mount,
  teardown,
  remount,
  setTheme,
  events: () => events.slice(),
  stats: () => ({ inFlight, peak, total, frame: current?.n ?? 0 }),
  call: (name, args = {}) => rpc("tools/call", { name, arguments: args }),
};
document.documentElement.dataset.hostReady = "1";
