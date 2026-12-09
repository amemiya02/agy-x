package daemon

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/tools"
)

// MCP tool calls reach the daemon through the MCP server with no
// conversation id: the host does not pass one. The PreToolUse hook for the
// same call does carry it. attribution remembers, per agy-x tool, which
// conversation announced a call with which arguments, so tool.call can bind
// the call to the conversation that made it. Without this, a parent
// conversation and a subagent running at the same time in one workspace
// would be told apart only by "most recently seen", and a worktree could be
// bound to the wrong one.
type attribution struct {
	mu      sync.Mutex
	pending map[string][]pendingCall // tool name → announced calls, oldest first
}

type pendingCall struct {
	conv string
	args string // canonical argument hash
	at   time.Time
}

const (
	attribTTL     = 2 * time.Minute
	attribPerTool = 64
)

// agyxToolNames are every agy-x tool, longest first, so a namespaced host
// name resolves to the most specific catalog name; agyxAppOnly marks the
// ones only agy-x's own views may call.
var agyxToolNames, agyxAppOnly = func() ([]string, map[string]bool) {
	var names []string
	appOnly := map[string]bool{}
	for _, t := range tools.Catalog() {
		names = append(names, t.Name)
		if t.AppOnly() {
			appOnly[t.Name] = true
		}
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	return names, appOnly
}()

// agyxToolCall reports the agy-x tool a host tool call invokes, its
// arguments, and whether the call names the agy-x server explicitly. Hosts
// name MCP calls either through a dispatcher ("mcp_tool" with
// ServerName/ToolName/Arguments) or with a namespaced tool name such as
// "agy-x_core_x_worktree_create" or "mcp__agy-x__x_worktree_create".
func agyxToolCall(tc *protocol.ToolCall) (name string, args any, ours bool, ok bool) {
	if tc == nil {
		return "", nil, false, false
	}
	name, args = tc.Name, any(tc.Args)
	server := ""
	if strings.Contains(strings.ToLower(name), "mcp") {
		// A dispatcher names the inner tool with ToolName, or with Tool/Name
		// next to a server argument. A namespaced agy-x tool's own "name"
		// argument (x_worktree_diff) is not a dispatcher field.
		server = normArgString(tc.Args, "servername", "server", "mcpserver", "mcpservername")
		inner := normArgString(tc.Args, "toolname", "mcptoolname")
		if inner == "" && server != "" {
			inner = normArgString(tc.Args, "tool", "name")
		}
		if inner != "" {
			name = inner
			args = innerArguments(tc.Args)
		} else {
			server = ""
		}
	}
	n := strings.ToLower(strings.TrimSpace(name))
	full := n
	if i := strings.LastIndexAny(n, ":/"); i >= 0 {
		n = n[i+1:]
	}
	n = strings.ReplaceAll(n, "-", "_")
	for _, t := range agyxToolNames {
		if n == t || strings.HasSuffix(n, "_"+t) {
			id := server
			if id == "" {
				id = strings.TrimSuffix(full, t)
			}
			return t, args, isAgyxServer(id), true
		}
	}
	return "", nil, false, false
}

// isAgyxServer reports whether an MCP server name (or a tool-name prefix
// such as "mcp__agy-x__") identifies agy-x.
func isAgyxServer(s string) bool {
	return strings.Contains(normArgKey(s), "agyx")
}

// normArgString finds a string argument by key, ignoring case, "_" and "-"
// (hosts spell dispatcher keys ToolName, tool_name or toolName).
func normArgString(args map[string]any, keys ...string) string {
	for _, want := range keys {
		for k, v := range args {
			if normArgKey(k) == want {
				if s, ok := v.(string); ok && s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func normArgKey(k string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
}

// innerArguments extracts a dispatcher call's tool arguments, which hosts
// pass as an object or as a JSON-encoded string.
func innerArguments(args map[string]any) any {
	for k, v := range args {
		switch normArgKey(k) {
		case "arguments", "toolarguments", "toolargs", "args", "input", "params", "parameters":
			if s, ok := v.(string); ok {
				var parsed any
				if json.Unmarshal([]byte(s), &parsed) == nil {
					return parsed
				}
			}
			return v
		}
	}
	return map[string]any{}
}

// argsKey hashes arguments canonically: encoding/json sorts object keys, so
// the hook's decoded map and the MCP server's raw JSON hash alike. An empty
// object and no arguments are the same call.
func argsKey(v any) string {
	if raw, ok := v.(json.RawMessage); ok {
		var parsed any
		if len(raw) == 0 || json.Unmarshal(raw, &parsed) != nil {
			parsed = nil
		}
		v = parsed
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		v = nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return textutil.ShortHash(string(b))
}

// note records that conv is about to call tool with args.
func (a *attribution) note(conv, tool string, args any, now time.Time) {
	if conv == "" || tool == "" {
		return
	}
	key := argsKey(args)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending == nil {
		a.pending = map[string][]pendingCall{}
	}
	q := prunePending(a.pending[tool], now)
	if len(q) >= attribPerTool {
		q = q[len(q)-attribPerTool+1:]
	}
	a.pending[tool] = append(q, pendingCall{conv: conv, args: key, at: now})
}

// claim returns the conversation that announced this call and forgets the
// announcement. An exact argument match wins (oldest first). Without one, a
// single live announcement for the tool is taken, since hosts may normalise
// arguments before sending them. Several candidates with no exact match are
// ambiguous, and claim reports none rather than guess.
func (a *attribution) claim(tool string, args json.RawMessage, now time.Time) (string, bool) {
	key := argsKey(args)
	a.mu.Lock()
	defer a.mu.Unlock()
	q := prunePending(a.pending[tool], now)
	defer func() {
		if len(q) == 0 {
			delete(a.pending, tool)
		} else {
			a.pending[tool] = q
		}
	}()
	for i, p := range q {
		if p.args == key {
			q = append(q[:i:i], q[i+1:]...)
			return p.conv, true
		}
	}
	if len(q) == 1 {
		conv := q[0].conv
		q = nil
		return conv, true
	}
	return "", false
}

func prunePending(q []pendingCall, now time.Time) []pendingCall {
	i := 0
	for i < len(q) && now.Sub(q[i].at) > attribTTL {
		i++
	}
	if i == 0 {
		return q
	}
	return append([]pendingCall(nil), q[i:]...)
}

// callerConversation picks the conversation a tool.call belongs to. A model
// call is matched to the PreToolUse announcement that preceded it; app and
// ctl calls, and model calls with no announcement, fall back to the most
// recently active conversation in the workspace.
func (d *Daemon) callerConversation(p protocol.ToolCallParams, ws string) (conversation, bool) {
	if p.Client == "model" || p.Client == "" {
		if id, ok := d.attrib.claim(p.Name, p.Arguments, time.Now()); ok {
			if c, ok := d.convs.get(id); ok && (ws == "" || c.Workspace == ws || paths.IsWithin(ws, c.Workspace) || paths.IsWithin(c.Workspace, ws)) {
				return c, true
			}
		}
	}
	if ws == "" {
		return conversation{}, false
	}
	return d.recentConversation(ws)
}
