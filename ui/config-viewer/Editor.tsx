// The editor for one config file: pending edits (persisted per file),
// debounced validation, the visual / raw / diff tabs and the guarded save.
import { useCallback, useMemo, useState, type ReactNode } from "react";
import { Skeleton, useBridge } from "@shared/boot";
import { TYPING_DEBOUNCE_MS, usePersistent } from "@shared/persist";
import { Badge, Button, ConfirmButton, DiffView, ErrorBox, Notice, Tabs, type TabDef } from "@shared/ui";
import { plural } from "@shared/format";
import type { CallResult } from "@shared/types";
import { unifiedDiff } from "./diff";
import { editKey, fileFacts, proposedAt, sanitizeEdits, stageEdit, stateKey, type EditContext } from "./edits";
import { useBoundedPersistent, useValidation, type ValidationInput } from "./hooks";
import { ModelContext, profileOrder, type Model } from "./model";
import { PendingEdits, Validation, verdictOf } from "./Review";
import { GateSection } from "./sections/Gate";
import { MemorySection } from "./sections/Memory";
import { ProfileSection } from "./sections/Profile";
import { RulesSection } from "./sections/Rules";
import { SandboxSection } from "./sections/Sandbox";
import { WorktreeSection } from "./sections/Worktree";
import type { ConfigEdit, ConfigState, Draft, RawDraft } from "./types";

const TAB_IDS = ["visual", "raw", "diff"] as const;
type TabId = (typeof TAB_IDS)[number];
const SECTIONS = [
  { id: "profile", label: "Profile" },
  { id: "sandbox", label: "Sandbox" },
  { id: "rules", label: "Rules" },
  { id: "gate", label: "Gate" },
  { id: "worktree", label: "Worktree" },
  { id: "memory", label: "Memory" },
] as const;
type SectionId = (typeof SECTIONS)[number]["id"];

const basename = (p: string) => p.split(/[\\/]/).pop() || p;

/** isConflict recognises app_config_write's conflict refusals: the
 * structured {conflict: true} the server sends when the file changed on
 * disk, and the plain-text refusal to edit a file that appeared since it
 * was read without a base_hash (that one carries no data). */
const isConflict = (data: WriteRefusal | undefined, msg: string) =>
  data?.conflict === true || /changed on disk|base_hash is required/i.test(msg);

/** WriteRefusal is the data of a refused app_config_write. */
interface WriteRefusal {
  conflict?: boolean;
  issues?: unknown[];
}

/** withCode renders `backticked` spans of server text as code. */
export function withCode(text: string): ReactNode {
  return text.split("`").map((part, i) =>
    i % 2 ? (
      <code key={i} className="x-mono">
        {part}
      </code>
    ) : (
      part
    ),
  );
}

/** trustReason extracts x_config_view's explanation of an untrusted file. */
function trustReason(hostText: string | undefined): string {
  const m = hostText?.match(/not trusted: (.*?), \d+ issue\(s\)\)\.?\s*$/);
  return m ? m[1] : "its settings are ignored until you save it from this editor or run `agy-x ctl trust`";
}

interface Saved {
  count: number;
  trusted: boolean;
  layer: string;
  path: string;
}

export interface EditorProps {
  state: ConfigState;
  /** A read of this file finished (the hash is the one on disk). */
  loaded: boolean;
  reload: () => Promise<CallResult<ConfigState>>;
  onSaved: (s: ConfigState) => void;
  /** x_config_view's text, when the host opened this file. */
  hostText?: string;
  /** Workspace to address (from the host's envelope); omitted when unknown. */
  workspace?: string;
}

