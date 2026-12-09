// Payloads of the model tools whose results render as the inline card
// (structuredContent.data, by structuredContent.card). Recorded in
// tests/fixtures/x_*.json.
import type { Decision } from "@shared/types";

export interface PatchFile {
  path: string;
  op: string; // add | update | delete | rename
  added: number;
  removed: number;
  from?: string;
}

/** card "patch": x_patch_apply and x_semantic_rename. A rename that
 * proposes no edits sends {files: 0}. */
export interface PatchCard {
  dryRun?: boolean;
  files?: PatchFile[] | number;
  added?: number;
  removed?: number;
  checkpointId?: string;
  diff?: string;
  warnings?: string[];
  diagnostics?: unknown;
}

export interface CheckpointRow {
  id: string;
  kind: string;
  label: string;
  conversationId: string;
  turnIndex: number;
  filesChanged: number;
  createdAt: number; // epoch ms
  blobs: number;
}

/** card "checkpoints": x_checkpoint_list ({items}) and x_checkpoint_create
 * ({created, items}). */
export interface CheckpointsCard {
  items?: CheckpointRow[];
  created?: CheckpointRow;
}

/** card "rewind": x_rewind and app_rewind. */
export interface RewindCard {
  target: string;
  safetyId?: string;
  restored: string[] | null;
  removed: string[] | null;
  skipped?: string[];
  dryRun: boolean;
}

export interface GateCheck {
  name: string;
  command: string;
  files?: string[];
  exit_code: number;
  duration: number; // nanoseconds
  status: "pass" | "fail" | "skipped" | "error" | "timeout" | string;
  reason?: string;
  output?: string;
}

/** card "gate": x_gate_run. */
export interface GateCard {
  status: string;
  checks: GateCheck[] | null;
  files: string[] | null;
  error_hash?: string;
  report?: string;
  duration: number; // nanoseconds
}

export interface PolicyTrace {
  Stage: string;
  Decision: string;
  RuleID: string;
  Note: string;
}

/** card "policy": x_policy_explain (policy.Result, untagged). */
export interface PolicyCard {
  Decision: Decision | string;
  RuleID: string;
  Reason: string;
  Profile: string;
  SandboxMode: string;
  Network: boolean;
  Wrap: boolean;
  Unsandboxed: boolean;
  CommandHash?: string;
  Subject?: {
    Tool: string;
    Class: string;
    Command?: string;
    Cwd?: string;
    Paths?: string[] | null;
    WritePaths?: string[] | null;
    Bypass?: boolean;
  };
  Trace?: PolicyTrace[] | null;
}

/** card "worktree-merge": x_worktree_merge. */
export interface MergeCard {
  name: string;
  result?: {
    Merged: boolean;
    Commit: string;
    CheckpointID: string;
    Conflicts: string[] | null;
    Summary: string;
  };
  preflight?: {
    Clean: boolean;
    Commits: number;
    Conflicts: string[] | null;
    MergeBase: string;
    Target: string;
    TargetOID: string;
  };
}

/** card "btw": x_btw. */
export interface BtwCard {
  question: string;
  sections: Array<{ title: string; lines: string[] | null }> | null;
}

export interface DiffPage {
  lines: string[] | null;
  nextCursor?: string;
  total?: number;
}
