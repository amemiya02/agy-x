import { useCallback, useEffect, useRef, useState } from "react";
import type { Bridge } from "@shared/bridge";
import { usePersistent } from "@shared/persist";
import { jsonBytes } from "./edits";
import type { ConfigValidateData } from "./types";

/** app_ui_state rejects values over 64 KiB; stay below with headroom. */
export const PERSIST_LIMIT = 60 * 1024;

/** useBoundedPersistent is usePersistent for values that may outgrow
 * app_ui_state's 64 KiB cap (drafts of a large file): an oversized value
 * stays in memory, the stored copy is reset to initial, and over reports it
 * so the view can say the draft will not survive a reopen. */
export function useBoundedPersistent<T>(
  bridge: Bridge,
  key: string,
  initial: T,
  debounceMs = 0,
): [value: T, set: (next: T | ((prev: T) => T)) => void, restored: boolean, over: boolean] {
  const [stored, setStored, restored] = usePersistent<T>(bridge, key, initial, { debounceMs });
  const [local, setLocal] = useState<T>(initial);
  const [over, setOver] = useState(false);
  const touched = useRef(false);
  const current = useRef(local);
  current.current = local;
  const empty = useRef(initial);

  useEffect(() => {
    if (!restored || touched.current) return;
    current.current = stored;
    setLocal(stored);
  }, [restored, stored]);

  const set = useCallback(
    (next: T | ((prev: T) => T)) => {
      touched.current = true;
      const v = typeof next === "function" ? (next as (p: T) => T)(current.current) : next;
      current.current = v;
      setLocal(v);
      const tooBig = jsonBytes(v) > PERSIST_LIMIT;
      setOver(tooBig);
      setStored(tooBig ? empty.current : v);
    },
    [setStored],
  );
  return [local, set, restored, over];
}

export type ValidationStatus = "idle" | "pending" | "running" | "done" | "error";

export interface ValidationState {
  key: string;
  status: ValidationStatus;
  data?: ConfigValidateData;
  error?: string;
}

export interface ValidationInput {
  /** Identifies what is validated; a result for another key is stale. */
  key: string;
  args: Record<string, unknown>;
  /** Validate automatically (debounced) when key changes. */
  auto: boolean;
}

export const VALIDATE_DEBOUNCE_MS = 350;

/** useValidation runs app_config_validate for input, debounced on change
 * and on demand (run). Results for an input that changed meanwhile are
 * dropped; run() for an input already in flight joins that call. */
export function useValidation(bridge: Bridge, input: ValidationInput): ValidationState & { run: () => Promise<ValidationState> } {
  const [st, setSt] = useState<ValidationState>({ key: "", status: "idle" });
  const latest = useRef(input);
  latest.current = input;
  const inflight = useRef<{ key: string; p: Promise<ValidationState> } | null>(null);

  const run = useCallback((): Promise<ValidationState> => {
    const cur = latest.current;
    if (inflight.current?.key === cur.key) return inflight.current.p;
    setSt({ key: cur.key, status: "running" });
    const p = bridge.call<ConfigValidateData>("app_config_validate", cur.args).then((r): ValidationState => {
      const out: ValidationState =
        r.ok && r.data && typeof r.data.valid === "boolean"
          ? { key: cur.key, status: "done", data: r.data }
          : { key: cur.key, status: "error", error: r.error || r.text || "Validation failed." };
      if (latest.current.key === cur.key) setSt(out);
      if (inflight.current?.key === cur.key) inflight.current = null;
      return out;
    });
    inflight.current = { key: cur.key, p };
    return p;
  }, [bridge]);

  useEffect(() => {
    if (!input.auto) return;
    const t = setTimeout(() => void run(), VALIDATE_DEBOUNCE_MS);
    return () => clearTimeout(t);
  }, [input.key, input.auto, run]);

  const cur: ValidationState = st.key === input.key ? st : { key: input.key, status: input.auto ? "pending" : "idle" };
  return { ...cur, run };
}
