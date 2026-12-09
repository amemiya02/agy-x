package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/amemiya02/agy-x/internal/codeintel"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/memory"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/policy"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/transcript"
)

func (d *Daemon) registerPhase2Tools() {
	d.tool("x_context_xray", d.toolContextXRay)
	d.tool("x_context_compact", d.toolContextCompact)
	d.tool("x_btw", d.toolBTW)
	d.tool("x_memory_search", d.toolMemorySearch)
	d.tool("x_memory_remember", d.toolMemoryRemember)
	d.tool("x_code_outline", d.toolCodeOutline)
	d.tool("x_find_definition", d.toolFindDefinition)
	d.tool("x_find_references", d.toolFindReferences)
	d.tool("x_get_diagnostics", d.toolGetDiagnostics)
	d.tool("x_semantic_rename", d.toolSemanticRename)
	d.tool("app_xray", d.toolAppXRay)
	d.tool("app_transcript_page", d.toolAppTranscriptPage)
	d.tool("app_memory_list", d.toolAppMemoryList)
	d.tool("app_memory_action", d.toolAppMemoryAction)
	d.tool("app_memory_audit", d.toolAppMemoryAudit)
	d.tool("app_lsp_status", d.toolAppLSPStatus)
	d.tool("app_analytics", d.toolAppAnalytics)
}

// --- conversations -------------------------------------------------------------

// conversationFor resolves the conversation a call is about: an explicit id
// (live or persisted), else the workspace's most recently active one.
func (d *Daemon) conversationFor(ctx context.Context, t *toolCtx, id string) (conversation, error) {
	if id == "" {
		if !t.HasConv {
			return conversation{}, userErrorf("no Antigravity conversation is active for this workspace yet (agy-x learns conversations from hook events)")
		}
		return t.Conv, nil
	}
	if c, ok := d.convs.get(id); ok {
		return c, nil
	}
	var c conversation
	err := d.store.DB().QueryRowContext(ctx, `SELECT id, workspace_root, transcript_path, model, worktree, turn_index FROM conversations WHERE id=?`, id).
		Scan(&c.ID, &c.Workspace, &c.Transcript, &c.Model, &c.Worktree, &c.Turn)
	if errors.Is(err, sql.ErrNoRows) {
		return conversation{}, userErrorf("unknown conversation %q", id)
	}
	if err != nil {
		return conversation{}, err
	}
	return c, nil
}

func transcriptXRayOptions(cfg *config.Config, schemas []transcript.MCPSchemaCost) transcript.XRayOptions {
	return transcript.XRayOptions{ContextWindow: cfg.Transcript.ContextWindow, MCPSchemas: schemas, TopN: 10}
}

var errNoTranscript = userErrorf("no transcript is known for this conversation yet; agy-x reads it after the first hook event of the conversation")

// --- x_context_xray / app_xray ---------------------------------------------------

