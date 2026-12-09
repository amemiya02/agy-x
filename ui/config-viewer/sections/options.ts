// Allowed values of the enumerated settings (internal/config/validate.go),
// with the one-line meaning shown under a select.
import type { Option } from "../fields";

export const SANDBOX_MODES: Option[] = [
  { value: "read-only", label: "read-only", note: "No file writes." },
  { value: "workspace-write", label: "workspace-write", note: "Writes inside the workspace." },
  { value: "full-access", label: "full-access", note: "No OS sandbox." },
];

export const APPROVALS: Option[] = [
  { value: "on-failure", label: "on-failure", note: "Ask once after a sandbox or network denial." },
  { value: "on-request", label: "on-request", note: "Ask only when the agent requests elevation." },
  { value: "untrusted", label: "untrusted", note: "Only safe commands run unattended." },
  { value: "never", label: "never", note: "No human; anything that would ask is denied." },
];

export const FAIL_MODES: Option[] = [
  { value: "open", label: "open", note: "Allow when agy-x does not answer in time." },
  { value: "closed", label: "closed", note: "Deny when agy-x does not answer in time." },
];

export const WINDOWS_SHELLS: Option[] = [
  { value: "powershell", label: "powershell" },
  { value: "pwsh", label: "pwsh" },
  { value: "cmd", label: "cmd" },
];

export const DECISIONS: Option[] = [
  { value: "allow", label: "allow", note: "Runs without asking." },
  { value: "ask", label: "ask", note: "Asks for approval to continue." },
  { value: "force_ask", label: "force_ask", note: "A human must approve; stricter than ask." },
  { value: "deny", label: "deny", note: "Never allowed." },
];

/** Tool selectors a rule accepts besides MCP tool names. */
export const TOOL_SELECTORS = ["*", "read", "write", "command", "mcp", "browser", "network", "other"];
