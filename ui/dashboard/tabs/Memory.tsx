// Memory console: paged app_memory_list filtered by status and a debounced
// full-text query; per-row governance actions (app_memory_action); for the
// selected memory its full record, an inline editor with a persisted draft,
// an audit note, and the audit trail (app_memory_audit), loaded only for the
// selected memory.
import { useEffect, useState } from "react";
import { Skeleton, useBridge, useTool } from "@shared/boot";
import { TYPING_DEBOUNCE_MS, usePersistent } from "@shared/persist";
import { clampText, plural, shortId } from "@shared/format";
import {
  Badge,
  Button,
  ConfirmButton,
  ErrorBox,
  KV,
  Meter,
  Mono,
  Notice,
  Section,
  Select,
  Table,
  TextInput,
  Toolbar,
  type Column,
  type Tone,
} from "@shared/ui";
import {
  AgoIso,
  CursorPager,
  FIRST_PAGE,
  TextArea,
  currentCursor,
  sumCounts,
  useDash,
  useDebounced,
  useRefresh,
  useTabCount,
  type CursorStack,
} from "../lib";
import type { Memory, MemoryAction, MemoryAuditData, MemoryAuditEntry, MemoryListData } from "../types";

const PAGE = 25;

/** Status filters app_memory_list accepts. */
const FILTERS = ["all", "pending", "active", "pinned", "stale", "archived"] as const;
type StatusFilter = (typeof FILTERS)[number];

/** Memory content limit (memory.MaxContentBytes). */
const MAX_CONTENT_BYTES = 1024;
const MAX_DRAFTS = 20;

interface MemView {
  status: StatusFilter;
  cursors: CursorStack;
  selected: number | null;
}

interface MemDrafts {
  /** memory id -> edited content (present = editor open) */
  edits: Record<string, string>;
  /** memory id -> audit note for the next action */
  notes: Record<string, string>;
}

const INITIAL_VIEW: MemView = { status: "all", cursors: FIRST_PAGE, selected: null };
const NO_DRAFTS: MemDrafts = { edits: {}, notes: {} };

export function memTone(s: string | undefined): Tone {
  switch (s) {
    case "active":
      return "ok";
    case "pinned":
      return "info";
    case "pending":
    case "stale":
      return "warn";
    default:
      return "neutral";
  }
}

const VERB_LABEL: Record<MemoryAction, string> = {
  approve: "Approve",
  pin: "Pin",
  unpin: "Unpin",
  archive: "Archive",
  restore: "Restore",
  edit: "Edit",
  delete: "Delete",
};

const VERB_HINT: Record<MemoryAction, string> = {
  approve: "Approve: pending becomes active and may be injected",
  pin: "Pin: injectable and never decayed, pruned, marked stale or auto-archived",
  unpin: "Unpin: back to active",
  archive: "Archive: retire it; kept for history and restore",
  restore: "Restore: back to active",
  edit: "Edit the content",
  delete: "Delete permanently; a tombstone keeps the content from being learned again",
};

/** Governance transitions memory.Service.Act allows from each status
 * (no-ops left out); edit and delete apply to every status. */
function transitions(status: string): MemoryAction[] {
  switch (status) {
    case "pending":
      return ["approve", "pin", "archive"];
    case "active":
      return ["pin", "archive"];
    case "pinned":
      return ["unpin", "archive"];
    case "stale":
      return ["restore", "pin", "archive"];
    case "archived":
      return ["restore"];
    default:
      return ["archive"];
  }
}

function byteLen(s: string): number {
  return new TextEncoder().encode(s).length;
}

/** without returns m without key k. */
function without(m: Record<string, string>, k: string): Record<string, string> {
  if (!(k in m)) return m;
  const out = { ...m };
  delete out[k];
  return out;
}

/** capped keeps the newest MAX_DRAFTS entries (insertion order). */
function capped(m: Record<string, string>): Record<string, string> {
  const keys = Object.keys(m);
  if (keys.length <= MAX_DRAFTS) return m;
  const out: Record<string, string> = {};
  for (const k of keys.slice(keys.length - MAX_DRAFTS)) out[k] = m[k];
  return out;
}