func (d *Daemon) toolContextXRay(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ProbeMCP bool `json:"probe_mcp"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	rep, note, err := d.xray(ctx, t, "", a.ProbeMCP)
	if err != nil {
		return nil, err
	}
	text := rep.Text()
	if note != "" {
		text += "\n" + note
	}
	return result(text, "xray", t.Workspace, rep), nil
}

func (d *Daemon) toolAppXRay(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	rep, note, err := d.xray(ctx, t, a.ConversationID, false)
	if err != nil {
		return nil, err
	}
	return result("", "xray", t.Workspace, map[string]any{"report": rep, "note": note}), nil
}

func (d *Daemon) xray(ctx context.Context, t *toolCtx, convID string, probe bool) (transcript.Report, string, error) {
	c, err := d.conversationFor(ctx, t, convID)
	if err != nil {
		return transcript.Report{}, "", err
	}
	ws := c.Workspace
	if ws == "" {
		ws = t.Workspace
	}
	cfg := d.workspaceConfig(ws).Config
	schemas, note := d.mcpSchemaCosts(ctx, cfg, probe)
	var rep transcript.Report
	if !d.ledgerView(ctx, c, 3*time.Second, func(l *transcript.Ledger) { rep = l.XRay(transcriptXRayOptions(cfg, schemas)) }) {
		return rep, "", errNoTranscript
	}
	return rep, note, nil
}

// --- x_context_compact -------------------------------------------------------------

func (d *Daemon) toolContextCompact(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Intent string `json:"intent"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	c, err := d.conversationFor(ctx, t, "")
	if err != nil {
		return nil, err
	}
	intent := strings.TrimSpace(textutil.FirstLine(a.Intent, 300))
	var brief string
	if !d.ledgerView(ctx, c, 5*time.Second, func(l *transcript.Ledger) { brief = l.CompactBrief(intent) }) {
		return nil, errNoTranscript
	}
	if strings.TrimSpace(brief) == "" {
		return nil, userErrorf("the transcript has nothing to compact yet")
	}
	var id int64
	err = d.store.Write(ctx, func(tx storeTx) error {
		res, err := tx.Exec(`INSERT INTO compactions(conversation_id, intent, brief, created_at) VALUES(?,?,?,?)`, c.ID, intent, brief, store.Now())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, err
	}
	text := brief + "\n\n---\nSaved as this conversation's compaction brief (" + textutil.HumanBytes(int64(len(brief))) +
		"). After the host compacts the conversation (built-in /compact), agy-x re-injects it automatically at the next invocation."
	return result(text, "compact", t.Workspace, map[string]any{"id": id, "intent": intent, "brief": brief, "bytes": len(brief)}), nil
}

// --- x_btw ------------------------------------------------------------------------------

type btwSection struct {
	Title string   `json:"title"`
	Lines []string `json:"lines"`
}

// btwTopics routes a side question to the read-only evidence that answers it.
var btwTopics = []struct {
	topic string
	words []string
}{
	{"git", []string{"git", "branch", "commit", "changed", "change", "diff", "status", "dirty", "staged", "uncommitted", "modified", "pr"}},
	{"errors", []string{"error", "fail", "failing", "broken", "break", "crash", "panic", "exception", "test", "tests", "build", "lint"}},
	{"memory", []string{"remember", "convention", "prefer", "preference", "why", "how do we", "usually", "rule", "decid", "agreed"}},
	{"worktrees", []string{"worktree", "worker", "parallel", "branch", "merge"}},
	{"context", []string{"context", "token", "cost", "slow", "cache", "latency", "compact"}},
	{"checkpoints", []string{"checkpoint", "rewind", "undo", "revert", "restore", "snapshot"}},
}

func btwRoute(q string) map[string]bool {
	lq := strings.ToLower(q)
	out := map[string]bool{}
	for _, tp := range btwTopics {
		for _, w := range tp.words {
			if strings.Contains(lq, w) {
				out[tp.topic] = true
				break
			}
		}
	}
	if len(out) == 0 {
		out["git"], out["errors"], out["memory"] = true, true, true
	}
	return out
}

func (d *Daemon) toolBTW(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Question string `json:"question"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(a.Question)
	if q == "" {
		return nil, userErrorf("question required")
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	root := t.writableRoot()
	topics := btwRoute(q)
	var mu sync.Mutex
	sections := map[string]btwSection{}
	add := func(key string, s btwSection) {
		if len(s.Lines) == 0 {
			return
		}
		mu.Lock()
		sections[key] = s
		mu.Unlock()
	}
	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	if topics["git"] {
		run(func() { add("git", d.btwGit(ctx, root)) })
	}
	if topics["errors"] && t.HasConv {
		run(func() { add("errors", d.btwErrors(ctx, t.Conv)) })
	}
	if topics["memory"] {
		run(func() { add("memory", d.btwMemories(ctx, t.Workspace, q)) })
	}
	if topics["worktrees"] {
		run(func() { add("worktrees", d.btwWorktrees(ctx, t.Workspace)) })
	}
	if topics["context"] && t.HasConv {
		run(func() { add("context", d.btwContext(ctx, t)) })
	}
	if topics["checkpoints"] {
		run(func() { add("checkpoints", d.btwCheckpoints(ctx, root)) })
	}
	if files := mentionedFiles(root, q); len(files) > 0 {
		run(func() { add("outline", d.btwOutline(ctx, t, root, files)) })
	}
	wg.Wait()
	order := []string{"git", "errors", "memory", "worktrees", "context", "checkpoints", "outline"}
	var b strings.Builder
	fmt.Fprintf(&b, "Side question: %s\n", textutil.FirstLine(q, 300))
	var card []btwSection
	for _, k := range order {
		s, ok := sections[k]
		if !ok {
			continue
		}
		card = append(card, s)
		fmt.Fprintf(&b, "\n%s:\n", s.Title)
		for i, l := range s.Lines {
			if i >= 8 {
				fmt.Fprintf(&b, "  … %d more in the card\n", len(s.Lines)-i)
				break
			}
			b.WriteString("  " + textutil.Truncate(l, 240) + "\n")
		}
	}
	if len(card) == 0 {
		b.WriteString("\nagy-x has no stored evidence for this question; answer it with read-only tools if needed.\n")
	}
	b.WriteString("\n(Aside only: resume the current task afterwards.)")
	text := textutil.Truncate(b.String(), 4<<10)
	return result(text, "btw", t.Workspace, map[string]any{"question": q, "sections": card}), nil
}

func (d *Daemon) btwGit(ctx context.Context, root string) btwSection {
	s := btwSection{Title: "Git"}
	g := d.sub.git
	if g == nil {
		return s
	}
	if br, err := g.CurrentBranch(ctx, root); err == nil && br != "" {
		line := "branch " + br
		if out, err := g.Run(ctx, root, "rev-list", "--left-right", "--count", "@{upstream}...HEAD"); err == nil {
			if f := strings.Fields(string(out)); len(f) == 2 {
				line += fmt.Sprintf(" (behind %s, ahead %s of upstream)", f[0], f[1])
			}
		}
		s.Lines = append(s.Lines, line)
	}
	if oid, err := g.HeadOID(ctx, root); err == nil && oid != "" {
		if out, err := g.Run(ctx, root, "log", "-1", "--format=%s"); err == nil {
			s.Lines = append(s.Lines, "HEAD "+shortID(oid)+" "+strings.TrimSpace(string(out)))
		}
	}
	if files, err := g.ChangedFiles(ctx, root); err == nil {
		s.Lines = append(s.Lines, fmt.Sprintf("%d uncommitted change(s)", len(files)))
		for i, f := range files {
			if i >= 40 {
				s.Lines = append(s.Lines, fmt.Sprintf("… %d more", len(files)-i))
				break
			}
			s.Lines = append(s.Lines, "  "+f)
		}
	}
	return s
}

func (d *Daemon) btwErrors(ctx context.Context, c conversation) btwSection {
	s := btwSection{Title: "Recent errors in this conversation"}
	d.ledgerView(ctx, c, time.Second, func(l *transcript.Ledger) {
		for _, e := range l.RecentErrors(5) {
			head := fmt.Sprintf("step %d %s", e.Step, e.Tool)
			if e.Target != "" {
				head += " " + textutil.FirstLine(e.Target, 120)
			}
			s.Lines = append(s.Lines, head)
			for _, ln := range e.Lines {
				s.Lines = append(s.Lines, "    "+ln)
			}
		}
	})
	return s
}

func (d *Daemon) btwMemories(ctx context.Context, ws, q string) btwSection {
	s := btwSection{Title: "Project memories"}
	mems, err := d.sub.phase2.mem.Search(ctx, ws, q, 5)
	if err != nil {
		return s
	}
	for _, m := range mems {
		s.Lines = append(s.Lines, fmt.Sprintf("#%d [%s] %s", m.ID, m.Kind, m.Content))
	}
	return s
}

func (d *Daemon) btwWorktrees(ctx context.Context, ws string) btwSection {
	s := btwSection{Title: "Worktrees"}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT name, branch, status, task FROM worktrees WHERE workspace_root=? AND status <> 'removed' ORDER BY updated_at DESC LIMIT 20`, ws)
	if err != nil {
		return s
	}
	defer rows.Close()
	for rows.Next() {
		var name, branch, status, task string
		if rows.Scan(&name, &branch, &status, &task) == nil {
			line := fmt.Sprintf("%s (%s) %s", name, branch, status)
			if task != "" {
				line += ": " + textutil.FirstLine(task, 120)
			}
			s.Lines = append(s.Lines, line)
		}
	}
	return s
}

