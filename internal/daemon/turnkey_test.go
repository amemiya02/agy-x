package daemon

import (
	"testing"

	"github.com/amemiya02/agy-x/internal/protocol"
)

func TestBeginTurnKeys(t *testing.T) {
	r := newRegistry()
	r.observe(&protocol.HookInput{ConversationID: "c"}, protocol.EventSessionStart, "/ws")
	ip := func(v int) *int { return &v }
	steps := []struct {
		in    protocol.HookInput
		turn  int
		isNew bool
	}{
		{protocol.HookInput{InitialNumSteps: ip(3), InvocationNum: ip(0)}, 1, true},
		{protocol.HookInput{InitialNumSteps: ip(3), InvocationNum: ip(1)}, 1, false},
		{protocol.HookInput{InitialNumSteps: ip(9), InvocationNum: ip(0)}, 2, true},
		// Host without initialNumSteps: invocation counter drives turns.
		{protocol.HookInput{InvocationNum: ip(0)}, 3, true},
		{protocol.HookInput{InvocationNum: ip(1)}, 3, false},
		{protocol.HookInput{InvocationNum: ip(2)}, 3, false},
		{protocol.HookInput{InvocationNum: ip(0)}, 4, true},
		// Neither field: the user input text.
		{protocol.HookInput{LastUserInput: "a"}, 5, true},
		{protocol.HookInput{LastUserInput: "a"}, 5, false},
		{protocol.HookInput{LastUserInput: "b"}, 6, true},
	}
	for i, s := range steps {
		turn, isNew := r.beginTurn("c", turnKey(&s.in))
		if turn != s.turn || isNew != s.isNew {
			t.Fatalf("step %d: got (%d,%v) want (%d,%v)", i, turn, isNew, s.turn, s.isNew)
		}
	}
}
