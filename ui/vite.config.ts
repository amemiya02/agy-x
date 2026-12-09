import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { viteSingleFile } from "vite-plugin-singlefile";
import { resolve } from "node:path";

// One self-contained HTML document per view (MCP Apps default CSP forbids
// external scripts, styles, fonts and CDNs). Selected with VIEW=<name>.
const view = process.env.VIEW ?? "inline";
const views = ["inline", "sidepanel", "dashboard", "config-viewer"];
if (!views.includes(view)) throw new Error(`unknown VIEW ${view}`);

export default defineConfig({
  root: resolve(import.meta.dirname, view),
  base: "./",
  plugins: [react(), viteSingleFile({ removeViteModuleLoader: true })],
  resolve: { alias: { "@shared": resolve(import.meta.dirname, "shared") } },
  build: {
    outDir: resolve(import.meta.dirname, "dist", view),
    emptyOutDir: true,
    target: "es2022",
    minify: true,
    cssCodeSplit: false,
    assetsInlineLimit: 100_000_000,
    modulePreload: false,
    reportCompressedSize: false,
  },
  define: { "process.env.NODE_ENV": JSON.stringify("production") },
});
