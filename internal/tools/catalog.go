// Package tools is the single MCP tool catalog shared by the mcp-server (which
// registers schemas and UI metadata) and the daemon (which implements every
// handler). A contract test asserts the two never drift.
package tools

import "sort"

// UI view resource URIs (served by the mcp-server from embed.FS).
const (
	ViewInline       = "ui://agy-x/inline"
	ViewSidepanel    = "ui://agy-x/sidepanel"
	ViewDashboard    = "ui://agy-x/dashboard"
	ViewConfigViewer = "ui://agy-x/config-viewer"

	// MIMEApp is the MCP Apps resource MIME type.
	MIMEApp = "text/html;profile=mcp-app"
	// AntigravityUIKey is the Antigravity extension _meta key.
	AntigravityUIKey = "com.google.antigravity/ui"
)

// Views lists every UI resource with its bundle file name.
var Views = map[string]string{
	ViewInline:       "inline.html",
	ViewSidepanel:    "sidepanel.html",
	ViewDashboard:    "dashboard.html",
	ViewConfigViewer: "config-viewer.html",
}

// Entrypoint is an Antigravity MCP App entrypoint.
type Entrypoint struct {
	Type           string   `json:"type"` // aux_pane | global | file
	Title          string   `json:"title,omitempty"`
	FileExtensions []string `json:"fileExtensions,omitempty"`
}

// Tool describes one MCP tool.
type Tool struct {
	Name        string
	Title       string
	Description string
	Input       map[string]any
	// Visibility: nil = model+app; ["app"] = app-only (hidden from the model).
	Visibility  []string
	View        string // ui:// resource or ""
	Entrypoints []Entrypoint
	ReadOnly    bool
	Destructive bool
	Idempotent  bool
}

// AppOnly reports whether the model never sees the tool.
func (t Tool) AppOnly() bool { return len(t.Visibility) == 1 && t.Visibility[0] == "app" }

// Meta builds the tool _meta object.
func (t Tool) Meta() map[string]any {
	meta := map[string]any{}
	ui := map[string]any{}
	if t.View != "" {
		ui["resourceUri"] = t.View
	}
	if len(t.Visibility) > 0 {
		ui["visibility"] = t.Visibility
	}
	if len(ui) > 0 {
		meta["ui"] = ui
	}
	if t.View != "" && len(t.Entrypoints) > 0 {
		meta[AntigravityUIKey] = map[string]any{"entrypoints": t.Entrypoints}
	}
	return meta
}

// --- tiny JSON-schema builders -------------------------------------------

func obj(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func strEnum(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": vals}
}

func integer(desc string, min, max int) map[string]any {
	return map[string]any{"type": "integer", "description": desc, "minimum": min, "maximum": max}
}

func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func strArray(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": map[string]any{"type": "string"}}
}

func anyObj(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc, "additionalProperties": true}
}

var appOnly = []string{"app"}

