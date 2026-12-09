import { useState } from "react";
import { Skeleton, type ToolState } from "@shared/boot";
import type { Bridge } from "@shared/bridge";
import { Badge, Button, Empty, ErrorBox, KV, Mono, Notice, Section, Toolbar } from "@shared/ui";
import type { AppState, ProfileSetData, ProfileSettings } from "../types";

const SOURCE_LABELS: Record<string, string> = {
  session: "hot-switched for this session",
  config: "from the workspace configuration",
  default: "built-in default",
};

function SettingsKV({ s }: { s: ProfileSettings }) {
  return (
    <KV
      items={[
        ["Description", s.description || undefined],
        ["Sandbox", s.sandbox],
        ["Network", s.network ? "allowed" : "blocked"],
        ["Approval", s.approval],
        ["On failure", s.fail_mode],
        ["Sandbox after approval", s.wrap_on_ask ? "kept" : "dropped"],
        ["Stop gate", s.gate ? "on" : "off"],
      ]}
    />
  );
}

export function ProfileTab({ bridge, state }: { bridge: Bridge; state: ToolState<AppState> }) {
  const [switching, setSwitching] = useState<string>();
  const [outcome, setOutcome] = useState<{ ok: boolean; name: string; text: string; settings?: ProfileSettings }>();

  const st = state.data;
  const info = st?.profile;

  const switchTo = async (name: string) => {
    setSwitching(name);
    setOutcome(undefined);
    const r = await bridge.call<ProfileSetData>("app_profile_set", { profile: name });
    setOutcome(r.ok ? { ok: true, name, text: r.text, settings: r.data?.settings } : { ok: false, name, text: r.error || r.text || `Could not switch to ${name}.` });
    setSwitching(undefined);
    await state.reload();
  };

  return (
    <div className="x-col">
      <Toolbar>
        <span className="x-grow x-muted x-small">The profile sets the sandbox, network and approval policy for every tool call in this workspace.</span>
        <Button testId="action-refresh-profile" onClick={state.reload}>
          Refresh
        </Button>
      </Toolbar>
      <ErrorBox error={state.error} onRetry={state.reload} />
      {!st ? (
        state.error ? null : <Skeleton lines={4} />
      ) : !info ? (
        <Empty testId="profile">No workspace is open, and profiles apply per workspace.</Empty>
      ) : (
        <>
          <Section title="Active profile">
            <KV
              items={[
                [
                  "Profile",
                  <span key="p" className="x-row">
                    <Badge tone="ok">{info.profile}</Badge>
                    <span className="x-muted x-small">{SOURCE_LABELS[info.source] ?? info.source}</span>
                  </span>,
                ],
                ["Workspace", info.workspace ? <Mono key="ws">{info.workspace}</Mono> : undefined],
              ]}
            />
          </Section>

          {outcome ? (
            outcome.ok ? (
              <div data-testid="profile-result">
                <Notice tone="ok">
                  <pre className="sp-msg">{outcome.text || `Switched to profile ${outcome.name}.`}</pre>
                </Notice>
                {outcome.settings ? (
                  <Section title={`Settings of ${outcome.name}`}>
                    <SettingsKV s={outcome.settings} />
                  </Section>
                ) : null}
              </div>
            ) : (
              <ErrorBox error={outcome.text} onRetry={() => switchTo(outcome.name)} />
            )
          ) : null}

          <Section title="Switch profile">
            {info.available.length === 0 ? (
              <Empty testId="profiles">The workspace configuration defines no profiles.</Empty>
            ) : (
              <ul className="sp-profiles" data-testid="list-profiles">
                {info.available.map((name) => {
                  const active = name === info.profile;
                  return (
                    <li key={name} className={active ? "sp-profile sp-profile-on" : "sp-profile"}>
                      <Mono>{name}</Mono>
                      <Button
                        kind={active ? "ghost" : "default"}
                        testId={`action-profile-${name}`}
                        disabled={active || switching !== undefined}
                        title={active ? `${name} is the active profile` : `Switch this workspace to the ${name} profile`}
                        onClick={() => switchTo(name)}
                      >
                        {active ? "Active" : `Use ${name}`}
                      </Button>
                    </li>
                  );
                })}
              </ul>
            )}
          </Section>

          {st.sandbox ? (
            <Section title="OS sandbox">
              <KV
                items={[
                  [
                    "Status",
                    <span key="s" className="x-row">
                      <Badge tone={st.sandbox.Available ? "ok" : "warn"}>{st.sandbox.Available ? "available" : "unavailable"}</Badge>
                      <span className="x-muted x-small">
                        {st.sandbox.Mechanism || "none"} on {st.sandbox.Platform}
                      </span>
                    </span>,
                  ],
                  ["Isolates network", st.sandbox.Network ? "yes" : "no"],
                  ["Hides denied reads", st.sandbox.ReadDeny ? "yes" : "no"],
                  ["Read-only paths in writable roots", st.sandbox.WriteDeny ? "enforced" : "not enforced"],
                  ["Nested", st.sandbox.Nested ? "inside a host sandbox" : undefined],
                  ["Detail", st.sandbox.Detail || undefined],
                ]}
              />
              {!st.sandbox.Available ? (
                <Notice tone="warn">Profiles that require the OS sandbox (such as strict or ci) cannot wrap commands on this machine.</Notice>
              ) : null}
            </Section>
          ) : null}
        </>
      )}
    </div>
  );
}
