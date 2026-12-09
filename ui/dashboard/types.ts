// Payloads the dashboard reads, typed exactly as the daemon emits them
// (tests/fixtures/*.json). Untagged Go structs keep their Go field names;
// Go nil slices arrive as null. Times: worktrees, memories, memory audit,
// gate runs, LSP servers, logs and archives are ISO-8601 strings; analytics
// and daemon status use epoch milliseconds. Gate check and gate result
// `duration` are nanoseconds (Go time.Duration); gate run `duration_ms` is
// milliseconds.

// ---- x_dashboard (host tool result) -----------------------------------------

export type DashboardTab = "worktrees" | "memory" | "analytics" | "gates" | "system";

export interface DashboardData {
  tab?: string;
  counts?: {
    /** worktree status -> count (removed excluded). */
    worktrees?: Record<string, number>;
    /** memory status -> count, plus `staged` (unprocessed candidates). */
    memory?: Record<string, number>;
  };
}

// ---- quality gate (internal/gate) -------------------------------------------

export type CheckStatus = "pass" | "fail" | "skipped" | "error" | "timeout";

export interface GateCheck {
  name: string;
  command: string;
  files?: string[];
  exit_code: number;
  /** nanoseconds */
  duration: number;
  status: CheckStatus | string;
  reason?: string;
  output?: string;
}

export interface GateResult {
  status: "pass" | "fail" | "skipped" | "error" | string;
  checks: GateCheck[] | null;
  files: string[] | null;
  error_hash?: string;
  report?: string;
  /** nanoseconds */
  duration: number;
}

// ---- worktrees (internal/worktree, untagged) ------------------------------------

export type WorktreeStatus = "active" | "verified" | "merged" | "conflict" | "abandoned" | "removed" | "missing";

export interface Worktree {
  Name: string;
  Path: string;
  Branch: string;
  BaseRef: string;
  BaseOID: string;
  Task: string;
  Status: WorktreeStatus | string;
  Conversation: string;
  Ahead: number;
  Behind: number;
  /** uncommitted changes (porcelain paths) */
  Dirty: string[] | null;
  LastVerify: GateResult | null;
  /** ISO-8601 */
  CreatedAt: string;
  /** ISO-8601 */
  UpdatedAt: string;
}

/** app_worktrees */
export interface WorktreesData {
  maxActive: number;
  worktrees: Worktree[] | null;
}

/** app_worktree_action refresh */
export interface WorktreeRefreshData {
  worktree: Worktree;
}

/** app_worktree_action verify (card "gate") */
export interface WorktreeVerifyData {
  name: string;
  result: GateResult;
}

export interface Preflight {
  Clean: boolean;
  Conflicts: string[] | null;
  Target: string;
  TargetOID: string;
  MergeBase: string;
  Commits: number;
}

/** app_worktree_action preflight (card "worktree") */
export interface WorktreePreflightData {
  name: string;
  preflight: Preflight;
}

export interface MergeResult {
  Merged: boolean;
  Commit: string;
  Conflicts: string[] | null;
  CheckpointID: string;
  Summary: string;
}

/** app_worktree_action merge (card "worktree-merge") */
export interface WorktreeMergeData {
  name: string;
  result: MergeResult;
}

/** vcs.Archive (tagged) */
export interface WorktreeArchive {
  id: string;
  tree: string;
  label?: string;
  source: string;
  conversation?: string;
  files: number;
  bytes: number;
  meta?: Record<string, string>;
  /** ISO-8601 */
  created_at: string;
}

/** app_worktree_action cleanup (card "worktrees") */
export interface WorktreeCleanupData {
  removed: string[] | null;
  /** forced removal: the branch tip kept reachable under refs/agy-x/archive/ */
  pinned?: { ref: string; tip: string };
  /** forced removal: the worktree's files archived in Shadow Git */
  archive?: WorktreeArchive;
}

/** app_diff_page */
export interface DiffPage {
  lines: string[] | null;
  nextCursor: string;
  total: number;
}

// ---- memory (internal/memory, untagged) ----------------------------------------

export type MemoryStatus = "pending" | "active" | "pinned" | "stale" | "archived";
export type MemoryKind = "fix" | "preference" | "convention" | "command" | "fact" | "warning";
export type MemoryAction = "approve" | "pin" | "unpin" | "archive" | "restore" | "delete" | "edit";

export interface MemoryEvidence {
  conversation?: string;
  steps?: number[];
  files?: string[];
  symbols?: string[];
  commands?: string[];
  source?: string;
}

export interface Memory {
  ID: number;
  /** "" = global */
  Workspace: string;
  Kind: MemoryKind | string;
  Content: string;
  /** workspace-relative dir/file it applies to ("" = whole workspace) */
  ScopePath: string;
  Status: MemoryStatus | string;
  Utility: number;
  Hits: number;
  Injections: number;
  Evidence: MemoryEvidence;
  StaleReason: string;
  /** ISO-8601 */
  CreatedAt: string;
  /** ISO-8601 */
  UpdatedAt: string;
  /** ISO-8601 or null */
  LastUsedAt: string | null;
}

/** app_memory_list */
export interface MemoryListData {
  memories: Memory[] | null;
  nextCursor: string;
  /** status -> count, plus `staged`; present when the call has a workspace */
  counts?: Record<string, number>;
}

/** app_memory_action returns the memory after the action (for delete: as
 * it was before it was deleted). */
export type MemoryActionData = Memory;

export interface MemoryAuditEntry {
  ID: number;
  MemoryID: number;
  Action: string;
  Actor: string;
  /** JSON object */
  Detail: string;
  /** ISO-8601 */
  CreatedAt: string;
}

