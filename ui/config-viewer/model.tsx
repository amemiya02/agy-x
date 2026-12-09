// The editor model the visual sections read and write through: the loaded
// effective config, what the file defines, the pending edits and the
// current validation issues.
import { createContext, useContext } from "react";
import type { EditContext, Proposed, ValueKind } from "./edits";
import type { ConfigEdit, ConfigIssue, EditValue } from "./types";

export interface Model {
  ctx: EditContext;
  edits: ConfigEdit[];
  /** Visual editing is paused (raw text mode or a pending save). */
  locked: boolean;
  /** Issues of the content the editor currently proposes; null while a
   * validation is outstanding. */
  issues: ConfigIssue[] | null;
  proposed(path: readonly string[]): Proposed;
  set(path: string[], value: EditValue, kind?: ValueKind): void;
  reset(path: string[]): void;
  stage(e: ConfigEdit): void;
  /** undo removes the pending edit with this editKey. */
  undo(key: string): void;
  profileNames: string[];
}

export const ModelContext = createContext<Model | null>(null);

export function useModel(): Model {
  const m = useContext(ModelContext);
  if (!m) throw new Error("useModel outside the config editor");
  return m;
}

/** issuesAt returns the issues addressed to dotted or below it. */
export function issuesAt(issues: ConfigIssue[] | null, dotted: string): ConfigIssue[] {
  if (!issues) return [];
  return issues.filter((i) => i.path === dotted || i.path.startsWith(`${dotted}.`) || i.path.startsWith(`${dotted}[`));
}

/** profileOrder mirrors config.ProfileNames: built-ins first, then the rest
 * sorted. */
export function profileOrder(names: string[]): string[] {
  const builtin = ["readonly", "dev", "strict", "ci"];
  return [...builtin.filter((n) => names.includes(n)), ...names.filter((n) => !builtin.includes(n)).sort()];
}