func (d *Daemon) btwContext(ctx context.Context, t *toolCtx) btwSection {
	s := btwSection{Title: "Context"}
	cfg := d.workspaceConfig(t.Workspace).Config
	d.ledgerView(ctx, t.Conv, time.Second, func(l *transcript.Ledger) {
		r := l.XRay(transcriptXRayOptions(cfg, nil))
		s.Lines = append(s.Lines, fmt.Sprintf("context %.0f%% of %d tokens (last input %d), cache hit %.0f%%, %d turns, %d compaction(s)",
			r.UsedPct, r.ContextWindow, r.LastInputTokens, r.CacheHitRatio*100, r.Turns, len(r.Compactions)))
		for _, sg := range r.Suggestions {
			s.Lines = append(s.Lines, "suggestion: "+sg)
		}
	})
	return s
}

func (d *Daemon) btwCheckpoints(ctx context.Context, root string) btwSection {
	s := btwSection{Title: "Checkpoints"}
	rows, err := d.listCheckpoints(ctx, root, "", 0, 5)
	if err != nil {
		return s
	}
	for _, r := range rows {
		s.Lines = append(s.Lines, fmt.Sprintf("%s %s %s", shortID(r.ID), r.Kind, r.Label))
	}
	return s
}

func (d *Daemon) btwOutline(ctx context.Context, t *toolCtx, root string, files []string) btwSection {
	s := btwSection{Title: "Outline"}
	if !d.codeIntelEnabled(t.Workspace) {
		return s
	}
	pool := d.codeIntel()
	for _, f := range files {
		abs, err := d.resolveCodePath(t, f)
		if err != nil {
			continue
		}
		octx, cancel := context.WithTimeout(ctx, 2*time.Second)
		syms, _, err := pool.Outline(octx, root, abs)
		cancel()
		if err != nil {
			continue
		}
		s.Lines = append(s.Lines, rel(root, abs)+":")
		for _, ln := range outlineLines(syms, 1, 30) {
			s.Lines = append(s.Lines, ln)
		}
	}
	return s
}

