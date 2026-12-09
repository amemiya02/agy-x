// Context X-Ray side panel: what fills this conversation's context window,
// its transcript steps, workspace checkpoints (diff + rewind), recent policy
// decisions and the workspace profile.
import { useEffect, useState, type ReactNode } from "react";
import { Skeleton, useBridge, useHostEvents, useTool } from "@shared/boot";
import { usePersistent } from "@shared/persist";
import { Mono, Tabs, type TabDef } from "@shared/ui";
import { shortId } from "@shared/format";
import type { AppState } from "./types";
import { useXRay } from "./useXRay";
import { ContextTab } from "./tabs/ContextTab";
import { StepsTab } from "./tabs/StepsTab";
import { CheckpointsTab } from "./tabs/CheckpointsTab";
import { PolicyTab } from "./tabs/PolicyTab";
import { ProfileTab } from "./tabs/ProfileTab";

const TAB_IDS = ["context", "steps", "checkpoints", "policy", "profile"] as const;
type TabId = (typeof TAB_IDS)[number];
const TAB_LABELS: Record<TabId, string> = {
  context: "Context",
  steps: "Steps",
  checkpoints: "Checkpoints",
  policy: "Policy",
  profile: "Profile",
};

function isTabId(x: unknown): x is TabId {
  return typeof x === "string" && (TAB_IDS as readonly string[]).includes(x);
}

function baseName(p: string): string {
  const parts = p.split(/[\\/]+/).filter(Boolean);
  return parts[parts.length - 1] ?? p;
}

export function App() {
  const bridge = useBridge();
  const ev = useHostEvents();
  const state = useTool<AppState>("app_state", { view: "sidepanel" });
  const xray = useXRay(bridge, ev, state);
  const [rawTab, setTab, tabRestored] = usePersistent<string>(bridge, "tab", "context");
  const tab: TabId = isTabId(rawTab) ? rawTab : "context";

  // Tabs stay mounted once opened (hidden when inactive) so switching back
  // keeps their data and paging without another round of calls.
  const [opened, setOpened] = useState<ReadonlySet<TabId>>(() => new Set());
  useEffect(() => {
    if (!tabRestored) return;
    setOpened((s) => (s.has(tab) ? s : new Set([...s, tab])));
  }, [tab, tabRestored]);

  const stateSettled = state.data !== undefined || state.error !== undefined;
  const hostWorkspace = ev.result?.envelope.workspace;
  const workspace = state.data?.workspace ?? hostWorkspace ?? "";
  const workspaceKnown = stateSettled || hostWorkspace !== undefined;
  const convId = xray.report?.conversationId || state.data?.conversation?.id || "";
  const convKnown = convId !== "" || stateSettled;
  const model = xray.report?.model || state.data?.conversation?.model;

  const tabs: TabDef[] = TAB_IDS.map((id) => ({
    id,
    label: TAB_LABELS[id],
    count: id === "steps" && xray.report ? xray.report.steps : undefined,
  }));

  const panel = (id: TabId): ReactNode => {
    switch (id) {
      case "context":
        return <ContextTab xray={xray} workspace={workspace} />;
      case "steps":
        return <StepsTab bridge={bridge} convId={convId} convKnown={convKnown} workspace={workspace} stateError={state.error} onRetryState={state.reload} />;
      case "checkpoints":
        return <CheckpointsTab bridge={bridge} workspace={workspace} workspaceKnown={workspaceKnown} />;
      case "policy":
        return <PolicyTab bridge={bridge} workspace={workspace} workspaceKnown={workspaceKnown} convId={convId} />;
      case "profile":
        return <ProfileTab bridge={bridge} state={state} />;
    }
  };

  return (
    <div className="x-view sp-view" data-testid="view-sidepanel">
      <header className="sp-head">
        <h2>Context X-Ray</h2>
        <span className="x-muted x-small sp-head-meta">
          {workspace ? <span title={workspace}>{baseName(workspace)}</span> : null}
          {convId ? (
            <span>
              conversation <Mono title={convId}>{shortId(convId, 12)}</Mono>
            </span>
          ) : null}
          {model ? <span>{model}</span> : null}
        </span>
      </header>
      <Tabs tabs={tabs} value={tab} onChange={(id) => setTab(id)} />
      {!tabRestored ? (
        <Skeleton lines={4} />
      ) : (
        TAB_IDS.filter((id) => id === tab || opened.has(id)).map((id) => (
          <div key={id} role="tabpanel" aria-label={TAB_LABELS[id]} hidden={id !== tab}>
            {panel(id)}
          </div>
        ))
      )}
    </div>
  );
}
