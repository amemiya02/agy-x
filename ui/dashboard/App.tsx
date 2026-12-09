// Dashboard shell: header with the workspace and a Refresh for the open
// tab, the tab bar with counts, and the open tab. The initial tab comes
// from the host's x_dashboard result (data.tab) the first time that result
// is seen; afterwards, and for the global entrypoint (no tool result), the
// persisted tab wins, so a remounted frame keeps the user's choice.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Skeleton, useBridge, useHostEvents, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { Button, Notice, Tabs, type TabDef } from "@shared/ui";
import { DashContext, hashKey, sumCounts, type DashContextValue } from "./lib";
import { AnalyticsTab } from "./tabs/Analytics";
import { GatesTab } from "./tabs/Gates";
import { MemoryTab } from "./tabs/Memory";
import { SystemTab } from "./tabs/System";
import { WorktreesTab } from "./tabs/Worktrees";
import type { AppStateData, DashboardData, DashboardTab } from "./types";

const TABS: DashboardTab[] = ["worktrees", "memory", "analytics", "gates", "system"];

const LABELS: Record<DashboardTab, string> = {
  worktrees: "Worktrees",
  memory: "Memory",
  analytics: "Analytics",
  gates: "Gates",
  system: "System",
};

function isTab(s: unknown): s is DashboardTab {
  return typeof s === "string" && (TABS as string[]).includes(s);
}

interface TabState {
  tab: DashboardTab;
  /** signature of the host result whose data.tab was applied */
  seen?: string;
}

export function App() {
  const bridge = useBridge();
  const ev = useHostEvents();
  const result = ev.result;
  const env = result?.envelope;
  const hostData = env?.card === "dashboard" ? (env.data as DashboardData | undefined) : undefined;
  const hostTab = isTab(hostData?.tab) ? hostData.tab : undefined;
  const sig = useMemo(() => (result && hostTab ? hashKey(`${JSON.stringify(result.envelope)}\n${result.text}`) : undefined), [result, hostTab]);

  const [tabState, setTabState, tabRestored] = usePersistent<TabState>(bridge, "tab", { tab: "worktrees" });
  // A host result not seen before selects its tab once.
  const pendingHostTab = tabRestored && hostTab !== undefined && sig !== undefined && tabState.seen !== sig;
  useEffect(() => {
    if (pendingHostTab && hostTab && sig) setTabState({ tab: hostTab, seen: sig });
  }, [pendingHostTab, hostTab, sig, setTabState]);
  const tab: DashboardTab = isTab(tabState.tab) ? tabState.tab : "worktrees";

  const appState = useTool<AppStateData>("app_state", { view: "dashboard" });
  const hostWs = env?.workspace;
  const ws = hostWs || appState.data?.workspace || "";
  const wsKnown = !!hostWs || appState.data !== undefined || appState.error !== undefined;
  const wsKey = hashKey(ws);

  const [counts, setCounts] = useState<Partial<Record<DashboardTab, number>>>({});
  const setCount = useCallback((t: DashboardTab, n: number | undefined) => {
    setCounts((c) => (c[t] === n ? c : { ...c, [t]: n }));
  }, []);

  const refreshFn = useRef<(() => Promise<unknown>) | null>(null);
  const registerRefresh = useCallback((fn: () => Promise<unknown>) => {
    refreshFn.current = fn;
    return () => {
      if (refreshFn.current === fn) refreshFn.current = null;
    };
  }, []);

  const ctx = useMemo<DashContextValue>(
    () => ({ ws, wsKey, appState, registerRefresh, setCount }),
    [ws, wsKey, appState, registerRefresh, setCount],
  );

  const hostCounts = hostData?.counts;
  const tabCount: Record<DashboardTab, number | undefined> = {
    worktrees: counts.worktrees ?? sumCounts(hostCounts?.worktrees),
    memory: counts.memory ?? sumCounts(hostCounts?.memory, ["staged"]) ?? sumCounts(appState.data?.memory, ["staged"]),
    analytics: undefined,
    gates: counts.gates,
    system: undefined,
  };
  const tabs: TabDef[] = TABS.map((id) => ({ id, label: LABELS[id], count: tabCount[id] }));
  const ready = tabRestored && !pendingHostTab && wsKnown;

  return (
    <DashContext.Provider value={ctx}>
      <div className="x-view dash" data-testid="view-dashboard">
        <header className="dash-head">
          <div className="x-grow">
            <h2>agy-x dashboard</h2>
            <div className="x-muted x-small x-ellipsis" title={ws || undefined}>
              {ws ? ws : wsKnown ? "No workspace for this conversation" : "Connecting…"}
            </div>
          </div>
          <Button
            kind="ghost"
            testId="action-refresh"
            title={`Reload ${LABELS[tab].toLowerCase()}`}
            onClick={() => (refreshFn.current ? refreshFn.current() : appState.reload())}
          >
            Refresh
          </Button>
        </header>
        {ev.cancelled ? <Notice tone="warn">The host cancelled the x_dashboard call; showing live data from the daemon.</Notice> : null}
        {result?.raw.isError ? <Notice tone="danger">{env?.error || result.text || "x_dashboard failed."}</Notice> : null}
        <Tabs tabs={tabs} value={tab} onChange={(id) => isTab(id) && setTabState((s) => ({ ...s, tab: id }))} />
        <div role="tabpanel" aria-label={LABELS[tab]} className="dash-panel">
          {ready ? <TabBody key={`${tab}:${wsKey}`} tab={tab} /> : <Skeleton lines={4} />}
        </div>
      </div>
    </DashContext.Provider>
  );
}

function TabBody({ tab }: { tab: DashboardTab }) {
  switch (tab) {
    case "worktrees":
      return <WorktreesTab />;
    case "memory":
      return <MemoryTab />;
    case "analytics":
      return <AnalyticsTab />;
    case "gates":
      return <GatesTab />;
    case "system":
      return <SystemTab />;
  }
}