// mentionedFiles returns question tokens that name existing files under root.
func mentionedFiles(root, q string) []string {
	var out []string
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(q, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("`'\",;()[]{}<>", r)
	}) {
		tok = strings.TrimRight(tok, ".:?!")
		if !strings.ContainsAny(tok, "./\\") || strings.Contains(tok, "://") || len(tok) > 300 {
			continue
		}
		p := tok
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, filepath.FromSlash(p))
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && !seen[p] {
			seen[p] = true
			out = append(out, p)
			if len(out) >= 3 {
				break
			}
		}
	}
	return out
}

// --- memory tools ------------------------------------------------------------------------

func (d *Daemon) toolMemorySearch(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Query) == "" {
		return nil, userErrorf("query required")
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	mems, err := d.sub.phase2.mem.Search(ctx, t.Workspace, a.Query, clampLimit(a.Limit, 8, 50))
	if err != nil {
		return nil, err
	}
	if len(mems) == 0 {
		return result("No memories match "+textutil.FirstLine(a.Query, 100)+".", "memory", t.Workspace, map[string]any{"memories": mems}), nil
	}
	text := fmt.Sprintf("%d project memor%s matched (ids in the card):\n", len(mems), plural(len(mems), "y", "ies")) + memory.RenderNotes(mems, 24<<10)
	return result(text, "memory", t.Workspace, map[string]any{"memories": mems}), nil
}

func (d *Daemon) toolMemoryRemember(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Content string `json:"content"`
		Kind    string `json:"kind"`
		Scope   string `json:"scope"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	cfg := d.workspaceConfig(t.Workspace).Config.Memory
	if !cfg.Enabled {
		return nil, userErrorf("memory is disabled for this workspace ([memory] enabled = false)")
	}
	kind := a.Kind
	if kind == "" {
		kind = "fact"
	}
	scope := strings.TrimSpace(a.Scope)
	if scope != "" {
		abs := scope
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(t.Workspace, filepath.FromSlash(scope))
		}
		if !paths.IsWithin(t.Workspace, abs) {
			return nil, userErrorf("scope %q is outside the workspace", scope)
		}
		scope = rel(t.Workspace, abs)
		if scope == "." {
			scope = ""
		}
	}
	m, err := d.sub.phase2.mem.Remember(ctx, cfg, t.Workspace, memory.Kind(kind), a.Content, scope)
	if err != nil {
		return nil, userErrorf("not remembered: %v", err)
	}
	text := fmt.Sprintf("Remembered as memory #%d (%s, %s).", m.ID, m.Kind, m.Status)
	if m.Status == memory.StatusPending {
		text += " It waits for the user's approval in the agy-x dashboard before it is used ([memory] require_approval)."
	}
	return result(text, "memory", t.Workspace, m), nil
}

func (d *Daemon) toolAppMemoryList(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Status string `json:"status"`
		Query  string `json:"query"`
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	status := a.Status
	if status == "all" {
		status = ""
	}
	offset, limit := parseCursor(a.Cursor), clampLimit(a.Limit, 50, 500)
	mems, err := d.sub.phase2.mem.List(ctx, t.Workspace, status, a.Query, offset, limit)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"memories": mems, "nextCursor": nextCursor(offset, len(mems), limit)}
	if t.Workspace != "" {
		data["counts"] = d.memoryCounts(ctx, t.Workspace)
	}
	return result("", "memory-list", t.Workspace, data), nil
}

func (d *Daemon) toolAppMemoryAction(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ID      int64  `json:"id"`
		Action  string `json:"action"`
		Content string `json:"content"`
		Note    string `json:"note"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if a.ID <= 0 || a.Action == "" {
		return nil, userErrorf("id and action required")
	}
	m, err := d.sub.phase2.mem.Act(ctx, a.ID, a.Action, a.Content, a.Note, "user")
	if err != nil {
		return nil, userErrorf("%s failed: %v", a.Action, err)
	}
	return result(fmt.Sprintf("memory #%d: %s", m.ID, a.Action), "memory", t.Workspace, m), nil
}

