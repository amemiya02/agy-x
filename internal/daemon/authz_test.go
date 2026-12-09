package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/state"
)

func TestAuthorizeConfinedPeers(t *testing.T) {
	l, err := paths.ResolveIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{log: slog.New(slog.NewTextHandler(io.Discard, nil)), layout: l}
	free := ipc.Peer{PID: 10}
	jail := ipc.Peer{PID: 11, Confined: true, Detail: "peer has no_new_privs"}
	call := func(name string) json.RawMessage {
		b, _ := json.Marshal(protocol.ToolCallParams{Name: name})
		return b
	}
	allowed := []struct {
		method string
		params json.RawMessage
	}{
		{protocol.MethodPing, nil},
		{protocol.MethodStatus, nil},
		{protocol.EventPreToolUse.Method(), nil},
		{protocol.MethodToolCall, call("x_checkpoint_list")},
		{protocol.MethodToolCall, call("x_policy_explain")},
	}
	for _, a := range allowed {
		if err := d.authorize(jail, a.method, a.params); err != nil {
			t.Errorf("confined %s %s refused: %v", a.method, a.params, err)
		}
	}
	refused := []struct {
		method string
		params json.RawMessage
	}{
		{protocol.MethodProfileSet, nil},
		{protocol.MethodShutdown, nil},
		{protocol.MethodSandboxReport, nil},
		{protocol.MethodCtlRewind, nil},
		{protocol.MethodToolCall, call("x_patch_apply")},
		{protocol.MethodToolCall, call("x_rewind")},
		{protocol.MethodToolCall, call("x_profile")},
		{protocol.MethodToolCall, call("app_profile_set")},
		{protocol.MethodToolCall, call("app_ui_state")},
		{protocol.MethodToolCall, json.RawMessage(`{bad json`)},
	}
	for _, r := range refused {
		err := d.authorize(jail, r.method, r.params)
		var rpcErr *protocol.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.CodeUnauthorized {
			t.Errorf("confined %s %s: %v", r.method, r.params, err)
		}
		if err := d.authorize(free, r.method, r.params); err != nil {
			t.Errorf("unconfined %s refused: %v", r.method, err)
		}
	}
	alerts, _ := state.Alerts(l.State, 100)
	if len(alerts) != len(refused) {
		t.Fatalf("alerts: %d, want %d", len(alerts), len(refused))
	}
}