// Catalog returns every tool, model-facing first.
func Catalog() []Tool {
	cursor := str("Opaque pagination cursor from a previous page.")
	limit := integer("Page size.", 1, 500)
	return []Tool{
		// --- Subsystem 2: atomic patcher & time machine -------------------
		{
			Name:  "x_patch_apply",
			Title: "Apply multi-file patch atomically",
			Description: "Apply a multi-file patch atomically. Accepts the apply_patch envelope (*** Begin Patch / *** Update File: / *** Add File: / *** Delete File: / *** Move to: / @@ hunks / *** End Patch) or a unified git diff. " +
				"All hunks are parsed and context-matched in memory, paths are canonicalized against the sandbox writable roots, then a Shadow Git checkpoint is taken and files are written atomically. Nothing is written unless every hunk verifies. Returns fresh diagnostics for modified files. Prefer this over editing files one at a time.",
			Input: obj([]string{"patch"}, map[string]any{
				"patch":   str("Patch text (apply_patch envelope or unified diff)."),
				"dry_run": boolean("Verify only; write nothing."),
				"cwd":     str("Directory relative paths are resolved against (defaults to the workspace root)."),
			}),
			View: ViewInline, Destructive: false,
		},
		{
			Name:        "x_checkpoint_list",
			Title:       "List Shadow Git checkpoints",
			Description: "List time-machine checkpoints (newest first) for the workspace: id, kind, label, turn, files changed, time. Use the id with x_rewind.",
			Input: obj(nil, map[string]any{
				"limit":             integer("Maximum entries (default 20).", 1, 100),
				"conversation_only": boolean("Only checkpoints of the current conversation."),
			}),
			View: ViewInline, ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_checkpoint_create",
			Title:       "Create a checkpoint",
			Description: "Snapshot the full workspace (tracked, untracked and ignored-but-present files that are not excluded) into Shadow Git without touching the real index, stash or history.",
			Input:       obj(nil, map[string]any{"label": str("Short label shown in the checkpoint list.")}),
			View:        ViewInline,
		},
		{
			Name:        "x_rewind",
			Title:       "Rewind workspace to a checkpoint",
			Description: "Restore the workspace exactly to a checkpoint, including files deleted since then and removing files created since then. A safety checkpoint of the current state is taken first, so a rewind can itself be undone. Without checkpoint_id, rewinds to the start of the current turn.",
			Input: obj(nil, map[string]any{
				"checkpoint_id": str("Checkpoint id from x_checkpoint_list (default: start of the current turn)."),
				"paths":         strArray("Restore only these paths (relative to the workspace)."),
				"dry_run":       boolean("Report what would change without writing."),
			}),
			View: ViewInline, Destructive: true,
		},
		// --- Subsystem 3: worktrees ---------------------------------------
		{
			Name:        "x_worktree_create",
			Title:       "Create isolated worktree",
			Description: "Create a physical git worktree on a new branch for a parallel worker. The worker's sandbox writable root is bound to this worktree only.",
			Input: obj([]string{"name"}, map[string]any{
				"name":    str("Short identifier (letters, digits, -, _)."),
				"base":    str("Base ref (default: current HEAD)."),
				"task":    str("Task description recorded for the orchestration board."),
				"bind":    boolean("Bind this conversation to the new worktree (default true). Pass false when creating a worktree for another worker."),
				"restore": str("Archive id from a forced x_worktree_cleanup: recreate that worktree exactly (branch tip and every file). Excludes base."),
			}),
		},
		{
			Name:        "x_worktree_list",
			Title:       "List worktrees",
			Description: "List agy-x worktrees with branch, status, ahead/behind counts, dirty state and last verification.",
			Input:       obj(nil, map[string]any{}),
			ReadOnly:    true, Idempotent: true,
		},
		{
			Name:        "x_worktree_diff",
			Title:       "Diff a worktree",
			Description: "Show a worktree's changes against its base (stat summary plus patch, capped at 32 KiB; the full diff is paged in the dashboard).",
			Input: obj([]string{"name"}, map[string]any{
				"name":      str("Worktree name."),
				"stat_only": boolean("Only the per-file stat summary."),
				"path":      str("Limit to one path."),
			}),
			ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_worktree_verify",
			Title:       "Verify a worktree",
			Description: "Run scoped verification (the quality-gate checks affected by the worktree's diff) inside the worktree's sandbox.",
			Input: obj([]string{"name"}, map[string]any{
				"name":   str("Worktree name."),
				"checks": strArray("Check names to run (default: affected checks)."),
			}),
		},
		{
			Name:        "x_worktree_merge",
			Title:       "Merge a worktree",
			Description: "Merge a worktree branch back into the target branch after a three-way conflict preflight (git merge-tree) and, unless skipped, scoped verification. Refuses to merge into a dirty target.",
			Input: obj([]string{"name"}, map[string]any{
				"name":        str("Worktree name."),
				"strategy":    strEnum("merge (no-ff commit) or squash.", "merge", "squash"),
				"message":     str("Commit message."),
				"skip_verify": boolean("Skip scoped verification (not recommended)."),
				"dry_run":     boolean("Only run the preflight."),
			}),
			View: ViewInline, Destructive: true,
		},
		{
			Name:        "x_worktree_cleanup",
			Title:       "Clean up worktrees",
			Description: "Remove a worktree (and its branch when merged), or all merged/abandoned ones. Unmerged work is only removed with force=true, after a Shadow Git snapshot.",
			Input: obj(nil, map[string]any{
				"name":       str("Worktree name."),
				"all_merged": boolean("Remove every merged worktree."),
				"force":      boolean("Also remove unmerged worktrees (snapshotted first)."),
			}),
			Destructive: true,
		},
		// --- Subsystem 4: context X-ray -------------------------------------
		{
			Name:        "x_context_xray",
			Title:       "Context X-Ray",
			Description: "Token & latency ledger for this conversation: system/rules overhead, per-MCP-server tool schema bloat, largest file reads, verbose shell outputs, prefix-cache hit rate and per-turn cost, with concrete trimming actions.",
			Input:       obj(nil, map[string]any{"probe_mcp": boolean("Re-measure other MCP servers' tool schema sizes now (only when [transcript] probe_mcp is enabled; slower).")}),
			View:        ViewSidepanel,
			Entrypoints: []Entrypoint{{Type: "aux_pane", Title: "agy-x X-Ray"}},
			ReadOnly:    true, Idempotent: true,
		},
		{
			Name:        "x_context_compact",
			Title:       "Intent-directed compaction brief",
			Description: "Build a structured compaction brief from the transcript for the given intent: architecture decisions, active constraints, open errors with traces, files in play and pending work, dropping resolved noise. The brief is re-injected automatically after the host compacts the conversation.",
			Input:       obj(nil, map[string]any{"intent": str("What the rest of the session should focus on.")}),
		},
		{
			Name:        "x_btw",
			Title:       "By-the-way side question",
			Description: "Answer a quick codebase/status question from read-only summaries (git state, worktrees, memories, outline, recent errors) without adding the evidence to the main transcript; the full answer renders in a card.",
			Input:       obj([]string{"question"}, map[string]any{"question": str("The side question.")}),
			View:        ViewInline, ReadOnly: true,
		},
		// --- Subsystem 5: memory ---------------------------------------------
		{
			Name:        "x_memory_search",
			Title:       "Search memories",
			Description: "Full-text search of governed project memories (fix patterns, user corrections, conventions).",
			Input: obj([]string{"query"}, map[string]any{
				"query": str("Search terms."),
				"limit": integer("Maximum results (default 8).", 1, 50),
			}),
			ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_memory_remember",
			Title:       "Remember a fact",
			Description: "Store a fact the user explicitly asked to remember (convention, preference, root cause). It is governed like extracted memories.",
			Input: obj([]string{"content"}, map[string]any{
				"content": str("The fact, one or two sentences."),
				"kind":    strEnum("Memory kind (default fact).", "fix", "preference", "convention", "command", "fact", "warning"),
				"scope":   str("Directory the fact applies to, relative to the workspace (default: whole workspace)."),
			}),
		},
		// --- Subsystem 6: code intelligence -----------------------------------
		{
			Name:        "x_code_outline",
			Title:       "Code outline",
			Description: "Fast syntax outline (tree-sitter) of a file: symbols with kind and line ranges.",
			Input:       obj([]string{"path"}, map[string]any{"path": str("File path.")}),
			ReadOnly:    true, Idempotent: true,
		},
		{
			Name:        "x_find_definition",
			Title:       "Find definition",
			Description: "Go to definition via the workspace language server. Give a position (1-based line, optional column), a symbol on that line, or a symbol alone (its first declaration in the file).",
			Input: obj([]string{"path"}, map[string]any{
				"path":   str("File path."),
				"line":   integer("1-based line. Omit to locate symbol by name.", 1, 10_000_000),
				"column": integer("1-based column (default: first occurrence of symbol).", 1, 100_000),
				"symbol": str("Symbol name: on the line, or anywhere in the file when line is omitted."),
			}),
			ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_find_references",
			Title:       "Find references",
			Description: "Find all references to a symbol via the language server: at a position, or by name (its first declaration in the file).",
			Input: obj([]string{"path"}, map[string]any{
				"path":                str("File path."),
				"line":                integer("1-based line. Omit to locate symbol by name.", 1, 10_000_000),
				"column":              integer("1-based column.", 1, 100_000),
				"symbol":              str("Symbol name: on the line, or anywhere in the file when line is omitted."),
				"include_declaration": boolean("Include the declaration itself."),
			}),
			ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_get_diagnostics",
			Title:       "Get diagnostics",
			Description: "Current language-server diagnostics (errors and warnings) for files, or for every open/modified file.",
			Input:       obj(nil, map[string]any{"paths": strArray("Files (default: recently modified files).")}),
			ReadOnly:    true, Idempotent: true,
		},
		{
			Name:        "x_semantic_rename",
			Title:       "Semantic rename",
			Description: "Rename a symbol across the workspace using the language server; the edit is applied atomically through the patcher with a checkpoint.",
			Input: obj([]string{"path", "new_name"}, map[string]any{
				"path":     str("File path."),
				"line":     integer("1-based line. Omit to locate symbol by name.", 1, 10_000_000),
				"column":   integer("1-based column.", 1, 100_000),
				"symbol":   str("Current symbol name: on the line, or anywhere in the file when line is omitted."),
				"new_name": str("New name."),
				"dry_run":  boolean("Return the edit without applying."),
			}),
			View: ViewInline,
		},
		// --- Subsystem 7: gate & review ----------------------------------------
		{
			Name:        "x_gate_run",
			Title:       "Run quality gate",
			Description: "Run the diff-scoped quality gate (typecheck, lint, affected tests) now and report trimmed failures.",
			Input:       obj(nil, map[string]any{"all": boolean("Run every enabled check regardless of the diff.")}),
			View:        ViewInline,
		},
		{
			Name:        "x_review_scope",
			Title:       "Review scope",
			Description: "Return the diff under review (uncommitted changes, or the branch against a base) as file list, stats and a patch capped at 32 KiB, with stable file:line anchors for findings.",
			Input: obj(nil, map[string]any{
				"base":   str("Base ref for a branch review (default: uncommitted changes vs HEAD)."),
				"path":   str("Limit to one path."),
				"cursor": cursor,
			}),
			ReadOnly: true, Idempotent: true,
		},
		// --- Subsystem 1 & 8: policy and profiles -------------------------------
		{
			Name:        "x_policy_explain",
			Title:       "Explain policy decision",
			Description: "Explain how agy-x would decide a command, path access or tool call: matched rule, decision, sandbox boundary and network state under the active profile.",
			Input: obj(nil, map[string]any{
				"command": str("Shell command line."),
				"path":    str("File path."),
				"tool":    str("Tool name (default run_command for commands, view_file for paths)."),
			}),
			View: ViewInline, ReadOnly: true, Idempotent: true,
		},
		{
			Name:        "x_profile",
			Title:       "Get or switch profile",
			Description: "Show the active execution profile (readonly, dev, strict, ci) or hot-switch it for this workspace.",
			Input:       obj(nil, map[string]any{"set": str("Profile to activate.")}),
		},
		// --- UI surfaces ---------------------------------------------------------
		{
			Name:        "x_dashboard",
			Title:       "agy-x Dashboard",
			Description: "Open the agy-x dashboard: worktree orchestration board, memory governance console and cross-session cost analytics.",
			Input:       obj(nil, map[string]any{"tab": strEnum("Initial tab.", "worktrees", "memory", "analytics")}),
			View:        ViewDashboard,
			Entrypoints: []Entrypoint{{Type: "global", Title: "agy-x"}},
			ReadOnly:    true, Idempotent: true,
		},
		{
			Name:        "x_config_view",
			Title:       "agy-x policy editor",
			Description: "Open the visual editor for agy-x.toml (profiles, sandbox, force_ask rules, quality gate).",
			Input: obj(nil, map[string]any{
				"uri":  str("file:// URI of the file to open."),
				"path": str("File path (alternative to uri)."),
			}),
			View:        ViewConfigViewer,
			Entrypoints: []Entrypoint{{Type: "file", Title: "agy-x policy editor", FileExtensions: []string{".toml"}}},
			ReadOnly:    true, Idempotent: true,
		},

		// --- App-only tools (visibility ["app"]) ---------------------------------
		{Name: "app_state", Title: "UI bootstrap state", Description: "Bootstrap state for a view.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"view": strEnum("View.", "inline", "sidepanel", "dashboard", "config-viewer"), "workspace": str("Workspace root.")})},
		{Name: "app_checkpoints", Title: "Checkpoint page", Description: "Paged checkpoint list.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"cursor": cursor, "limit": limit, "workspace": str("Workspace root.")})},
		{Name: "app_rewind", Title: "Rewind (UI)", Description: "Rewind from a UI card.", Visibility: appOnly, Destructive: true,
			Input: obj([]string{"checkpoint_id"}, map[string]any{"checkpoint_id": str("Checkpoint id."), "paths": strArray("Paths."), "dry_run": boolean("Dry run.")})},
		{Name: "app_diff_page", Title: "Diff page", Description: "Paged diff for a worktree, checkpoint or the working tree.", Visibility: appOnly, ReadOnly: true,
			Input: obj([]string{"source"}, map[string]any{
				"source": strEnum("Diff source.", "worktree", "checkpoint", "working"), "name": str("Worktree name."),
				"checkpoint_id": str("Checkpoint id."), "file": str("Single file."), "cursor": cursor, "limit": limit, "workspace": str("Workspace root.")})},
		{Name: "app_transcript_page", Title: "Transcript page", Description: "Paged transcript step breakdown.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"conversation_id": str("Conversation."), "cursor": cursor, "limit": limit})},
		{Name: "app_xray", Title: "X-Ray data", Description: "Full X-Ray ledger for the side panel.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"conversation_id": str("Conversation."), "workspace": str("Workspace root.")})},
		{Name: "app_profile_set", Title: "Switch profile (UI)", Description: "Hot-switch the workspace profile.", Visibility: appOnly,
			Input: obj([]string{"profile"}, map[string]any{"profile": str("Profile."), "workspace": str("Workspace root.")})},
		{Name: "app_memory_list", Title: "Memory page", Description: "Paged memories for governance.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"status": strEnum("Status filter.", "all", "pending", "active", "pinned", "stale", "archived"), "query": str("FTS query."), "cursor": cursor, "limit": limit, "workspace": str("Workspace root.")})},
		{Name: "app_memory_action", Title: "Memory action", Description: "Approve, pin, edit, delete or restore a memory.", Visibility: appOnly,
			Input: obj([]string{"id", "action"}, map[string]any{"id": integer("Memory id.", 1, 1<<53-1), "action": strEnum("Action.", "approve", "pin", "unpin", "archive", "restore", "delete", "edit"), "content": str("New content for edit."), "note": str("Audit note.")})},
		{Name: "app_memory_audit", Title: "Memory audit", Description: "Audit trail for a memory.", Visibility: appOnly, ReadOnly: true,
			Input: obj([]string{"id"}, map[string]any{"id": integer("Memory id.", 1, 1<<53-1)})},
		{Name: "app_worktree_action", Title: "Worktree action", Description: "Verify, preflight, merge or clean up a worktree from the board.", Visibility: appOnly, Destructive: true,
			Input: obj([]string{"name", "action"}, map[string]any{"name": str("Worktree."), "action": strEnum("Action.", "verify", "preflight", "merge", "cleanup", "refresh"), "strategy": strEnum("Merge strategy.", "merge", "squash"), "force": boolean("Force cleanup."), "workspace": str("Workspace root.")})},
		{Name: "app_worktrees", Title: "Worktree board", Description: "Worktree board data.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"workspace": str("Workspace root.")})},
		{Name: "app_config_read", Title: "Read config", Description: "Read a config file for editing.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"path": str("File path."), "uri": str("file:// URI.")})},
		{Name: "app_config_validate", Title: "Validate config", Description: "Validate edits or content without writing.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"path": str("File path."), "content": str("Full content."), "edits": map[string]any{"type": "array", "items": anyObj("Edit.")}})},
		{Name: "app_config_write", Title: "Write config", Description: "Apply structured edits with comment-preserving write-back.", Visibility: appOnly,
			Input: obj([]string{"path", "edits"}, map[string]any{"path": str("File path."), "base_hash": str("Hash the edits were made against."), "edits": map[string]any{"type": "array", "items": anyObj("Edit.")}})},
		{Name: "app_analytics", Title: "Analytics", Description: "Cross-session token/cost analytics.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"days": integer("Window in days.", 1, 365), "workspace": str("Workspace root.")})},
		{Name: "app_ui_state", Title: "UI state", Description: "Eagerly persist or read small UI state (toggles, filters, selected tab).", Visibility: appOnly,
			Input: obj([]string{"key"}, map[string]any{"key": str("State key."), "value": map[string]any{"description": "Value to store; omit to read."}})},
		{Name: "app_gate_history", Title: "Gate history", Description: "Quality gate runs.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"conversation_id": str("Conversation."), "limit": limit})},
		{Name: "app_lsp_status", Title: "LSP status", Description: "Language servers and diagnostics summary.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"workspace": str("Workspace root.")})},
		{Name: "app_logs_page", Title: "Logs", Description: "Paged daemon log tail.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"cursor": cursor, "limit": limit, "level": strEnum("Minimum level.", "debug", "info", "warn", "error")})},
		{Name: "app_policy_audit", Title: "Policy audit", Description: "Recent policy decisions.", Visibility: appOnly, ReadOnly: true,
			Input: obj(nil, map[string]any{"conversation_id": str("Conversation."), "cursor": cursor, "limit": limit})},
	}
}

// ByName indexes the catalog.
func ByName() map[string]Tool {
	m := map[string]Tool{}
	for _, t := range Catalog() {
		m[t.Name] = t
	}
	return m
}

// Names returns sorted tool names.
func Names() []string {
	var out []string
	for _, t := range Catalog() {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}