/** app_memory_audit */
export interface MemoryAuditData {
  id: number;
  entries: MemoryAuditEntry[] | null;
}

// ---- analytics (internal/daemon/analytics.go) -----------------------------------

export interface TokenTotals {
  turns: number;
  conversations: number;
  /** includes cache reads */
  inputTokens: number;
  cacheReadTokens: number;
  outputTokens: number;
  cacheHitRatio: number;
}

export interface DailyRow extends TokenTotals {
  /** YYYY-MM-DD, daemon local time */
  day: string;
}

/** Per model; `turns` counts planner responses (transcript steps). */
export interface ModelRow extends TokenTotals {
  model: string;
}

export interface WorkspaceRow extends TokenTotals {
  workspace: string;
}

export interface ConversationRow extends TokenTotals {
  id: string;
  workspace: string;
  model: string;
  title: string;
  /** epoch ms */
  lastSeen: number;
}

export interface HookLatency {
  event: string;
  count: number;
  p50Ms: number;
  p95Ms: number;
  p99Ms: number;
  maxMs: number;
}

/** app_analytics */
export interface AnalyticsData {
  days: number;
  /** epoch ms */
  since: number;
  workspace: string;
  totals: TokenTotals;
  daily: DailyRow[] | null;
  models: ModelRow[] | null;
  workspaces: WorkspaceRow[] | null;
  conversations: ConversationRow[] | null;
  hookLatency: HookLatency[] | null;
  /** decision -> count ("pass-through" for an empty decision) */
  policyDecisions: Record<string, number> | null;
  /** gate run status -> count */
  gateRuns: Record<string, number> | null;
}

// ---- gate history (gate.RunRecord) ------------------------------------------------

export type CircuitState = "closed" | "open" | "released";

export interface GateRun {
  id: number;
  conversation: string;
  workspace: string;
  attempt: number;
  /** pass | fail | skipped | error | released */
  status: string;
  error_hash?: string;
  summary?: string;
  report?: string;
  checks: GateCheck[] | null;
  files: string[] | null;
  duration_ms: number;
  /** ISO-8601 */
  created_at: string;
}

/** app_gate_history; without a conversation only `runs` (empty) is set. */
export interface GateHistoryData {
  runs: GateRun[] | null;
  conversation?: string;
  circuit?: CircuitState | string;
  attempt?: number;
}

// ---- LSP (app_lsp_status) ---------------------------------------------------------

export interface LSPConfigured {
  language: string;
  command: string[] | null;
  extensions: string[] | null;
  installed: boolean;
  path?: string;
  disabled?: boolean;
}

/** codeintel.ServerStatus (untagged) */
export interface LSPServer {
  Language: string;
  Root: string;
  Command: string;
  PID: number;
  /** starting | running | failed | stopped */
  State: string;
  /** ISO-8601 */
  StartedAt: string;
  /** ISO-8601 */
  LastUsed: string;
  OpenDocs: number;
  Diagnostics: number;
}

export interface LSPStatusData {
  enabled: boolean;
  /** Go duration string, e.g. "15m0s" */
  idleTTL: string;
  maxServers: number;
  configured: LSPConfigured[] | null;
  servers: LSPServer[] | null;
  workspaceEnabled?: boolean;
}

// ---- logs (app_logs_page) -----------------------------------------------------------

export type LogLevel = "debug" | "info" | "warn" | "error";

export interface LogEntry {
  /** ISO-8601 */
  time: string;
  /** DEBUG | INFO | WARN | ERROR */
  level: string;
  msg: string;
  attrs?: Record<string, unknown>;
  /** a line that is not JSON */
  raw?: string;
}

export interface LogsPageData {
  entries: LogEntry[] | null;
  nextCursor: string;
  path: string;
  /** the log rotated past the cursor; start again without one */
  expired?: boolean;
}

// ---- app_state {view:"dashboard"} ----------------------------------------------------

export interface DaemonStatus {
  pid: number;
  version: string;
  protocolVersion: number;
  /** epoch ms */
  startedAt: number;
  uptimeSec: number;
  dataDir: string;
  endpoint: string;
  rssBytes: number;
  heapBytes: number;
  goroutines: number;
  conversations: number;
  lspServers: number;
  /** method -> count */
  requests: Record<string, number> | null;
  /** epoch ms */
  lastActivity: number;
  jobs: number;
}

/** sandbox.Capabilities (untagged) */
export interface SandboxCaps {
  Platform: string;
  Mechanism: string;
  Available: boolean;
  Network: boolean;
  ReadDeny: boolean;
  WriteDeny: boolean;
  Nested: boolean;
  Detail: string;
}

export interface ProfileInfo {
  workspace: string;
  profile: string;
  available: string[] | null;
  /** session | config | default */
  source: string;
}

export interface StateCheckpoint {
  id: string;
  kind: string;
  label: string;
  turnIndex: number;
  filesChanged: number;
  blobs: number;
  /** epoch ms */
  createdAt: number;
  conversationId: string;
}

export interface StateConversation {
  id: string;
  turn: number;
  worktree: string;
  model: string;
  /** epoch ms */
  lastSeen: number;
}

export interface AppStateData {
  view: string;
  workspace: string;
  sandbox: SandboxCaps;
  daemon: DaemonStatus;
  profile?: ProfileInfo;
  checkpoints?: StateCheckpoint[] | null;
  conversation?: StateConversation;
  memory?: Record<string, number>;
  lsp?: LSPServer[] | null;
  bridge?: unknown[] | null;
  xray?: {
    usedPct: number;
    lastInputTokens: number;
    contextWindow: number;
    cacheHitRatio: number;
    steps: number;
    turns: number;
    compactions: number;
  };
}
