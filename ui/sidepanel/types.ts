// Payloads of the tools the sidepanel calls, typed against the recordings in
// tests/fixtures (x_context_xray, app_xray, app_transcript_page,
// app_checkpoints, app_diff_page, app_rewind, app_policy_audit, app_state,
// app_profile_set). Go nil slices arrive as null, so lists the daemon builds
// with `var out []T` are typed `T[] | null`.
import type { Checkpoint } from "@shared/types";

// ---- X-Ray report (internal/transcript.Report) ----------------------------

/** One composition category of the live window. pct is a percentage (0–100). */
export interface XRaySlice {
  category: string;
  /** Estimated unless measured. */
  tokens: number;
  bytes: number;
  steps: number;
  pct: number;
}

/** A response whose prompt prefix missed the cache. at is ISO-8601. */
export interface XRayCacheBust {
  step: number;
  turn: number;
  at: string;
  promptTokens: number;
  cacheReadTokens: number;
  prevPromptTokens: number;
  /** Shared prefix that had to be reprocessed. */
  lostTokens: number;
  /** compaction | model switch (a → b) | idle Nm (cache expired) | prefix changed */
  reason: string;
}

/** One step on the timeline. start is ISO-8601; offsets in milliseconds. */
export interface XRayWaterfallItem {
  step: number;
  turn: number;
  /** user | model | tool | system | compaction | error | other */
  kind: string;
  tool?: string;
  target?: string;
  status?: string;
  failed?: boolean;
  start: string;
  offsetMs: number;
  durationMs: number;
  tokens: number;
  promptTokens?: number;
}

export interface XRayOffender {
  step: number;
  turn: number;
  /** large_read | verbose_command | large_output | large_args | repeated_read | repeated_command */
  kind: string;
  tool?: string;
  target?: string;
  bytes: number;
  tokens: number;
  count?: number;
  note?: string;
}

export interface XRayRepeat {
  /** read | command */
  kind: string;
  target: string;
  count: number;
  /** Repeats with nothing changed in between. */
  redundant: number;
  steps: number[];
  /** Size of the redundant outputs. */
  bytes: number;
  /** Estimated tokens of the redundant outputs. */
  tokens: number;
}

/** Whole-conversation sums. Latencies are Go durations: nanoseconds. */
export interface XRayTotals {
  steps: number;
  responses: number;
  userInputs: number;
  toolCalls: number;
  toolOutputs: number;
  toolErrors: number;
  compactions: number;
  inputTokens: number;
  cacheReadTokens: number;
  outputTokens: number;
  contentBytes: number;
  thinkingBytes: number;
  argsBytes: number;
  toolOutputBytes: number;
  modelLatency: number;
  toolLatency: number;
  cacheBusts: number;
  cacheBustTokens: number;
  /** Estimated fixed prompt overhead: system prompt, rules, tool schemas. */
  baselineTokens: number;
}

/** One turn. startedAt/endedAt are ISO-8601 (Go zero time when unknown);
 * modelLatency/toolLatency are nanoseconds. */
export interface XRayTurn {
  index: number;
  userInput?: string;
  startedAt: string;
  endedAt: string;
  /** Uncached input, summed over responses and compactions. */
  inputTokens: number;
  cacheReadTokens: number;
  outputTokens: number;
  steps: number;
  toolCalls: number;
  modelLatency: number;
  toolLatency: number;
  firstStep: number;
  lastStep: number;
  toolErrors: number;
  compactions?: number;
}

/** The context X-Ray. Composition, offenders and repeats cover the live
 * window (from liveFrom on); cache busts, totals and turns the whole
 * conversation. usedPct is a percentage, cacheHitRatio a ratio. */
export interface XRayReport {
  conversationId: string;
  model?: string;
  steps: number;
  turns: number;
  /** Prompt of the latest response (input + cache reads) = current context size. */
  lastInputTokens: number;
  contextWindow: number;
  usedPct: number;
  /** cache_read / prompt over the last 10 responses. */
  cacheHitRatio: number;
  cacheBusts: XRayCacheBust[];
  composition: XRaySlice[];
  waterfall: XRayWaterfallItem[];
  offenders: XRayOffender[] | null;
  repeats: XRayRepeat[] | null;
  /** CHECKPOINT (host compaction) step indexes. */
  compactions: number[];
  suggestions: string[] | null;
  totals: XRayTotals;
  /** First step index of the live window. */
  liveFrom: number;
  recentTurns: XRayTurn[] | null;
}

/** app_xray data. x_context_xray carries the report itself as data. */
export interface AppXRayData {
  report: XRayReport;
  /** MCP schema probe note; empty when there is nothing to say. */
  note: string;
}

