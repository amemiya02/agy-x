// The X-Ray report the Context tab shows. It comes from the host's
// x_context_xray result when the view was opened by that tool; otherwise
// (aux pane, cancelled call, or a result whose data the server dropped)
// from app_xray for the conversation app_state names.
import { useCallback, useEffect, useRef, useState } from "react";
import type { Bridge, HostEvents } from "@shared/bridge";
import type { ToolState } from "@shared/boot";
import type { AppState, AppXRayData, XRayReport } from "./types";
import { isReport } from "./util";

/** How long to wait for the host's tool result after its tool input. */
const HOST_RESULT_WAIT_MS = 5000;

export interface XRayState {
  report?: XRayReport;
  /** app_xray's MCP probe note. */
  note?: string;
  source?: "host" | "app";
  /** Epoch ms when the shown report arrived. */
  at?: number;
  loading: boolean;
  error?: string;
  /** app_state answered and names no active conversation. */
  noConversation: boolean;
  /** Fetches the report again (re-reads app_state when no conversation is known). */
  refresh: () => Promise<unknown>;
}

export function useXRay(bridge: Bridge, ev: HostEvents, state: ToolState<AppState>): XRayState {
  const [st, setSt] = useState<{ report?: XRayReport; note?: string; source?: "host" | "app"; at?: number; loading: boolean; error?: string }>({
    loading: false,
  });
  const seq = useRef(0);
  const started = useRef(false);
  const [waitExpired, setWaitExpired] = useState(false);

  const fetchXRay = useCallback(
    async (convId: string | undefined) => {
      const n = ++seq.current;
      setSt((s) => ({ ...s, loading: true, error: undefined }));
      const r = await bridge.call<AppXRayData>("app_xray", convId ? { conversation_id: convId } : {});
      if (n !== seq.current) return r;
      if (r.ok && r.data && isReport(r.data.report)) {
        setSt({ report: r.data.report, note: r.data.note || undefined, source: "app", at: Date.now(), loading: false });
      } else {
        setSt((s) => ({ ...s, loading: false, error: r.ok ? "app_xray returned no report." : r.error || "app_xray failed." }));
      }
      return r;
    },
    [bridge],
  );

  // A host tool result with a report wins over any app_xray call in flight.
  const result = ev.result;
  useEffect(() => {
    if (!result || !isReport(result.envelope.data)) return;
    seq.current++;
    setSt({ report: result.envelope.data, source: "host", at: Date.now(), loading: false });
  }, [result]);

  const hostHasReport = !!result && isReport(result.envelope.data);
  const awaitingHost = !!ev.input && !result && !ev.cancelled;
  useEffect(() => {
    if (!awaitingHost) return;
    const t = setTimeout(() => setWaitExpired(true), HOST_RESULT_WAIT_MS);
    return () => clearTimeout(t);
  }, [awaitingHost]);

  const stateSettled = state.data !== undefined || state.error !== undefined;
  const stateConv = state.data?.conversation?.id;
  const noConversation = state.data !== undefined && !stateConv;

  // Fallback: once app_state answered, load the report for its conversation.
  useEffect(() => {
    if (started.current || hostHasReport || (awaitingHost && !waitExpired) || !stateSettled) return;
    if (noConversation) return;
    started.current = true;
    void fetchXRay(stateConv);
  }, [hostHasReport, awaitingHost, waitExpired, stateSettled, noConversation, stateConv, fetchXRay]);

  const reportConv = st.report?.conversationId;
  const reloadState = state.reload;
  const refresh = useCallback(async () => {
    const id = reportConv || stateConv;
    if (id) return fetchXRay(id);
    const s = await reloadState();
    const fresh = s.ok ? s.data?.conversation?.id : undefined;
    if (fresh) {
      started.current = true;
      return fetchXRay(fresh);
    }
    if (!s.ok) return fetchXRay(undefined);
    return s;
  }, [reportConv, stateConv, fetchXRay, reloadState]);

  return {
    ...st,
    loading: st.loading || (!st.report && !st.error && !noConversation && (awaitingHost || !stateSettled)),
    noConversation: noConversation && !st.report,
    refresh,
  };
}