func (d *Daemon) toolAppMemoryAudit(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ID int64 `json:"id"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if a.ID <= 0 {
		return nil, userErrorf("id required")
	}
	entries, err := d.sub.phase2.mem.Audit(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return result("", "memory-audit", t.Workspace, map[string]any{"id": a.ID, "entries": entries}), nil
}

// --- code intelligence tools ------------------------------------------------------------

const (
	outlineTimeout    = 20 * time.Second
	navigationTimeout = 90 * time.Second
	renameTimeout     = 3 * time.Minute
)

// resolveCodePath confines code-intelligence reads to the project (bound
// worktree or workspace) and to paths the policy lets the agent read without
// approval (MCP tools cannot ask a human).
func (d *Daemon) resolveCodePath(t *toolCtx, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", userErrorf("path required")
	}
	root := t.writableRoot()
	abs := paths.ExpandHome(p)
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, filepath.FromSlash(abs))
	}
	abs = filepath.Clean(abs)
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", userErrorf("%s does not exist", p)
		}
		return "", userErrorf("%s: %v", p, err)
	}
	inside := false
	for _, r := range []string{root, t.Workspace} {
		if r == "" {
			continue
		}
		cr, err := paths.CanonicalDir(r)
		if err != nil {
			continue
		}
		if paths.IsWithin(cr, real) {
			inside = true
			break
		}
	}
	if !inside {
		return "", userErrorf("%s is outside the project (workspace or bound worktree)", p)
	}
	if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() {
		return "", userErrorf("%s is not a regular file", p)
	}
	if !d.readAllowed(t, real) {
		return "", userErrorf("agy-x policy requires approval to read %s; open it through the host instead", p)
	}
	return abs, nil
}

// readAllowed evaluates a plain file view under the active policy.
func (d *Daemon) readAllowed(t *toolCtx, p string) bool {
	loaded := d.workspaceConfig(t.Workspace)
	eng, err := d.engine(loaded)
	if err != nil {
		return false
	}
	profile, _ := d.profiles.resolve(t.Workspace)
	res := eng.Evaluate(policy.Request{
		Tool:             "view_file",
		Args:             map[string]any{"AbsolutePath": p},
		Workspace:        t.Workspace,
		Worktree:         worktreeOf(t),
		Cwd:              t.writableRoot(),
		Profile:          profile,
		ConversationID:   t.Conv.ID,
		SandboxAvailable: true,
	})
	return res.Decision == "" || res.Decision == protocol.DecisionAllow
}

func (d *Daemon) requireCodeIntel(t *toolCtx) (*codeintel.Pool, error) {
	if err := d.requireWorkspace(t); err != nil {
		return nil, err
	}
	if !d.codeIntelEnabled(t.Workspace) {
		return nil, userErrorf("code intelligence is disabled ([codeintel] enabled = false)")
	}
	return d.codeIntel(), nil
}

func (d *Daemon) toolCodeOutline(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	pool, err := d.requireCodeIntel(t)
	if err != nil {
		return nil, err
	}
	abs, err := d.resolveCodePath(t, a.Path)
	if err != nil {
		return nil, err
	}
	root := t.writableRoot()
	ctx, cancel := context.WithTimeout(ctx, outlineTimeout)
	defer cancel()
	syms, engine, err := pool.Outline(ctx, root, abs)
	if err != nil {
		return nil, userErrorf("outline of %s failed: %v", rel(root, abs), err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s, %d top-level symbol(s))\n", rel(root, abs), engine, len(syms))
	for _, ln := range outlineLines(syms, 0, 2000) {
		b.WriteString(ln + "\n")
	}
	return result(b.String(), "outline", t.Workspace, map[string]any{"path": rel(root, abs), "engine": engine, "symbols": syms}), nil
}

func outlineLines(syms []codeintel.Symbol, depth, limit int) []string {
	var out []string
	var walk func(ss []codeintel.Symbol, depth int)
	walk = func(ss []codeintel.Symbol, depth int) {
		for _, s := range ss {
			if len(out) >= limit {
				return
			}
			line := fmt.Sprintf("%s%s %s  L%d-%d", strings.Repeat("  ", depth), s.Kind, s.Name, s.Range.Line, max(s.Range.EndLine, s.Range.Line))
			if s.Detail != "" {
				line += "  " + textutil.FirstLine(s.Detail, 100)
			}
			out = append(out, line)
			walk(s.Children, depth+1)
		}
	}
	walk(syms, depth)
	return out
}

type navArgs struct {
	Path               string `json:"path"`
	Line               int    `json:"line"`
	Column             int    `json:"column"`
	Symbol             string `json:"symbol"`
	IncludeDeclaration bool   `json:"include_declaration"`
	NewName            string `json:"new_name"`
	DryRun             bool   `json:"dry_run"`
}

func (d *Daemon) navQuery(t *toolCtx, a navArgs) (codeintel.Query, error) {
	abs, err := d.resolveCodePath(t, a.Path)
	if err != nil {
		return codeintel.Query{}, err
	}
	sym := strings.TrimSpace(a.Symbol)
	switch {
	case a.Line < 0:
		return codeintel.Query{}, userErrorf("line must be ≥ 1")
	case a.Line == 0 && sym == "":
		return codeintel.Query{}, userErrorf("give line (1-based) or symbol")
	case a.Line == 0:
		// Symbol-only: the pool resolves the first declaration in the file.
		return codeintel.Query{Path: abs, Symbol: sym}, nil
	}
	return codeintel.Query{Path: abs, Line: a.Line, Column: max(a.Column, 0), Symbol: sym}, nil
}

func (d *Daemon) toolFindDefinition(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a navArgs
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	pool, err := d.requireCodeIntel(t)
	if err != nil {
		return nil, err
	}
	q, err := d.navQuery(t, a)
	if err != nil {
		return nil, err
	}
	root := t.writableRoot()
	ctx, cancel := context.WithTimeout(ctx, navigationTimeout)
	defer cancel()
	locs, err := pool.Definition(ctx, root, q)
	if err != nil {
		return nil, userErrorf("definition lookup failed: %v", err)
	}
	if len(locs) == 0 {
		return result("No definition found.", "locations", t.Workspace, map[string]any{"locations": locs}), nil
	}
	snip := d.newSnippets(t)
	var b strings.Builder
	fmt.Fprintf(&b, "%d definition(s):\n", len(locs))
	for _, l := range locs {
		b.WriteString(snip.format(root, l) + "\n")
	}
	return result(b.String(), "locations", t.Workspace, map[string]any{"locations": locs}), nil
}

func (d *Daemon) toolFindReferences(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a navArgs
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	pool, err := d.requireCodeIntel(t)
	if err != nil {
		return nil, err
	}
	q, err := d.navQuery(t, a)
	if err != nil {
		return nil, err
	}
	root := t.writableRoot()
	ctx, cancel := context.WithTimeout(ctx, navigationTimeout)
	defer cancel()
	locs, err := pool.References(ctx, root, q, a.IncludeDeclaration)
	if err != nil {
		return nil, userErrorf("reference search failed: %v", err)
	}
	sort.SliceStable(locs, func(i, j int) bool {
		if locs[i].Path != locs[j].Path {
			return locs[i].Path < locs[j].Path
		}
		return locs[i].Line < locs[j].Line
	})
	snip := d.newSnippets(t)
	var b strings.Builder
	files := map[string]bool{}
	for _, l := range locs {
		files[l.Path] = true
	}
	fmt.Fprintf(&b, "%d reference(s) in %d file(s):\n", len(locs), len(files))
	for i, l := range locs {
		if i >= 300 {
			fmt.Fprintf(&b, "… %d more (see the card)\n", len(locs)-i)
			break
		}
		b.WriteString(snip.format(root, l) + "\n")
	}
	data := locs
	if len(data) > 5000 {
		data = data[:5000]
	}
	return result(b.String(), "locations", t.Workspace, map[string]any{"locations": data, "total": len(locs)}), nil
}

func (d *Daemon) toolGetDiagnostics(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Paths []string `json:"paths"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	pool, err := d.requireCodeIntel(t)
	if err != nil {
		return nil, err
	}
	root := t.writableRoot()
	var files []string
	if len(a.Paths) > 0 {
		for _, p := range a.Paths {
			abs, err := d.resolveCodePath(t, p)
			if err != nil {
				return nil, err
			}
			files = append(files, abs)
		}
	} else {
		for _, p := range d.sub.phase2.recent(root, 30) {
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				files = append(files, p)
			}
		}
	}
	files = d.serverBackedPaths(files)
	if len(files) == 0 {
		msg := "No files to check: pass paths of source files whose language has an installed language server."
		if len(a.Paths) == 0 {
			msg = "No recently modified files with an installed language server; pass paths explicitly."
		}
		return result(msg, "diagnostics", t.Workspace, map[string]any{"diagnostics": []any{}}), nil
	}
	ctx, cancel := context.WithTimeout(ctx, navigationTimeout)
	defer cancel()
	diags, err := pool.Diagnostics(ctx, root, files, 1500*time.Millisecond)
	pending := pendingDiagPaths(err)
	if err != nil && pending == nil {
		return nil, userErrorf("diagnostics failed: %v", err)
	}
	text := diagnosticsText(root, diags, pending, 200)
	return result(text, "diagnostics", t.Workspace, map[string]any{
		"files": relAll(root, files), "diagnostics": diagRows(root, diags), "pending": relAll(root, pending),
	}), nil
}

