package daemon

import (
	"testing"

	"github.com/amemiya02/agy-x/internal/vcs"
)

func TestCheckpointQueueCoalesces(t *testing.T) {
	var cq ckptQueues
	req := func(turn int, kind, label string) *ckptReq {
		return &ckptReq{ws: "/ws", turn: turn, kind: vcs.Kind(kind), label: label}
	}
	first, start := cq.enqueue("c", req(1, "stop", "end of turn 1"))
	if !start {
		t.Fatal("first request did not start the runner")
	}
	// The runner takes the first request: it is under way, nothing merges
	// into it.
	if r := cq.next("c"); r == nil || r.done != first.done {
		t.Fatalf("next = %+v", r)
	}
	// A burst of identical requests collapses into one pending snapshot.
	var pending *ckptReq
	for i := 0; i < 20; i++ {
		r, start := cq.enqueue("c", req(1, "stop", "end of turn 1"))
		if start {
			t.Fatal("runner started twice")
		}
		if pending == nil {
			pending = r
		} else if r != pending {
			t.Fatalf("request %d not merged", i)
		}
	}
	if pending == first {
		t.Fatal("merged into the snapshot already under way")
	}
	// A different kind or turn queues behind it, in order.
	turn2, _ := cq.enqueue("c", req(2, "turn", "turn 2"))
	if turn2 == pending {
		t.Fatal("different turn merged")
	}
	for _, want := range []*ckptReq{pending, turn2} {
		if r := cq.next("c"); r == nil || r.done != want.done {
			t.Fatalf("next = %+v, want %+v", r, want)
		}
	}
	if r := cq.next("c"); r != nil {
		t.Fatalf("drained queue returned %+v", r)
	}
	// After draining, a new request starts a new runner.
	if _, start := cq.enqueue("c", req(3, "turn", "turn 3")); !start {
		t.Fatal("runner not restarted after drain")
	}
	if rest := cq.abort("c"); len(rest) != 1 {
		t.Fatalf("abort returned %d requests", len(rest))
	}
	if _, start := cq.enqueue("c", req(3, "turn", "turn 3")); !start {
		t.Fatal("runner not restarted after abort")
	}
}