export function MemoryTab() {
  const bridge = useBridge();
  const { wsKey } = useDash();
  const [view, setView, viewRestored] = usePersistent<MemView>(bridge, `mem:view:${wsKey}`, INITIAL_VIEW);
  const [query, setQuery, queryRestored] = usePersistent<string>(bridge, `mem:query:${wsKey}`, "", { debounceMs: TYPING_DEBOUNCE_MS });
  const [drafts, setDrafts] = usePersistent<MemDrafts>(bridge, "mem:drafts", NO_DRAFTS, { debounceMs: TYPING_DEBOUNCE_MS });
  const q = useDebounced(query.trim(), TYPING_DEBOUNCE_MS);
  const settled = viewRestored && queryRestored && q === query.trim();
  const status: StatusFilter = (FILTERS as readonly string[]).includes(view.status) ? view.status : "all";
  const cursor = currentCursor(view.cursors);

  const list = useTool<MemoryListData>(
    "app_memory_list",
    { status, limit: PAGE, ...(q ? { query: q } : {}), ...(cursor ? { cursor } : {}) },
    { skip: !settled },
  );
  const selectedId = view.selected;
  const audit = useTool<MemoryAuditData>("app_memory_audit", { id: selectedId ?? 0 }, { skip: !selectedId });

  // Memories seen on a page or returned by an action, so the selected one
  // stays visible after it moved out of the filter.
  const [known, setKnown] = useState<Record<number, Memory>>({});
  const rows = list.data?.memories ?? [];
  useEffect(() => {
    const ms = list.data?.memories;
    if (!ms?.length) return;
    setKnown((k) => {
      const out = { ...k };
      for (const m of ms) out[m.ID] = m;
      return out;
    });
  }, [list.data]);

  const counts = list.data?.counts;
  useTabCount("memory", sumCounts(counts, ["staged"]));
  useRefresh(() => Promise.all([list.reload(), selectedId ? audit.reload() : Promise.resolve()]));

  const [flash, setFlash] = useState<{ tone: Tone; text: string } | null>(null);
  const [actionError, setActionError] = useState<string>();

  const editing = (id: number) => drafts.edits[String(id)] !== undefined;
  const select = (id: number | null) => setView((v) => (v.selected === id ? v : { ...v, selected: id }));
  const setPage = (cursors: CursorStack) => setView((v) => ({ ...v, cursors }));
  const resetPage = () => {
    if (view.cursors.length > 1 || currentCursor(view.cursors) !== "") setPage(FIRST_PAGE);
  };

  const run = async (m: Memory, action: MemoryAction, content?: string): Promise<boolean> => {
    const key = String(m.ID);
    const note = (drafts.notes[key] ?? "").trim();
    const r = await bridge.call<Memory>("app_memory_action", {
      id: m.ID,
      action,
      ...(content !== undefined ? { content } : {}),
      ...(note ? { note } : {}),
    });
    if (!r.ok) {
      setActionError(r.error ?? `${action} failed`);
      return false;
    }
    setActionError(undefined);
    setFlash({ tone: action === "delete" ? "warn" : "ok", text: r.text || `memory #${m.ID}: ${action}` });
    setDrafts((d) => ({
      edits: action === "edit" || action === "delete" ? without(d.edits, key) : d.edits,
      notes: without(d.notes, key),
    }));
    if (action === "delete") {
      setKnown((k) => {
        const out = { ...k };
        delete out[m.ID];
        return out;
      });
      if (view.selected === m.ID) select(null);
      await list.reload();
      return true;
    }
    if (r.data) setKnown((k) => ({ ...k, [m.ID]: r.data as Memory }));
    await Promise.all([list.reload(), view.selected === m.ID ? audit.reload() : Promise.resolve()]);
    return true;
  };

  const startEdit = (m: Memory) => {
    select(m.ID);
    setDrafts((d) => (d.edits[String(m.ID)] !== undefined ? d : { ...d, edits: capped({ ...d.edits, [String(m.ID)]: m.Content }) }));
  };

  const columns: Column<Memory>[] = [
    {
      key: "id",
      label: "#",
      width: "48px",
      render: (m) => (
        <button
          type="button"
          className="dash-link x-num"
          aria-label={`Show memory #${m.ID}`}
          aria-pressed={view.selected === m.ID}
          onClick={(e) => {
            e.stopPropagation();
            select(m.ID);
          }}
        >
          {m.ID}
        </button>
      ),
    },
    { key: "kind", label: "Kind", render: (m) => <span className="x-small">{m.Kind}</span> },
    {
      key: "status",
      label: "Status",
      render: (m) => (
        <span className="x-row">
          <Badge tone={memTone(m.Status)} title={m.StaleReason || undefined}>
            {m.Status}
          </Badge>
          {editing(m.ID) ? <span className="x-faint x-small">draft</span> : null}
        </span>
      ),
    },
    {
      key: "content",
      label: "Content",
      render: (m) => (
        <div className="dash-clamp dash-content-cell" title={m.Content}>
          {clampText(m.Content, 300)}
        </div>
      ),
    },
    {
      key: "scope",
      label: "Scope",
      render: (m) =>
        m.ScopePath ? (
          <code className="x-mono dash-scope" title={m.ScopePath}>
            {m.ScopePath}
          </code>
        ) : (
          <span className="x-faint x-small">{m.Workspace ? "workspace" : "global"}</span>
        ),
    },
    {
      key: "use",
      label: "Hits / inj.",
      align: "right",
      render: (m) => (
        <span className="x-num" title={`${m.Hits} search hits, ${m.Injections} injections`}>
          {m.Hits} / {m.Injections}
        </span>
      ),
    },
    { key: "utility", label: "Utility", align: "right", render: (m) => <span className="x-num">{m.Utility.toFixed(2)}</span> },
    {
      key: "time",
      label: "Updated",
      render: (m) => (
        <span className="x-small">
          <AgoIso iso={m.UpdatedAt} />
          {m.LastUsedAt ? (
            <span className="x-faint">
              {" "}
              · used <AgoIso iso={m.LastUsedAt} />
            </span>
          ) : null}
        </span>
      ),
    },
    {
      key: "actions",
      label: <span className="dash-sr">Actions</span>,
      render: (m) => (
        <div className="x-row dash-row-actions" onClick={(e) => e.stopPropagation()}>
          {transitions(m.Status).map((verb) => (
            <Button key={verb} kind="ghost" testId={`action-memory-${verb}-${m.ID}`} title={VERB_HINT[verb]} onClick={() => run(m, verb)}>
              {VERB_LABEL[verb]}
            </Button>
          ))}
          <Button kind="ghost" testId={`action-memory-edit-${m.ID}`} title={VERB_HINT.edit} onClick={() => startEdit(m)}>
            Edit
          </Button>
          <ConfirmButton testId={`action-memory-delete-${m.ID}`} title={VERB_HINT.delete} confirm={`Delete #${m.ID}`} onConfirm={() => run(m, "delete")}>
            Delete
          </ConfirmButton>
        </div>
      ),
    },
  ];

  const filterLabel = (f: StatusFilter) => {
    const n = f === "all" ? sumCounts(counts, ["staged"]) : counts?.[f];
    return `${f === "all" ? "All" : f[0].toUpperCase() + f.slice(1)}${n !== undefined ? ` (${n})` : ""}`;
  };
  const staged = counts?.staged ?? 0;
  const selected = selectedId ? (rows.find((m) => m.ID === selectedId) ?? known[selectedId]) : undefined;

  return (
    <div className="x-col">
      <Toolbar>
        <Select<StatusFilter>
          label="Status"
          value={status}
          options={FILTERS.map((f) => ({ value: f, label: filterLabel(f) }))}
          onChange={(v) => setView((s) => ({ ...s, status: v, cursors: FIRST_PAGE }))}
        />
        <div className="dash-search">
          <TextInput
            type="search"
            label="Search"
            placeholder="Full-text query, e.g. go vet"
            value={query}
            onChange={(v) => {
              setQuery(v);
              resetPage();
            }}
          />
        </div>
        {list.loading && list.data ? <span className="x-spin" aria-label="Loading" /> : null}
        <span className="x-grow" />
        {staged > 0 ? (
          <span className="x-muted x-small" title="Extraction candidates waiting in memory staging; governance promotes or drops them">
            {plural(staged, "staged candidate")}
          </span>
        ) : null}
      </Toolbar>

      <ErrorBox error={list.error} onRetry={list.reload} />
      {actionError ? <ErrorBox error={actionError} /> : null}
      {flash ? (
        <Notice tone={flash.tone}>
          <div className="x-row">
            <span className="x-grow">{flash.text}</span>
            <Button kind="ghost" onClick={() => setFlash(null)}>
              Dismiss
            </Button>
          </div>
        </Notice>
      ) : null}

      {list.data === undefined ? (
        list.error ? null : <Skeleton lines={5} />
      ) : (
        <>
          <Table
            testId="memory"
            columns={columns}
            rows={rows}
            rowKey={(m) => String(m.ID)}
            selected={selectedId ? String(selectedId) : undefined}
            onRowClick={(m) => select(m.ID)}
            empty={
              q
                ? `No ${status === "all" ? "" : `${status} `}memories match “${q}”.`
                : status === "all"
                  ? "No memories yet. agy-x learns them from fixes, corrections and stable commands, or from x_memory_remember."
                  : `No ${status} memories.`
            }
          />
          <CursorPager stack={view.cursors} limit={PAGE} count={rows.length} next={list.data.nextCursor} onChange={setPage} />
        </>
      )}

      {selectedId ? (
        <MemoryDetail
          key={selectedId}
          id={selectedId}
          memory={selected}
          draft={drafts.edits[String(selectedId)]}
          note={drafts.notes[String(selectedId)] ?? ""}
          audit={audit}
          onDraft={(text) => setDrafts((d) => ({ ...d, edits: capped({ ...d.edits, [String(selectedId)]: text }) }))}
          onCancelEdit={() => setDrafts((d) => ({ ...d, edits: without(d.edits, String(selectedId)) }))}
          onNote={(text) => setDrafts((d) => ({ ...d, notes: capped(text ? { ...d.notes, [String(selectedId)]: text } : without(d.notes, String(selectedId))) }))}
          onSave={(m, text) => run(m, "edit", text)}
          onStartEdit={startEdit}
          onClose={() => select(null)}
        />
      ) : null}
    </div>
  );
}

