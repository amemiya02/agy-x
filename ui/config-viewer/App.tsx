// agy-x policy editor (ui://agy-x/config-viewer). Opened by x_config_view
// (or its .toml file entrypoint): the host's tool result names the file,
// its layer and trust state; app_config_read then loads the editable
// content and hash. Without a host result the default target is read.
import { useEffect, useState } from "react";
import { Skeleton, useHostEvents, useTool } from "@shared/boot";
import type { HostEvents } from "@shared/bridge";
import { ErrorBox, Notice } from "@shared/ui";
import { Editor } from "./Editor";
import type { ConfigState } from "./types";

type ReadArgs = { path?: string; uri?: string; workspace?: string };

interface HostConfig {
  /** The configState x_config_view returned (absent above 1 MiB). */
  state?: ConfigState;
  /** The file x_config_view named, also when its data was dropped. */
  path?: string;
  text?: string;
  error?: string;
  /** The workspace x_config_view resolved; app calls pass it on so they
   * address the same workspace's config targets. */
  workspace?: string;
}

function isConfigState(d: unknown): d is ConfigState {
  if (!d || typeof d !== "object") return false;
  const x = d as Record<string, unknown>;
  return typeof x.path === "string" && typeof x.content === "string" && typeof x.hash === "string" && typeof x.exists === "boolean" && !!x.config && typeof x.config === "object";
}

function hostConfig(ev: HostEvents): HostConfig {
  const r = ev.result;
  if (!r) return {};
  if (r.raw.isError) return { error: r.text || r.envelope.error || "x_config_view failed." };
  const workspace = r.envelope.workspace || undefined;
  const data = r.envelope.data;
  if (isConfigState(data)) return { state: data, path: data.path, text: r.text, workspace };
  // structuredContent.data is dropped above 1 MiB; the text still names the file.
  const m = r.text.match(/^Opened the agy-x policy editor for (.+?) \((?:workspace|global) config/);
  return { path: m?.[1], text: r.text, workspace };
}

function inputArgs(input: Record<string, unknown> | undefined): ReadArgs | undefined {
  if (typeof input?.path === "string" && input.path) return { path: input.path };
  if (typeof input?.uri === "string" && input.uri) return { uri: input.uri };
  return undefined;
}

export function App() {
  const ev = useHostEvents();
  const host = hostConfig(ev);
  const fromInput = inputArgs(ev.input);
  const withWs = (a: ReadArgs): ReadArgs => (host.workspace ? { ...a, workspace: host.workspace } : a);
  const [args, setArgs] = useState<ReadArgs>(() => withWs(host.path ? { path: host.path } : (fromInput ?? {})));
  const read = useTool<ConfigState>("app_config_read", args);
  const [latest, setLatest] = useState<ConfigState>();

  useEffect(() => {
    if (read.data) setLatest(read.data);
  }, [read.data]);

  // Follow the host: once it names a file, edit that one (unless the
  // default read already resolved to it).
  const wantPath = host.path;
  const ws = host.workspace;
  const inputKey = fromInput ? JSON.stringify(fromInput) : "";
  const loadedPath = read.data?.path;
  useEffect(() => {
    if (wantPath) {
      if (loadedPath === wantPath) return;
      const next: ReadArgs = ws ? { path: wantPath, workspace: ws } : { path: wantPath };
      setArgs((a) => (JSON.stringify(a) === JSON.stringify(next) ? a : next));
      return;
    }
    if (inputKey) setArgs((a) => (a.path || a.uri ? a : (JSON.parse(inputKey) as ReadArgs)));
  }, [wantPath, ws, inputKey, loadedPath]);

  // The host's state stands in until the read of the same file returns.
  const state = host.state && latest?.path !== host.state.path ? host.state : (latest ?? host.state);
  const loaded = !!latest && !!state && latest.path === state.path;
  const hostText = host.state && state && host.state.path === state.path ? host.text : undefined;

  return (
    <div className="x-view cv-view" data-testid="view-config-viewer">
      {ev.cancelled ? <Notice tone="warn">The x_config_view call was cancelled; showing the default config file.</Notice> : null}
      {host.error ? <Notice tone="danger">The policy editor could not open the requested file: {host.error} Showing the default config file instead.</Notice> : null}
      {state ? (
        <>
          {read.error ? <ErrorBox error={`Could not read ${state.path}: ${read.error}`} onRetry={read.reload} /> : null}
          <Editor
            key={state.path}
            state={state}
            loaded={loaded}
            reload={read.reload}
            onSaved={(s) => {
              setLatest(s);
              void read.reload();
            }}
            hostText={hostText}
            workspace={host.workspace}
          />
        </>
      ) : read.error ? (
        <>
          <header className="cv-head">
            <h2 className="cv-path">agy-x policy editor</h2>
          </header>
          <ErrorBox error={`Could not read the config file: ${read.error}`} onRetry={read.reload} />
        </>
      ) : (
        <div aria-busy="true">
          <header className="cv-head">
            <div className="cv-title x-grow">
              <h2 className="cv-path">agy-x.toml</h2>
              <span className="x-muted x-small">Loading the policy file…</span>
            </div>
          </header>
          <Skeleton lines={5} />
        </div>
      )}
    </div>
  );
}
