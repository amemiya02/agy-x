package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/tools"
)

// toolCtx is the per-call context handed to tool implementations.
type toolCtx struct {
	Name      string
	Args      json.RawMessage
	Client    string // model | app | ctl
	Workspace string
	Cwd       string
	Conv      conversation
	HasConv   bool
}

func (t *toolCtx) bind(v any) error {
	if len(t.Args) == 0 || string(t.Args) == "null" {
		return nil
	}
	if err := json.Unmarshal(t.Args, v); err != nil {
		return userErrorf("invalid arguments for %s: %v", t.Name, err)
	}
	return nil
}

type toolFunc func(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error)

// userError is an expected failure reported to the caller as an isError
// result (not a JSON-RPC error).
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func userErrorf(format string, args ...any) error { return &userError{fmt.Sprintf(format, args...)} }

func (d *Daemon) registerTools() {
	d.toolFuncs = map[string]toolFunc{}
	d.registerPhase1Tools()
	d.register(protocol.MethodToolCall, d.rpcToolCall)
	d.register(protocol.MethodToolList, func(context.Context, json.RawMessage) (any, error) {
		names := make([]string, 0, len(d.toolFuncs))
		for _, n := range tools.Names() {
			if _, ok := d.toolFuncs[n]; ok {
				names = append(names, n)
			}
		}
		return map[string]any{"tools": names}, nil
	})
}

func (d *Daemon) tool(name string, fn toolFunc) {
	if _, ok := tools.ByName()[name]; !ok {
		panic("daemon: tool " + name + " missing from catalog")
	}
	d.toolFuncs[name] = fn
}

func (d *Daemon) rpcToolCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ToolCallParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, "tool.call: %v", err)
	}
	fn, ok := d.toolFuncs[p.Name]
	if !ok {
		return errorResult(fmt.Sprintf("unknown tool %q", p.Name)), nil
	}
	t := &toolCtx{Name: p.Name, Args: p.Arguments, Client: p.Client, Cwd: p.Cwd}
	t.Workspace = d.toolWorkspace(p, t.Args)
	t.Conv, t.HasConv = d.callerConversation(p, t.Workspace)
	if t.Workspace == "" && t.HasConv {
		t.Workspace = t.Conv.Workspace
	}
	res, err := d.safeTool(ctx, fn, t)
	if err != nil {
		var ue *userError
		if errors.As(err, &ue) {
			return errorResult(ue.msg), nil
		}
		var pe *protocol.Error
		if errors.As(err, &pe) {
			return errorResult(pe.Message), nil
		}
		d.log.Error("tool failed", "tool", p.Name, "err", err)
		return errorResult(fmt.Sprintf("%s failed: %v", p.Name, err)), nil
	}
	return capResult(res), nil
}

func (d *Daemon) safeTool(ctx context.Context, fn toolFunc, t *toolCtx) (res *protocol.ToolCallResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	return fn(ctx, t)
}

// toolWorkspace resolves the workspace for an MCP call: explicit "workspace"
// arg → client roots/cwd → most recently active conversation.
func (d *Daemon) toolWorkspace(p protocol.ToolCallParams, args json.RawMessage) string {
	var a struct {
		Workspace string `json:"workspace"`
	}
	_ = json.Unmarshal(args, &a)
	if a.Workspace != "" {
		if abs, err := filepath.Abs(paths.ExpandHome(a.Workspace)); err == nil {
			return abs
		}
	}
	var roots []string
	for _, r := range p.Roots {
		roots = append(roots, uriToPath(r))
	}
	if len(roots) > 0 || p.Cwd != "" {
		if ws, err := paths.WorkspaceRoot(roots, p.Cwd); err == nil && ws != "" {
			if p.Cwd == "" || !strings.EqualFold(ws, p.Cwd) || len(roots) > 0 {
				return ws
			}
			// Cwd alone (e.g. plugin dir): prefer the active conversation's workspace.
			if rw := d.recentWorkspace(); rw != "" {
				return rw
			}
			return ws
		}
	}
	return d.recentWorkspace()
}

func uriToPath(s string) string {
	if !strings.HasPrefix(s, "file://") {
		return s
	}
	u, err := url.Parse(s)
	if err != nil {
		return strings.TrimPrefix(s, "file://")
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
		p = filepath.FromSlash(p)
	}
	return p
}

// envelope is the structuredContent shape every agy-x UI view consumes.
type envelope struct {
	Card      string `json:"card,omitempty"`
	View      string `json:"view,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Data      any    `json:"data,omitempty"`
	Error     string `json:"error,omitempty"`
}

// result builds a tool result: model-visible text (capped at 32 KiB) plus a
// structured envelope for the UI.
func result(text string, card string, ws string, data any) *protocol.ToolCallResult {
	return &protocol.ToolCallResult{
		Content:           []protocol.TextContent{{Type: "text", Text: textutil.Truncate(text, textutil.ModelCap)}},
		StructuredContent: envelope{Card: card, Workspace: ws, Data: data},
	}
}

func errorResult(msg string) *protocol.ToolCallResult {
	return &protocol.ToolCallResult{
		Content:           []protocol.TextContent{{Type: "text", Text: textutil.Truncate(msg, textutil.ModelCap)}},
		StructuredContent: envelope{Error: msg},
		IsError:           true,
	}
}

// capResult enforces the host's 1 MiB CallToolResult limit by dropping the
// structured payload (the UI then pages through app_* tools).
func capResult(r *protocol.ToolCallResult) *protocol.ToolCallResult {
	if r == nil {
		return errorResult("tool returned no result")
	}
	b, err := json.Marshal(r)
	if err != nil || len(b) <= textutil.HostResultCap-4096 {
		return r
	}
	env, _ := r.StructuredContent.(envelope)
	env.Data = map[string]any{"truncated": true, "bytes": len(b), "hint": "payload exceeded 1 MiB; use the paginated app_* tools"}
	r.StructuredContent = env
	return r
}

// --- pagination -----------------------------------------------------------

// cursor encodes an integer offset; opaque to clients.
func parseCursor(c string) int {
	if c == "" {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimPrefix(c, "o"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func nextCursor(offset, got, limit int) string {
	if got < limit {
		return ""
	}
	return "o" + strconv.Itoa(offset+got)
}

func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// --- ui state ---------------------------------------------------------------

func (d *Daemon) toolUIState(ctx context.Context, t *toolCtx) (*protocol.ToolCallResult, error) {
	var a struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := t.bind(&a); err != nil {
		return nil, err
	}
	if a.Key == "" || len(a.Key) > 200 {
		return nil, userErrorf("key required (max 200 bytes)")
	}
	if len(a.Value) > 0 && string(a.Value) != "null" {
		if len(a.Value) > 64<<10 {
			return nil, userErrorf("value too large (max 64 KiB)")
		}
		if err := d.store.Exec(ctx, `INSERT INTO ui_state(key, value, updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, a.Key, string(a.Value), nowMS()); err != nil {
			return nil, err
		}
		return result("saved", "", t.Workspace, map[string]any{"key": a.Key, "saved": true}), nil
	}
	var v string
	err := d.store.DB().QueryRowContext(ctx, `SELECT value FROM ui_state WHERE key=?`, a.Key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return result("", "", t.Workspace, map[string]any{"key": a.Key}), nil
	}
	if err != nil {
		return nil, err
	}
	return result("", "", t.Workspace, map[string]any{"key": a.Key, "value": json.RawMessage(v)}), nil
}
