// Payloads of the policy editor tools (internal/daemon/tools_phase3.go,
// internal/config). Typed from the recorded fixtures in tests/fixtures:
// x_config_view.json, app_config_read.json, app_config_validate.*.json.
// Go nil slices and maps marshal as null, so every slice/map that the
// schema can leave empty is `| null`.

export type Layer = "workspace" | "global";
export type Severity = "error" | "warning";

/** config.Issue: one validation finding addressed by a dotted path (or the
 * file path for a TOML syntax error). */
export interface ConfigIssue {
  severity: Severity;
  path: string;
  message: string;
}

/** config.Profile. */
export interface ConfigProfile {
  description: string;
  sandbox: string; // read-only | workspace-write | full-access
  network: boolean;
  approval: string; // on-failure | on-request | untrusted | never
  fail_mode: string; // open | closed
  wrap_on_ask: boolean;
  gate: boolean;
}

/** config.Rule (omitempty fields are absent when empty). */
export interface PolicyRule {
  id: string;
  description?: string;
  decision: string; // allow | ask | force_ask | deny
  reason?: string;
  tools?: string[];
  commands?: string[];
  paths?: string[];
  except_paths?: string[];
  profiles?: string[];
  managed?: boolean;
  disabled?: boolean;
}

/** config.GateCheck. timeout is a Go duration string ("1m30s", "0s"). */
export interface GateCheck {
  name: string;
  languages?: string[];
  match: string[] | null;
  command: string;
  require_file?: string;
  timeout: string;
  profiles?: string[];
  disabled?: boolean;
}

export interface SandboxConfig {
  writable_roots: string[] | null;
  extra_writable: string[] | null;
  deny_read: string[] | null;
  deny_write: string[] | null;
  command_timeout: string;
  windows_shell: string;
  escalation_ttl: string;
}

export interface GateConfig {
  enabled: boolean;
  timeout: string;
  max_attempts: number;
  max_report_bytes: number;
  checks: GateCheck[] | null;
}

export interface MemoryConfig {
  enabled: boolean;
  top_k: number;
  max_inject_bytes: number;
  govern_interval: string;
  staging_threshold: number;
  min_utility: number;
  stale_after: string;
  archive_after: string;
  require_approval: boolean;
}

export interface LSPServer {
  command: string[] | null;
  extensions: string[] | null;
  language_id: string;
  root_markers: string[] | null;
  init_options?: Record<string, unknown>;
  disabled?: boolean;
}

export interface CodeIntelConfig {
  enabled: boolean;
  idle_ttl: string;
  max_servers: number;
  servers: Record<string, LSPServer> | null;
}

export interface TranscriptConfig {
  large_read_bytes: number;
  verbose_output_bytes: number;
  probe_mcp: boolean;
  context_window: number;
}

export interface BridgeConfig {
  enabled: boolean;
  include_global: boolean;
  max_bytes: number;
  sources: string[] | null;
}

export interface WorktreeConfig {
  dir: string;
  branch_prefix: string;
  max_active: number;
  verify_checks: string[] | null;
}

export interface DaemonConfig {
  idle_exit: string;
  reap_interval: string;
  conversation_idle: string;
  max_rss_mb: number;
  log_level: string;
  pre_tool_budget: string;
}

/** config.Config: the built-in defaults merged with the one file read
 * (config.LoadBytes), managed rules appended. */
export interface AgyConfig {
  version: number;
  profile: string;
  sandbox: SandboxConfig;
  profiles: Record<string, ConfigProfile> | null;
  rules: PolicyRule[] | null;
  executables: Record<string, string> | null;
  safe_commands: string[] | null;
  gate: GateConfig;
  memory: MemoryConfig;
  codeintel: CodeIntelConfig;
  transcript: TranscriptConfig;
  bridge: BridgeConfig;
  worktree: WorktreeConfig;
  daemon: DaemonConfig;
}

/** configState: x_config_view, app_config_read and a successful
 * app_config_write all return it (config.FileState + layer + trusted). */
export interface ConfigState {
  path: string;
  exists: boolean;
  content: string;
  /** textutil.ShortHash of content; app_config_write's base_hash. */
  hash: string;
  issues: ConfigIssue[] | null;
  config: AgyConfig;
  layer: Layer;
  /** False only for an existing workspace file whose exact content the user
   * has not trusted: its settings are then ignored. */
  trusted: boolean;
}

/** app_config_validate success data (also when the content has errors). */
export interface ConfigValidateData {
  path: string;
  valid: boolean;
  issues: ConfigIssue[] | null;
  content: string;
  hash: string;
}

/** app_config_validate data when an edit could not be applied (isError;
 * the bridge reports only the error text, see Editor). */
export interface ConfigValidateFailure {
  path: string;
  valid: false;
  error: string;
}

/** app_config_write data on a base_hash mismatch (isError). */
export interface ConfigWriteConflict {
  conflict: true;
  current?: ConfigState;
}

/** app_config_write data when the edits do not validate (isError). */
export interface ConfigWriteRejected {
  issues: ConfigIssue[];
}

// ---- structured edits (config.Edit) ---------------------------------------

/** Values `set` accepts: scalars and arrays of strings (config.normalize). */
export type EditValue = string | number | boolean | string[];

/** The rule an upsert writes; every field it leaves empty is removed from
 * an existing [[rules]] block. */
export type RuleInput = Omit<PolicyRule, "managed">;

/** The check an upsert writes (timeout as a Go duration string). */
export interface CheckInput {
  name: string;
  languages?: string[];
  match: string[];
  command: string;
  require_file?: string;
  timeout?: string;
  profiles?: string[];
  disabled?: boolean;
}

export type ConfigEdit =
  | { op: "set"; path: string[]; value: EditValue }
  | { op: "delete"; path: string[] }
  | { op: "rule.upsert"; rule: RuleInput }
  | { op: "rule.delete"; id: string }
  | { op: "check.upsert"; check: CheckInput }
  | { op: "check.delete"; id: string };

/** Persisted draft of one file (app_ui_state, keyed by the file path). */
export interface Draft {
  path: string;
  /** Hash of the content the first edit was made against. */
  baseHash: string;
  edits: ConfigEdit[];
}

/** Persisted raw-text draft of one file. */
export interface RawDraft {
  path: string;
  baseHash: string;
  text: string;
}
