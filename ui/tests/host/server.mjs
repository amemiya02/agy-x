// The test host server. It drives the synthetic scenario against the real
// `agy-x mcp-server` (scenario.mjs), then serves on 127.0.0.1:
//
//   GET  /host.html          the host page (page.ts, bundled by buildHostPage)
//   GET  /frame/<view>.html  the view document read from the server with
//                            resources/read, under the production CSP
//   POST /rpc                {method, params} → the MCP client
//   POST /csp-report         CSP violation reports (report-uri)
//
// Every other request is a 404 and is recorded: a view must not load
// anything but its own document.
import { createServer } from "node:http";
import { existsSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "vite";
import { setupScenario } from "./scenario.mjs";
import { shutdown } from "./agyx.mjs";

const here = dirname(fileURLToPath(import.meta.url));
export const hostBundle = join(here, ".build", "host.js");

/** buildHostPage bundles page.ts (and the ext-apps AppBridge) into one
 * script for the host page. */
export async function buildHostPage() {
  await build({
    configFile: false,
    logLevel: "warn",
    define: { "process.env.NODE_ENV": JSON.stringify("production") },
    build: {
      outDir: dirname(hostBundle),
      emptyOutDir: true,
      minify: false,
      lib: { entry: join(here, "page.ts"), formats: ["es"], fileName: () => "host.js" },
    },
  });
  return hostBundle;
}

/** frameCsp is the policy a view runs under: the host's default-src 'none'
 * with inline script/style and data:/blob: media, widened only by the
 * domains the resource declares in _meta.ui.csp (agy-x declares none).
 * 'self' is not granted, so even a request back to this server violates. */
export function frameCsp(meta) {
  const res = (meta?.ui?.csp?.resourceDomains ?? []).join(" ");
  const conn = (meta?.ui?.csp?.connectDomains ?? []).join(" ");
  const src = (base) => `${base}${res ? ` ${res}` : ""}`;
  return [
    "default-src 'none'",
    src("script-src 'unsafe-inline'"),
    src("style-src 'unsafe-inline'"),
    src("img-src data: blob:"),
    src("font-src data:"),
    src("media-src data: blob:"),
    conn ? `connect-src ${conn}` : "connect-src 'none'",
    "frame-src 'none'",
    "object-src 'none'",
    "base-uri 'none'",
    "form-action 'none'",
    "report-uri /csp-report",
  ].join("; ");
}

const HOST_HTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>agy-x test host</title>
<style>
  :root { color-scheme: light dark; font: 13px system-ui, sans-serif; }
  html[data-theme="dark"] { background: #1e1f22; color: #ddd; }
  body { margin: 12px; }
  #stage { outline: 1px dashed #8884; width: max-content; }
</style></head>
<body><div id="stage"></div><script type="module" src="/host.js"></script></body></html>`;

function readBody(req, limit = 8 << 20) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let n = 0;
    req.on("data", (c) => {
      n += c.length;
      if (n > limit) {
        reject(new Error("request body too large"));
        req.destroy();
        return;
      }
      chunks.push(c);
    });
    req.on("end", () => resolve(Buffer.concat(chunks).toString("utf8")));
    req.on("error", reject);
  });
}

/** startHost runs the scenario and the HTTP host. close() stops both and
 * removes the sandbox. */
export async function startHost() {
  if (!existsSync(hostBundle)) await buildHostPage();
  const hostJs = readFileSync(hostBundle);
  const { sb, client, ids } = await setupScenario();
  const cspReports = [];
  const unexpected = [];
  const rpcLog = [];
  const frames = new Map();

  async function frame(view) {
    if (!frames.has(view)) {
      const r = await client.readResource({ uri: `ui://agy-x/${view}` });
      const c = r.contents?.[0];
      if (!c?.text) throw new Error(`resources/read ui://agy-x/${view}: no text`);
      if (c.mimeType !== "text/html;profile=mcp-app") throw new Error(`ui://agy-x/${view}: MIME ${c.mimeType}`);
      const listed = (await client.listResources()).resources.find((x) => x.uri === `ui://agy-x/${view}`);
      frames.set(view, { html: c.text, csp: frameCsp(c._meta ?? listed?._meta) });
    }
    return frames.get(view);
  }

  async function rpc(method, params) {
    switch (method) {
      case "tools/call":
        return client.callTool(params);
      case "tools/list":
        return client.listTools();
      case "resources/list":
        return client.listResources();
      default:
        throw new Error(`unsupported method ${method}`);
    }
  }

  const server = createServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    const send = (status, type, body, headers = {}) => {
      res.writeHead(status, { "content-type": type, "cache-control": "no-store", ...headers });
      res.end(body);
    };
    try {
      if (req.method === "GET" && url.pathname === "/host.html") {
        return send(200, "text/html; charset=utf-8", HOST_HTML, {
          "content-security-policy": "default-src 'self'; style-src 'unsafe-inline'; frame-src 'self'",
        });
      }
      if (req.method === "GET" && url.pathname === "/host.js") return send(200, "text/javascript", hostJs);
      const m = /^\/frame\/([a-z-]+)\.html$/.exec(url.pathname);
      if (req.method === "GET" && m) {
        const f = await frame(m[1]);
        return send(200, "text/html; charset=utf-8", f.html, { "content-security-policy": f.csp });
      }
      if (req.method === "POST" && url.pathname === "/rpc") {
        const { method, params } = JSON.parse(await readBody(req));
        const started = Date.now();
        try {
          const result = await rpc(method, params ?? {});
          rpcLog.push({ method, name: params?.name, ms: Date.now() - started, isError: !!result?.isError });
          return send(200, "application/json", JSON.stringify({ result }));
        } catch (e) {
          rpcLog.push({ method, name: params?.name, ms: Date.now() - started, error: String(e?.message ?? e) });
          return send(200, "application/json", JSON.stringify({ error: String(e?.message ?? e) }));
        }
      }
      if (req.method === "POST" && url.pathname === "/csp-report") {
        const body = await readBody(req, 1 << 20);
        try {
          cspReports.push(JSON.parse(body)["csp-report"] ?? JSON.parse(body));
        } catch {
          cspReports.push({ raw: body });
        }
        return send(204, "text/plain", "");
      }
      unexpected.push(`${req.method} ${url.pathname}`);
      return send(404, "text/plain", "not found");
    } catch (e) {
      return send(500, "text/plain", String(e?.stack ?? e));
    }
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const url = `http://127.0.0.1:${server.address().port}`;

  return {
    url,
    sb,
    ids,
    client,
    cspReports,
    unexpected,
    rpcLog,
    async close() {
      await new Promise((resolve) => server.close(resolve));
      server.closeAllConnections?.();
      await client.close().catch(() => undefined);
      shutdown(sb);
    },
  };
}