export function Editor({ state, loaded, reload, onSaved, hostText, workspace }: EditorProps) {
  const bridge = useBridge();
  const sk = stateKey(state.path);
  const [tabRaw, setTab] = usePersistent<string>(bridge, "tab", "visual");
  const [sectionRaw, setSection] = usePersistent<string>(bridge, "section", "profile");
  const tab: TabId = (TAB_IDS as readonly string[]).includes(tabRaw) ? (tabRaw as TabId) : "visual";
  const section: SectionId = SECTIONS.some((s) => s.id === sectionRaw) ? (sectionRaw as SectionId) : "profile";
  const [draftValue, setDraft, , draftOver] = useBoundedPersistent<Draft | null>(bridge, `draft:${sk}`, null);
  const [rawValue, setRawValue, , rawOver] = useBoundedPersistent<RawDraft | null>(bridge, `raw:${sk}`, null, TYPING_DEBOUNCE_MS);

  const draft = draftValue && draftValue.path === state.path ? draftValue : null;
  const edits = useMemo(() => sanitizeEdits(draft?.edits), [draft]);
  const raw = rawValue && rawValue.path === state.path && typeof rawValue.text === "string" ? rawValue : null;
  const rawMode = raw !== null;

  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState<Saved>();
  const [conflict, setConflict] = useState<string>();
  const [saveError, setSaveError] = useState<string>();
  const [reloadError, setReloadError] = useState<string>();

  const ctx: EditContext = useMemo(() => ({ base: state.config, file: fileFacts(state.content) }), [state.config, state.content]);
  const locked = rawMode || saving;

  const setEdits = useCallback(
    (fn: (cur: ConfigEdit[]) => ConfigEdit[]) => {
      setDraft((prev) => {
        const mine = prev && prev.path === state.path ? prev : null;
        const cur = sanitizeEdits(mine?.edits);
        const next = fn(cur);
        if (!next.length) return null;
        return { path: state.path, baseHash: mine && cur.length ? mine.baseHash : state.hash, edits: next };
      });
      setSaved(undefined);
    },
    [setDraft, state.path, state.hash],
  );

  // ---- validation ----------------------------------------------------------
  const target: Record<string, unknown> = workspace ? { path: state.path, workspace } : { path: state.path };
  const vInput: ValidationInput = rawMode
    ? { key: `raw:${raw.text}`, args: { ...target, content: raw.text }, auto: true }
    : { key: `edits:${JSON.stringify(edits)}@${state.hash}`, args: { ...target, edits }, auto: edits.length > 0 };
  const v = useValidation(bridge, vInput);
  const validated = v.status === "done" ? v.data : undefined;
  const showsCurrent = !rawMode && edits.length === 0;
  const verdict = verdictOf(v, showsCurrent);
  const issues = validated ? (validated.issues ?? []) : showsCurrent && v.status !== "error" && v.status !== "running" ? (state.issues ?? []) : null;
  const proposed: string | undefined = rawMode ? raw.text : edits.length ? validated?.content : state.content;
  /** Why there is no proposed content: the edits could not be applied. */
  const proposedError = !rawMode && edits.length > 0 && v.status === "error" ? v.error : undefined;
  const pendingContent = proposedError ? (
    <ErrorBox error={`The pending edits could not be applied: ${proposedError}`} onRetry={() => v.run()} />
  ) : (
    <Skeleton lines={6} />
  );

  // ---- model -------------------------------------------------------------------
  const model: Model = {
    ctx,
    edits,
    locked,
    issues,
    proposed: (path) => proposedAt(edits, state.config, path),
    set: (path, value, kind) => setEdits((cur) => stageEdit(cur, { op: "set", path, value }, ctx, kind)),
    reset: (path) => setEdits((cur) => stageEdit(cur, { op: "delete", path }, ctx)),
    stage: (e) => setEdits((cur) => stageEdit(cur, e, ctx)),
    undo: (key) => setEdits((cur) => cur.filter((e) => editKey(e) !== key)),
    profileNames: profileOrder(Object.keys(state.config.profiles ?? {})),
  };

  // ---- actions -----------------------------------------------------------------
  const doReload = async () => {
    const r = await reload();
    if (r.ok) {
      setConflict(undefined);
      setSaveError(undefined);
      setReloadError(undefined);
    } else setReloadError(r.error || "Could not read the file.");
  };

  const saveBlock = rawMode
    ? "Raw text can't be saved: app_config_write accepts structured edits only."
    : !loaded
      ? "Loading the file…"
      : edits.length === 0
        ? "No pending edits to save."
        : conflict
          ? "The file changed on disk. Reload it before saving."
          : verdict.kind === "invalid"
            ? `Validation found ${plural(verdict.errors, "error")}; fix them to save.`
            : verdict.kind === "failed"
              ? "Validation could not run; see Validation."
              : undefined;

  const save = async () => {
    if (saveBlock) return;
    const sent = edits;
    setSaving(true);
    setSaveError(undefined);
    try {
      // Validation runs before every save; a failed validation blocks it.
      const res = v.status === "done" ? v : await v.run();
      if (res.status !== "done" || !res.data) {
        setSaveError(`Not saved: validation failed. ${res.error ?? ""}`.trim());
        return;
      }
      if (!res.data.valid) {
        setSaveError("Not saved: the proposed content has errors (see Validation).");
        return;
      }
      const args: Record<string, unknown> = { ...target, edits: sent };
      if (state.exists) args.base_hash = state.hash;
      const r = await bridge.call<ConfigState & WriteRefusal>("app_config_write", args);
      if (!r.ok || !r.data) {
        const msg = r.error || r.text || "Saving failed.";
        if (isConflict(r.ok ? undefined : r.data, msg)) setConflict(msg);
        else {
          setSaveError(msg);
          // The server's own issues differ from the preview: re-validate so
          // the issues table shows them.
          if (r.data?.issues || /^not saved:/i.test(msg)) void v.run();
        }
        return;
      }
      setDraft(null);
      setRawValue(null);
      setConflict(undefined);
      setSaved({ count: sent.length, trusted: r.data.trusted, layer: r.data.layer, path: r.data.path });
      onSaved(r.data);
    } finally {
      setSaving(false);
    }
  };

  const startRaw = () => {
    if (proposed === undefined) return;
    setSaved(undefined);
    setRawValue({ path: state.path, baseHash: state.hash, text: proposed });
  };

  // ---- derived views -------------------------------------------------------------
  const name = basename(state.path);
  const diff = useMemo(
    () => (proposed === undefined ? undefined : unifiedDiff(state.content, proposed, state.exists ? `a/${name}` : "/dev/null", `b/${name}`)),
    [state.content, state.exists, proposed, name],
  );
  const newFile = !state.exists || state.content === "";
  const staleDraft = loaded && edits.length > 0 && draft !== null && draft.baseHash !== state.hash && !conflict;
  const staleRaw = loaded && raw !== null && raw.baseHash !== state.hash;

  const tabs: TabDef[] = [
    { id: "visual", label: "Visual" },
    { id: "raw", label: rawMode ? "Raw TOML (editing)" : "Raw TOML" },
    { id: "diff", label: "Diff", count: diff && diff.added + diff.removed ? diff.added + diff.removed : undefined },
  ];

  const subject = rawMode
    ? "Raw text in the Raw TOML tab."
    : edits.length
      ? `The file with ${plural(edits.length, "pending edit")} applied.`
      : v.status === "done"
        ? "The file as it is on disk."
        : "The file as loaded.";

  return (
    <ModelContext.Provider value={model}>
      <header className="cv-head">
        <div className="cv-title x-grow">
          <h2 className="cv-path" title={state.path}>
            {state.path}
          </h2>
          <div className="x-row">
            <Badge tone={state.layer === "workspace" ? "info" : "neutral"}>{state.layer} config</Badge>
            <span data-testid="trust-badge" className="cv-trust">
              {state.layer !== "workspace" ? (
                <Badge tone="ok" title="Global config files are always applied">
                  trusted
                </Badge>
              ) : !state.exists ? (
                <Badge title="Saving from the editor creates the file and trusts its content">trusted on save</Badge>
              ) : state.trusted ? (
                <Badge tone="ok" title="This exact content is trusted; its settings apply">
                  trusted
                </Badge>
              ) : (
                <Badge tone="warn" title="Its settings are ignored until the content is trusted">
                  not trusted
                </Badge>
              )}
            </span>
            {!state.exists ? <Badge tone="warn">not created yet</Badge> : null}
            <span className="x-faint x-small x-num" title="Content hash (app_config_write base_hash)">
              {state.exists ? `hash ${state.hash}` : "no file on disk"}
            </span>
          </div>
        </div>
        <div className="cv-actions-bar">
          <Button kind="primary" testId="action-save" disabled={!!saveBlock || saving} title={saveBlock} onClick={save}>
            {saving ? "Saving…" : edits.length ? `Save ${plural(edits.length, "edit")}` : "Save"}
          </Button>
          <Button testId="action-validate" disabled={saving} title={rawMode ? "Validate the raw text" : "Validate the file with the pending edits"} onClick={() => v.run()}>
            Validate
          </Button>
          <Button kind="ghost" testId="action-reload" disabled={saving} title="Read the file again; pending edits are kept" onClick={doReload}>
            Reload
          </Button>
        </div>
      </header>
      {saveBlock && !conflict && (edits.length > 0 || rawMode) ? <p className="cv-why x-small x-muted">{saveBlock}</p> : null}

      {state.exists && !state.trusted ? (
        <Notice tone="warn">
          <strong>Not trusted:</strong> {withCode(trustReason(hostText))}. Saving from this editor trusts exactly the content it writes.
        </Notice>
      ) : null}
      {!state.exists ? (
        <Notice>
          This file does not exist yet. Saving creates it{state.layer === "workspace" ? " and trusts its content" : ""}, starting with agy-x's header comment and{" "}
          <code className="x-mono">version = 1</code>.
        </Notice>
      ) : null}
      {saved ? (
        <Notice tone={saved.layer === "workspace" && !saved.trusted ? "warn" : "ok"}>
          <span className="x-row">
            <span className="x-grow">
              Saved {plural(saved.count, "edit")} to {basename(saved.path)}.{" "}
              {saved.layer === "workspace"
                ? saved.trusted
                  ? "The saved content is trusted, so its settings apply now."
                  : withCode("Trusting the saved content failed: its settings stay ignored until you run `agy-x ctl trust`.")
                : "Global settings apply now."}
            </span>
            <Button kind="ghost" onClick={() => setSaved(undefined)}>
              Dismiss
            </Button>
          </span>
        </Notice>
      ) : null}
      {conflict ? (
        <Notice tone="warn">
          <span className="x-row" role="alert">
            <span className="x-grow">
              <strong>The file changed on disk</strong> since it was loaded, so nothing was saved. Reload to read the current content; your{" "}
              {plural(edits.length, "pending edit")} {edits.length === 1 ? "is" : "are"} kept and re-applied to it.
            </span>
            <Button kind="primary" testId="action-reload-conflict" onClick={doReload}>
              Reload
            </Button>
          </span>
        </Notice>
      ) : null}
      {staleDraft ? (
        <Notice tone="warn">
          <span className="x-row">
            <span className="x-grow">
              The file changed since these edits were drafted. They are applied to the current content; check the Diff tab before saving.
            </span>
            <Button kind="ghost" onClick={() => setDraft((d) => (d ? { ...d, baseHash: state.hash } : d))}>
              Got it
            </Button>
          </span>
        </Notice>
      ) : null}
      <ErrorBox error={saveError} onRetry={saveBlock ? undefined : save} />
      <ErrorBox error={reloadError} onRetry={doReload} />

      <div className="cv-layout">
        <aside className="cv-side">
          <PendingEdits
            edits={edits}
            ctx={ctx}
            locked={locked}
            tooLarge={draftOver}
            onUndo={(i) => setEdits((cur) => cur.filter((_, j) => j !== i))}
            onDiscard={() => setEdits(() => [])}
          />
          <Validation verdict={verdict} running={v.status === "running"} issues={issues} filePath={state.path} onRetry={() => v.run()} subject={subject} />
        </aside>
        <main className="cv-main">
          <Tabs tabs={tabs} value={tab} onChange={setTab} />
          {tab === "visual" ? (
            <>
              <p className="x-muted x-small cv-lead">
                Values are agy-x's built-in defaults merged with this file
                {state.layer === "workspace" ? "; at runtime the global config sits between the two" : ""}. Each change is staged as an edit for review.
              </p>
              {rawMode ? <Notice tone="warn">Raw text editing is on, so the visual editor is read-only. Discard the raw text in the Raw TOML tab to edit here.</Notice> : null}
              {!ctx.file.toml.ok && state.content ? (
                <Notice tone="warn">
                  This file could not be read here ({ctx.file.toml.error}), so keys it sets are not marked and cannot be reset. Validation shows what the server found.
                </Notice>
              ) : null}
              <Tabs tabs={SECTIONS.map((s) => ({ id: s.id, label: s.label, count: s.id === "rules" ? countRules(state) : s.id === "gate" ? (state.config.gate.checks ?? []).length : undefined }))} value={section} onChange={setSection} />
              <fieldset className="cv-plain" disabled={locked}>
                {section === "profile" ? <ProfileSection /> : null}
                {section === "sandbox" ? <SandboxSection /> : null}
                {section === "rules" ? <RulesSection /> : null}
                {section === "gate" ? <GateSection /> : null}
                {section === "worktree" ? <WorktreeSection /> : null}
                {section === "memory" ? <MemorySection /> : null}
              </fieldset>
            </>
          ) : null}
          {tab === "raw" ? (
            rawMode ? (
              <>
                <Notice tone="warn">
                  Raw text can be validated but not saved: <code className="x-mono">app_config_write</code> accepts structured edits only. Make the change in the Visual tab to
                  save it, or discard the raw text.
                </Notice>
                {staleRaw ? <Notice tone="warn">The file changed on disk since you started editing the raw text.</Notice> : null}
                <div className="cv-bar">
                  <span className="x-muted x-small x-grow">Validation runs as you type; issues appear under Validation.</span>
                  <ConfirmButton testId="action-discard-raw" confirm="Discard raw text" onConfirm={() => setRawValue(null)}>
                    Discard raw text
                  </ConfirmButton>
                </div>
                {rawOver ? <p className="cv-note cv-note-warn">This text is over 60 KiB, so it is not kept when the view closes.</p> : null}
                <textarea
                  className="x-input mono cv-raw"
                  aria-label="Raw TOML"
                  data-testid="raw-editor"
                  spellCheck={false}
                  value={raw.text}
                  onChange={(e) => setRawValue({ ...raw, text: e.target.value })}
                />
              </>
            ) : (
              <>
                <div className="cv-bar">
                  <span className="x-muted x-small x-grow">
                    {edits.length ? `Proposed content: the file with ${plural(edits.length, "pending edit")} applied.` : "Current content of the file."}
                  </span>
                  <Button testId="action-edit-raw" disabled={proposed === undefined || saving} title="Edit the TOML directly (validate only; saving needs structured edits)" onClick={startRaw}>
                    Edit raw text
                  </Button>
                </div>
                {edits.length && newFile ? <NewFileNote /> : null}
                {proposed === undefined ? (
                  pendingContent
                ) : proposed === "" ? (
                  <div className="x-empty" data-testid="empty-raw">
                    The file is empty.
                  </div>
                ) : (
                  <pre className="x-pre cv-code" data-testid="raw-content">
                    {proposed}
                  </pre>
                )}
              </>
            )
          ) : null}
          {tab === "diff" ? (
            <>
              <div className="cv-bar">
                <span className="x-muted x-small x-grow">
                  {rawMode ? "Current file → raw text." : edits.length ? `Current file → file with ${plural(edits.length, "pending edit")}.` : "No pending edits."}
                </span>
                {diff && diff.patch ? (
                  <span className="x-small x-num">
                    <span className="cv-add-n">+{diff.added}</span> <span className="cv-del-n">−{diff.removed}</span>
                  </span>
                ) : null}
              </div>
              {edits.length && newFile && !rawMode ? <NewFileNote /> : null}
              {diff === undefined ? pendingContent : <DiffView patch={diff.patch} />}
            </>
          ) : null}
        </main>
      </div>
    </ModelContext.Provider>
  );
}

function NewFileNote() {
  return (
    <Notice>
      The file is empty or new: saving starts it with agy-x's header comment and <code className="x-mono">version = 1</code>, so the saved file also has those lines.
    </Notice>
  );
}

const countRules = (s: ConfigState) => (s.config.rules ?? []).filter((r) => !r.managed).length;
