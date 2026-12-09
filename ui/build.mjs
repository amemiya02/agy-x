// Builds every view into a single HTML file and copies it into the Go embed dir.
import { build } from "vite";
import { copyFileSync, mkdirSync, statSync, readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const out = resolve(here, "..", "internal", "uiassets", "dist");
mkdirSync(out, { recursive: true });
const views = process.argv.slice(2).length ? process.argv.slice(2) : ["inline", "sidepanel", "dashboard", "config-viewer"];
// Budgets are regression guards well under the host 10 MiB resource cap; the
// inline card is kept smallest because it mounts once per chat message.
const budgets = { inline: 700_000, sidepanel: 2_000_000, dashboard: 2_000_000, "config-viewer": 2_000_000 };
for (const view of views) {
  process.env.VIEW = view;
  await build({ configFile: resolve(here, "vite.config.ts"), logLevel: "warn" });
  const html = resolve(here, "dist", view, "index.html");
  const body = readFileSync(html, "utf8");
  if (/<script[^>]+src=|<link[^>]+href=["']https?:/i.test(body)) throw new Error(`${view}: external asset reference found (CSP default-src 'none')`);
  if (/https?:\/\/fonts\.|@import\s+url\(/i.test(body)) throw new Error(`${view}: external font/CSS import found`);
  const size = statSync(html).size;
  if (size > budgets[view]) throw new Error(`${view}: bundle ${size} bytes exceeds budget ${budgets[view]}`);
  copyFileSync(html, resolve(out, `${view}.html`));
  console.log(`${view}: ${(size / 1024).toFixed(1)} KiB`);
}