func (d *Daemon) toolSemanticRename(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a navArgs
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	pool, err := d.requireCodeIntel(t)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(a.NewName)
	if name == "" || strings.IndexFunc(name, unicode.IsSpace) >= 0 || len(name) > 256 {
		return nil, userErrorf("new_name must be a single identifier")
	}
	q, err := d.navQuery(t, a)
	if err != nil {
		return nil, err
	}
	root := t.writableRoot()
	rctx, cancel := context.WithTimeout(ctx, renameTimeout)
	defer cancel()
	diff, files, err := pool.Rename(rctx, root, q, name)
	if err != nil {
		return nil, userErrorf("rename failed: %v", err)
	}
	if strings.TrimSpace(diff) == "" || files == 0 {
		return result("The language server proposed no edits for this rename.", "patch", t.Workspace, map[string]any{"files": 0}), nil
	}
	return d.applyPatchText(ctx, t, patchArgs{Patch: diff, DryRun: a.DryRun}, "x_semantic_rename")
}

func (d *Daemon) toolAppLSPStatus(_ context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	cfg := d.globalConfig().CodeIntel
	type configured struct {
		Language   string   `json:"language"`
		Command    []string `json:"command"`
		Extensions []string `json:"extensions"`
		Installed  bool     `json:"installed"`
		Path       string   `json:"path,omitempty"`
		Disabled   bool     `json:"disabled,omitempty"`
	}
	var list []configured
	for _, k := range sortedKeys(cfg.Servers) {
		s := cfg.Servers[k]
		c := configured{Language: k, Command: s.Command, Extensions: s.Extensions, Disabled: s.Disabled}
		if len(s.Command) > 0 {
			c.Path, c.Installed = lookPathCached(s.Command[0])
		}
		list = append(list, c)
	}
	data := map[string]any{"enabled": cfg.Enabled, "idleTTL": cfg.IdleTTL.Duration.String(), "maxServers": cfg.MaxServers, "configured": list}
	if pool := d.currentPool(); pool != nil {
		data["servers"] = pool.Status()
	} else {
		data["servers"] = []codeintel.ServerStatus{}
	}
	if t.Workspace != "" {
		data["workspaceEnabled"] = d.codeIntelEnabled(t.Workspace)
	}
	return result("", "lsp", t.Workspace, data), nil
}

