// Host-emulation tests: each view in a sandboxed iframe under the
// production CSP, connected to the real agy-x server (tests/host/).
import { defineConfig, devices } from "@playwright/test";

export default defineConfig({
  testDir: "tests/e2e",
  globalSetup: "./tests/e2e/global-setup.ts",
  timeout: 60_000,
  expect: { timeout: 10_000 },
  fullyParallel: false,
  // Each worker drives its own sandbox (data dir, daemon, workspace).
  workers: process.env.CI ? 2 : 3,
  retries: 0,
  forbidOnly: !!process.env.CI,
  reporter: process.env.CI ? [["list"], ["junit", { outputFile: "test-results/e2e.xml" }]] : [["list"]],
  use: {
    ...devices["Desktop Chrome"],
    viewport: { width: 1100, height: 900 },
    trace: "retain-on-failure",
    // No network outside the test host: the fixtures also abort and record
    // every other request.
    offline: false,
  },
  projects: [{ name: "chromium", use: { browserName: "chromium" } }],
});
