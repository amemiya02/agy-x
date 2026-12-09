package daemon

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/state"
	"github.com/amemiya02/agy-x/internal/tools"
)

// readOnlyTools are catalog tools a confined caller may still use.
var readOnlyTools = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range tools.Catalog() {
		if t.ReadOnly {
			m[t.Name] = true
		}
	}
	return m
}()

// authorize keeps commands running inside the agy-x sandbox away from the
// control plane. Where the OS sandbox cannot block the daemon endpoint
// (Linux Landlock without unix-socket scoping), a confined peer may only
// probe the daemon, run hook evaluations (they mutate nothing a caller
// controls) and call read-only tools. Everything that changes policy,
// approvals, files, memory or the daemon itself is refused.
func (d *Daemon) authorize(p ipc.Peer, method string, params json.RawMessage) error {
	if !p.Confined {
		return nil
	}
	switch {
	case method == protocol.MethodPing, method == protocol.MethodStatus:
		return nil
	case strings.HasPrefix(method, "hook."):
		return nil
	case method == protocol.MethodToolCall:
		var tc struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(params, &tc) == nil && readOnlyTools[tc.Name] {
			return nil
		}
		method += " " + tc.Name
	}
	d.log.Warn("refused control-plane request from a sandboxed process", "method", method, "pid", p.PID, "why", p.Detail)
	_ = state.AppendAlert(d.layout.State, state.Alert{At: time.Now().UnixMilli(), Source: "daemon",
		Message: "refused " + method + " from a process inside the agy-x sandbox (pid " + itoa(p.PID) + ")"})
	return protocol.Errorf(protocol.CodeUnauthorized,
		"agy-x: %s refused: the caller runs inside the agy-x sandbox, and sandboxed commands cannot change agy-x state", method)
}