// --- transcript page -----------------------------------------------------------------------

func (d *Daemon) toolAppTranscriptPage(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		ConversationID string `json:"conversation_id"`
		Cursor         string `json:"cursor"`
		Limit          int    `json:"limit"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	c, err := d.conversationFor(ctx, t, a.ConversationID)
	if err != nil {
		return nil, err
	}
	d.ingest(ctx, c, time.Second)
	offset, limit := parseCursor(a.Cursor), clampLimit(a.Limit, 100, 500)
	rows, err := d.store.DB().QueryContext(ctx, `SELECT step_index, turn_index, type, source, status, created_at, model, input_tokens, cache_read_tokens,
  output_tokens, content_bytes, tool_name, tool_target, tool_server, exit_code, error, truncated, summary
FROM transcript_steps WHERE conversation_id=? ORDER BY step_index LIMIT ? OFFSET ?`, c.ID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type stepRow struct {
		Step            int    `json:"step"`
		Turn            int    `json:"turn"`
		Type            string `json:"type"`
		Source          string `json:"source"`
		Status          string `json:"status"`
		CreatedAt       int64  `json:"createdAt"`
		Model           string `json:"model,omitempty"`
		InputTokens     int    `json:"inputTokens"`
		CacheReadTokens int    `json:"cacheReadTokens"`
		OutputTokens    int    `json:"outputTokens"`
		ContentBytes    int    `json:"contentBytes"`
		Tool            string `json:"tool,omitempty"`
		Target          string `json:"target,omitempty"`
		Server          string `json:"server,omitempty"`
		ExitCode        *int   `json:"exitCode,omitempty"`
		Error           string `json:"error,omitempty"`
		Truncated       bool   `json:"truncated,omitempty"`
		Summary         string `json:"summary,omitempty"`
	}
	var out []stepRow
	for rows.Next() {
		var r stepRow
		var exit sql.NullInt64
		var trunc int
		if err := rows.Scan(&r.Step, &r.Turn, &r.Type, &r.Source, &r.Status, &r.CreatedAt, &r.Model, &r.InputTokens, &r.CacheReadTokens,
			&r.OutputTokens, &r.ContentBytes, &r.Tool, &r.Target, &r.Server, &exit, &r.Error, &trunc, &r.Summary); err != nil {
			return nil, err
		}
		if exit.Valid {
			v := int(exit.Int64)
			r.ExitCode = &v
		}
		r.Truncated = trunc != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var total int
	_ = d.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_steps WHERE conversation_id=?`, c.ID).Scan(&total)
	return result("", "transcript", t.Workspace, map[string]any{
		"conversationId": c.ID, "steps": out, "total": total, "nextCursor": nextCursor(offset, len(out), limit),
	}), nil
}

