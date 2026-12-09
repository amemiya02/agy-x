// Test-host plumbing shared by the payload capture and the Playwright host:
// a synthetic git workspace, a private agy-x data/home directory, and the
// real `agy-x mcp-server` spoken to over stdio with the MCP client SDK, as
// Antigravity does. Nothing here touches the user's agy-x state or repos.
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, mkdirSync, realpathSync, rmSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { Client } from "@modelcontextprotocol/client";
import { StdioClientTransport } from "@modelcontextprotocol/client/stdio";

const here = dirname(fileURLToPath(import.meta.url));
export const repoRoot = resolve(here, "..", "..", "..");
const exe = process.platform === "win32" ? ".exe" : "";

/** agyxBinary returns the binary to drive: $AGYX_BIN, else bin/agy-x
 * (built by `make build`; the Playwright global setup builds it). */
export function agyxBinary() {
  // Absolute: the helpers run the binary with the sandbox as cwd.
  const bin = process.env.AGYX_BIN ? resolve(process.env.AGYX_BIN) : join(repoRoot, "bin", `agy-x${exe}`);
  if (!existsSync(bin)) throw new Error(`agy-x binary not found at ${bin}; run \`make build\` or set AGYX_BIN`);
  return bin;
}

export function buildBinary() {
  const out = join(repoRoot, "bin", `agy-x${exe}`);
  execFileSync("go", ["build", "-trimpath", "-o", out, "./cmd/agy-x"], {
    cwd: repoRoot,
    env: { ...process.env, CGO_ENABLED: "0" },
    stdio: "inherit",
  });
  return out;
}

const gitEnv = {
  GIT_AUTHOR_NAME: "agy-x test",
  GIT_AUTHOR_EMAIL: "test@agy-x.invalid",
  GIT_COMMITTER_NAME: "agy-x test",
  GIT_COMMITTER_EMAIL: "test@agy-x.invalid",
  GIT_CONFIG_NOSYSTEM: "1",
};

function git(cwd, ...args) {
  const r = spawnSync("git", ["-c", "commit.gpgSign=false", "-c", "init.defaultBranch=main", ...args], {
    cwd,
    env: { ...process.env, ...gitEnv },
    encoding: "utf8",
  });
  if (r.status !== 0) throw new Error(`git ${args.join(" ")}: ${r.stderr}`);
  return r.stdout.trim();
}

/** makeSandbox creates a private home, data dir and a committed git
 * workspace with a small Go module, a trusted gate config, and some
 * uncommitted changes. */
export function makeSandbox() {
  const root = realpathSync(mkdtempSync(join(tmpdir(), "agyx-ui-")));
  const home = join(root, "home");
  const data = join(root, "data");
  const ws = join(root, "ws");
  for (const d of [home, data, ws]) mkdirSync(d, { recursive: true });
  const files = {
    "go.mod": "module example.com/calc\n\ngo 1.22\n",
    "calc.go": "package calc\n\n// Add returns a+b.\nfunc Add(a, b int) int { return a + b }\n\n// Sub returns a-b.\nfunc Sub(a, b int) int { return a - b }\n",
    "README.md": "# calc\n\nA tiny module used by the agy-x UI tests.\n",
    "notes.txt": "line one\nline two\nline three\n",
    "agy-x.toml":
      'version = 1\nprofile = "dev"\n\n[gate]\nenabled = true\nmax_attempts = 3\n\n[[gate.checks]]\nname = "no-todo"\nmatch = ["**/*.txt"]\ncommand = "! grep -Hn TODO {files}"\ntimeout = "20s"\n',
  };
  for (const [name, body] of Object.entries(files)) writeFileSync(join(ws, name), body);
  git(ws, "init", "-q");
  git(ws, "add", "-A");
  git(ws, "commit", "-q", "-m", "init");
  writeFileSync(join(ws, "calc.go"), files["calc.go"] + "\n// Mul returns a*b.\nfunc Mul(a, b int) int { return a * b }\n");
  writeFileSync(join(ws, "draft.txt"), "an untracked draft\n");
  const env = {
    ...Object.fromEntries(
      Object.entries(process.env).filter(([k]) => !/^(HOME|USERPROFILE|AGYX_.*|XDG_CONFIG_HOME|XDG_DATA_HOME)$/i.test(k)),
    ),
    HOME: home,
    USERPROFILE: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    AGYX_DATA_DIR: data,
    AGYX_CONFIG: join(data, "none.toml"),
    AGYX_PRETOOL_BUDGET_MS: "5000",
    ...gitEnv,
  };
  return { root, home, data, ws, env, git: (...a) => git(ws, ...a) };
}

/** connect starts `agy-x mcp-server` in sb and returns a connected client
 * advertising the MCP Apps and Antigravity UI extensions. */
export async function connect(sb, name = "agyx-test-host") {
  const transport = new StdioClientTransport({
    command: agyxBinary(),
    args: ["mcp-server"],
    cwd: sb.ws,
    env: sb.env,
    stderr: "pipe",
  });
  const client = new Client(
    { name, version: "1.0.0" },
    {
      capabilities: {
        extensions: {
          "io.modelcontextprotocol/ui": { mimeTypes: ["text/html;profile=mcp-app"] },
          "com.google.antigravity/ui": { entrypoints: true },
        },
      },
    },
  );
  await client.connect(transport);
  return client;
}

/** call runs a tool with the sandbox workspace filled in. */
export async function call(client, sb, name, args = {}) {
  return client.callTool({ name, arguments: { workspace: sb.ws, ...args } });
}

/** trust marks the sandbox's agy-x.toml trusted (the user's decision in a
 * real install; here the test makes it). */
export function trust(sb) {
  execFileSync(agyxBinary(), ["ctl", "trust", join(sb.ws, "agy-x.toml")], { env: sb.env, cwd: sb.ws, stdio: "pipe" });
}

/** hook runs `agy-x hook <event>` with input, as the host does. */
export function hook(sb, event, input) {
  const out = execFileSync(agyxBinary(), ["hook", event], {
    env: sb.env,
    cwd: sb.ws,
    input: JSON.stringify(input),
    encoding: "utf8",
  });
  return JSON.parse(out || "{}");
}

/** shutdown stops the sandbox daemon and removes the sandbox. */
export function shutdown(sb) {
  try {
    execFileSync(agyxBinary(), ["ctl", "shutdown"], { env: sb.env, stdio: "pipe", timeout: 10_000 });
  } catch {
    // Already stopped.
  }
  const pid = join(sb.data, "run", "daemon.pid");
  const deadline = Date.now() + 5000;
  while (existsSync(pid) && Date.now() < deadline) {
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 50);
  }
  rmSync(sb.root, { recursive: true, force: true, maxRetries: 3 });
}