function MemoryDetail({
  id,
  memory: m,
  draft,
  note,
  audit,
  onDraft,
  onCancelEdit,
  onNote,
  onSave,
  onStartEdit,
  onClose,
}: {
  id: number;
  memory?: Memory;
  draft?: string;
  note: string;
  audit: { data?: MemoryAuditData; error?: string; loading: boolean; reload: () => Promise<unknown> };
  onDraft: (text: string) => void;
  onCancelEdit: () => void;
  onNote: (text: string) => void;
  onSave: (m: Memory, text: string) => Promise<boolean>;
  onStartEdit: (m: Memory) => void;
  onClose: () => void;
}) {
  const ev = m?.Evidence ?? {};
  const bytes = draft !== undefined ? byteLen(draft.trim()) : 0;
  const tooLong = bytes > MAX_CONTENT_BYTES;
  const unchanged = draft !== undefined && m !== undefined && draft.trim() === m.Content;
  const entries = audit.data?.id === id ? (audit.data.entries ?? []) : [];

  return (
    <Section
      title={
        <span className="x-row">
          <span>Memory #{id}</span>
          {m ? <Badge tone={memTone(m.Status)}>{m.Status}</Badge> : null}
          {m ? <span className="x-muted x-small">{m.Kind}</span> : null}
        </span>
      }
      actions={
        <Button kind="ghost" onClick={onClose} title="Close the memory details">
          Close
        </Button>
      }
    >
      <div className="dash-detail" data-testid={`detail-memory-${id}`}>
        {!m ? (
          <Notice tone="info">Memory #{id} is not on this page. Its audit trail is below; change the filter to find the memory itself.</Notice>
        ) : draft !== undefined ? (
          <div className="x-col">
            <TextArea label={`Content of #${id}`} value={draft} onChange={onDraft} rows={5} testId={`input-memory-content-${id}`} />
            <div className="x-row">
              <span className={tooLong ? "x-small dash-danger-text x-num" : "x-small x-muted x-num"}>
                {bytes} / {MAX_CONTENT_BYTES} bytes
              </span>
              <span className="x-grow" />
              <Button kind="ghost" testId={`action-memory-cancel-${id}`} onClick={onCancelEdit}>
                Cancel
              </Button>
              <Button
                kind="primary"
                testId={`action-memory-save-${id}`}
                disabled={!draft.trim() || tooLong || unchanged}
                title={unchanged ? "No change to save" : tooLong ? "Content is limited to 1024 bytes" : "Save the new content (audited as edit)"}
                onClick={() => onSave(m, draft.trim())}
              >
                Save
              </Button>
            </div>
            <p className="x-faint x-small">Unsaved edits are kept as a draft when the dashboard closes.</p>
          </div>
        ) : (
          <div className="x-col">
            <p className="dash-content">{m.Content}</p>
            <div>
              <Button kind="ghost" onClick={() => onStartEdit(m)} title="Edit the content">
                Edit content
              </Button>
            </div>
          </div>
        )}

        {m ? (
          <KV
            items={[
              ["Scope", m.ScopePath ? <Mono>{m.ScopePath}</Mono> : m.Workspace ? "whole workspace" : "global (every workspace)"],
              ["Workspace", m.Workspace ? <Mono>{m.Workspace}</Mono> : undefined],
              [
                "Utility",
                <span className="x-row">
                  <span className="x-num">{m.Utility.toFixed(2)}</span>
                  <span className="dash-utility">
                    <Meter value={m.Utility} max={1} tone={m.Utility >= 0.5 ? "ok" : "warn"} label="Utility" />
                  </span>
                </span>,
              ],
              ["Use", <span className="x-num">{`${plural(m.Hits, "search hit")}, ${plural(m.Injections, "injection")}`}</span>],
              ["Stale reason", m.StaleReason || undefined],
              ["Created", <AgoIso iso={m.CreatedAt} />],
              ["Updated", <AgoIso iso={m.UpdatedAt} />],
              ["Last used", m.LastUsedAt ? <AgoIso iso={m.LastUsedAt} /> : <span className="x-faint">never</span>],
              ["Source", ev.source || undefined],
              ["Conversation", ev.conversation ? <Mono title={ev.conversation}>{shortId(ev.conversation, 16)}</Mono> : undefined],
              ["Steps", ev.steps?.length ? <span className="x-num">{ev.steps.join(", ")}</span> : undefined],
              ["Files", ev.files?.length ? <span className="x-mono x-small">{ev.files.join(", ")}</span> : undefined],
              ["Symbols", ev.symbols?.length ? <span className="x-mono x-small">{ev.symbols.join(", ")}</span> : undefined],
              ["Commands", ev.commands?.length ? <span className="x-mono x-small">{ev.commands.join("\n")}</span> : undefined],
            ]}
          />
        ) : null}

        {m ? (
          <div className="dash-note">
            <TextInput label={`Audit note for the next action on #${id} (optional)`} value={note} onChange={onNote} placeholder="Why, e.g. outdated after the v2 migration" />
          </div>
        ) : null}

        <div className="x-col">
          <div className="x-row">
            <h4>Audit trail</h4>
            {audit.loading ? <span className="x-spin" aria-label="Loading" /> : null}
          </div>
          <ErrorBox error={audit.error} onRetry={audit.reload} />
          {audit.data?.id !== id ? (
            audit.error ? null : <Skeleton lines={2} />
          ) : (
            <Table<MemoryAuditEntry>
              testId="memory-audit"
              columns={[
                { key: "at", label: "When", render: (e) => <AgoIso iso={e.CreatedAt} /> },
                { key: "action", label: "Action", render: (e) => <strong>{e.Action}</strong> },
                { key: "actor", label: "Actor", render: (e) => e.Actor },
                { key: "detail", label: "Detail", render: (e) => <AuditDetail detail={e.Detail} /> },
              ]}
              rows={entries}
              rowKey={(e) => String(e.ID)}
              empty="No audit entries."
            />
          )}
        </div>
      </div>
    </Section>
  );
}

/** AuditDetail renders the JSON detail object as key: value pairs. */
function AuditDetail({ detail }: { detail: string }) {
  let obj: unknown;
  try {
    obj = JSON.parse(detail);
  } catch {
    return <span className="x-mono x-small">{detail}</span>;
  }
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) return <span className="x-mono x-small">{detail}</span>;
  const entries = Object.entries(obj as Record<string, unknown>);
  if (entries.length === 0) return <span className="x-faint">—</span>;
  return (
    <dl className="dash-audit-detail">
      {entries.map(([k, v]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd className="x-mono x-small">{typeof v === "string" ? clampText(v, 400) : JSON.stringify(v)}</dd>
        </div>
      ))}
    </dl>
  );
}