// ---- app_transcript_page ------------------------------------------------------

export interface TranscriptStep {
  step: number;
  turn: number;
  /** USER_INPUT | PLANNER_RESPONSE | GENERIC | SYSTEM_MESSAGE | CHECKPOINT | ERROR_MESSAGE */
  type: string;
  /** SYSTEM | MODEL | USER_EXPLICIT */
  source: string;
  /** DONE | ERROR | RUNNING | CANCELED */
  status: string;
  /** Epoch milliseconds. */
  createdAt: number;
  model?: string;
  inputTokens: number;
  cacheReadTokens: number;
  outputTokens: number;
  contentBytes: number;
  tool?: string;
  /** A path or command; for model responses a JSON array of the call targets. */
  target?: string;
  server?: string;
  exitCode?: number;
  error?: string;
  truncated?: boolean;
  summary?: string;
}

export interface TranscriptPage {
  conversationId: string;
  steps: TranscriptStep[] | null;
  total: number;
  nextCursor: string;
}

// ---- checkpoints, diff, rewind ---------------------------------------------------

/** app_checkpoints / app_state row; createdAt is epoch milliseconds. */
export interface CheckpointRow extends Checkpoint {
  /** Files saved outside the snapshot (deleted, pre-write or ignored). */
  blobs: number;
}

export interface CheckpointPage {
  items: CheckpointRow[] | null;
  nextCursor: string;
}

/** app_diff_page: a page of the unified diff's lines. total counts all lines. */
export interface DiffPage {
  lines: string[];
  total: number;
  nextCursor: string;
}

/** app_rewind (dry run or real). */
export interface RewindResult {
  target: string;
  /** Safety checkpoint taken before a real rewind (undo point). */
  safetyId?: string;
  restored: string[] | null;
  removed: string[] | null;
  /** "path (reason)" entries left unchanged for safety. */
  skipped?: string[];
  dryRun: boolean;
}

// ---- policy audit ----------------------------------------------------------------

export interface PolicyAuditRow {
  id: number;
  conversationId: string;
  workspace: string;
  tool: string;
  subject: string;
  /** allow | ask | force_ask | deny */
  decision: string;
  ruleId: string;
  reason: string;
  profile: string;
  sandboxMode: string;
  /** The command ran inside the OS sandbox. */
  wrapped: boolean;
  /** Epoch milliseconds. */
  createdAt: number;
}

export interface PolicyAuditPage {
  items: PolicyAuditRow[] | null;
  nextCursor: string;
}

// ---- profiles --------------------------------------------------------------------

/** protocol.ProfileResult. source: session (hot-switched) | config | default. */
export interface ProfileInfo {
  workspace: string;
  profile: string;
  available: string[];
  source: string;
}

/** config.Profile (json tags). */
export interface ProfileSettings {
  description: string;
  sandbox: string;
  network: boolean;
  approval: string;
  fail_mode: string;
  wrap_on_ask: boolean;
  gate: boolean;
}

export interface ProfileSetData {
  profile: ProfileInfo;
  settings: ProfileSettings;
}

// ---- app_state -------------------------------------------------------------------

/** sandbox.Capabilities: an untagged Go struct, so keys are field names. */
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

export interface DaemonStatus {
  version: string;
  protocolVersion: number;
  pid: number;
  startedAt: number;
  uptimeSec: number;
  dataDir: string;
  endpoint: string;
  rssBytes: number;
  heapBytes: number;
  goroutines: number;
  conversations: number;
  lspServers: number;
  requests: Record<string, number>;
  lastActivity: number;
  jobs: number;
}

export interface StateConversation {
  id: string;
  turn: number;
  worktree: string;
  model: string;
  /** Epoch milliseconds. */
  lastSeen: number;
}

/** The X-Ray headline app_state carries when the ledger is warm. */
export interface StateXRay {
  usedPct: number;
  lastInputTokens: number;
  contextWindow: number;
  cacheHitRatio: number;
  steps: number;
  turns: number;
  compactions: number;
}

export interface AppState {
  view: string;
  workspace: string;
  sandbox: SandboxCaps;
  daemon: DaemonStatus;
  /** Present when the call has a workspace. */
  profile?: ProfileInfo;
  checkpoints?: CheckpointRow[] | null;
  /** Present when a conversation is active for the workspace. */
  conversation?: StateConversation;
  xray?: StateXRay;
  /** Rule bridge sources of the conversation. */
  bridge?: unknown[] | null;
  memory?: Record<string, number>;
  lsp?: unknown[] | null;
}