// --- formatting helpers ----------------------------------------------------------------------

type diagRow struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	EndLine  int    `json:"endLine"`
	EndCol   int    `json:"endColumn"`
	Severity string `json:"severity"`
	Source   string `json:"source,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
}

func diagRows(root string, diags []codeintel.Diagnostic) []diagRow {
	out := make([]diagRow, 0, len(diags))
	for _, dg := range diags {
		out = append(out, diagRow{Path: rel(root, dg.Path), Line: dg.Range.Line, Column: dg.Range.Column, EndLine: dg.Range.EndLine, EndCol: dg.Range.EndColumn,
			Severity: dg.Severity, Source: dg.Source, Code: dg.Code, Message: dg.Message})
	}
	return out
}

func severityRank(s string) int {
	switch strings.ToLower(s) {
	case "error":
		return 0
	case "warning":
		return 1
	case "information", "info":
		return 2
	}
	return 3
}

func formatDiagnostics(root string, diags []codeintel.Diagnostic, max int) string {
	counts := map[string]int{}
	for _, dg := range diags {
		counts[strings.ToLower(dg.Severity)]++
	}
	if len(diags) == 0 {
		return "Diagnostics: none reported for the modified files."
	}
	sorted := append([]codeintel.Diagnostic(nil), diags...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if a, b := severityRank(sorted[i].Severity), severityRank(sorted[j].Severity); a != b {
			return a < b
		}
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].Range.Line < sorted[j].Range.Line
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Diagnostics: %d error(s), %d warning(s)", counts["error"], counts["warning"])
	if other := len(diags) - counts["error"] - counts["warning"]; other > 0 {
		fmt.Fprintf(&b, ", %d other", other)
	}
	b.WriteString("\n")
	for i, dg := range sorted {
		if i >= max {
			fmt.Fprintf(&b, "… %d more\n", len(sorted)-i)
			break
		}
		src := dg.Source
		if dg.Code != "" {
			src += "(" + dg.Code + ")"
		}
		fmt.Fprintf(&b, "%s:%d:%d %s %s: %s\n", rel(root, dg.Path), dg.Range.Line, dg.Range.Column, strings.ToLower(dg.Severity), src, textutil.FirstLine(dg.Message, 300))
	}
	return b.String()
}

// snippets renders location lines with the source line when the policy
// allows reading it.
type snippets struct {
	d     *Daemon
	t     *toolCtx
	files map[string][]string
}

func (d *Daemon) newSnippets(t *toolCtx) *snippets {
	return &snippets{d: d, t: t, files: map[string][]string{}}
}

func (s *snippets) line(p string, n int) string {
	lines, ok := s.files[p]
	if !ok {
		lines = nil
		inside := paths.IsWithin(s.t.writableRoot(), p) || paths.IsWithin(s.t.Workspace, p)
		if inside && s.d.readAllowed(s.t, p) {
			if f, err := os.Open(p); err == nil {
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 64<<10), 1<<20)
				for sc.Scan() && len(lines) < 200000 {
					lines = append(lines, sc.Text())
				}
				f.Close()
			}
		}
		s.files[p] = lines
	}
	if n < 1 || n > len(lines) {
		return ""
	}
	return strings.TrimSpace(lines[n-1])
}

func (s *snippets) format(root string, l codeintel.Location) string {
	out := fmt.Sprintf("%s:%d:%d", rel(root, l.Path), l.Line, l.Column)
	if src := s.line(l.Path, l.Line); src != "" {
		out += "  " + textutil.Truncate(src, 200)
	}
	return out
}

func extOf(p string) string { return filepath.Ext(p) }

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

var (
	lookMu    sync.Mutex
	lookCache = map[string]lookEntry{}
)

type lookEntry struct {
	path string
	ok   bool
	at   time.Time
}

// lookPathCached resolves a command on PATH (cached for a minute: installs
// are picked up without a daemon restart).
func lookPathCached(cmd string) (string, bool) {
	lookMu.Lock()
	defer lookMu.Unlock()
	if e, ok := lookCache[cmd]; ok && time.Since(e.at) < time.Minute {
		return e.path, e.ok
	}
	p, err := exec.LookPath(cmd)
	e := lookEntry{path: p, ok: err == nil, at: time.Now()}
	lookCache[cmd] = e
	return e.path, e.ok
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
