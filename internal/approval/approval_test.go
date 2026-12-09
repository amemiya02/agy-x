package approval

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type recPersister struct {
	mu   sync.Mutex
	recs []Record
}

func (p *recPersister) SaveEscalation(r Record) {
	p.mu.Lock()
	p.recs = append(p.recs, r)
	p.mu.Unlock()
}

func (p *recPersister) states() []State {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]State, len(p.recs))
	for i, r := range p.recs {
		out[i] = r.State
	}
	return out
}

func (p *recPersister) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.recs)
}

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func failure(conv, hash string, at time.Time) Record {
	return Record{ConversationID: conv, Workspace: "/ws", CommandHash: hash, Command: "make", Kind: "fs_write",
		Detail: "/etc/x", CreatedAt: at, UpdatedAt: at}
}

func TestStateMachine(t *testing.T) {
	p := &recPersister{}
	tr := NewTracker(time.Minute, p)
	tr.ReportFailure(failure("c1", "h1", t0))

	r, ok := tr.Pending("c1", "h1", t0.Add(time.Second))
	if !ok || r.State != StateFailed || r.Kind != "fs_write" || r.Detail != "/etc/x" {
		t.Fatalf("pending after failure = %+v, %v", r, ok)
	}
	if _, ok := tr.Pending("c2", "h1", t0); ok {
		t.Fatal("escalation leaked to another conversation")
	}
	if _, ok := tr.Pending("c1", "other", t0); ok {
		t.Fatal("escalation leaked to another command")
	}

	tr.MarkRequested("c1", "h1", "call-1", t0.Add(2*time.Second))
	r, ok = tr.Pending("c1", "h1", t0.Add(3*time.Second))
	if !ok || r.State != StateRequested || r.ToolCallID != "call-1" {
		t.Fatalf("pending after request = %+v, %v", r, ok)
	}

	// Completing an unrelated tool call does nothing.
	tr.Complete("c1", "call-2", t0.Add(4*time.Second))
	tr.Complete("c2", "call-1", t0.Add(4*time.Second))
	if _, ok := tr.Pending("c1", "h1", t0.Add(4*time.Second)); !ok {
		t.Fatal("unrelated Complete consumed the escalation")
	}

	tr.Complete("c1", "call-1", t0.Add(5*time.Second))
	if _, ok := tr.Pending("c1", "h1", t0.Add(6*time.Second)); ok {
		t.Fatal("escalation is not one-shot")
	}
	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].State != StateConsumed {
		t.Fatalf("snapshot = %+v", snap)
	}
	// A consumed escalation cannot be requested again.
	tr.MarkRequested("c1", "h1", "call-3", t0.Add(7*time.Second))
	if tr.Snapshot()[0].State != StateConsumed {
		t.Fatal("MarkRequested revived a consumed escalation")
	}
	want := []State{StateFailed, StateRequested, StateConsumed}
	if got := p.states(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("persisted transitions = %v, want %v", got, want)
	}
	// A new failure of the same command starts a fresh cycle.
	tr.ReportFailure(failure("c1", "h1", t0.Add(8*time.Second)))
	if r, ok := tr.Pending("c1", "h1", t0.Add(9*time.Second)); !ok || r.State != StateFailed || r.ToolCallID != "" {
		t.Fatalf("pending after new failure = %+v, %v", r, ok)
	}
}

func TestReportFailureReplacesAndNormalizes(t *testing.T) {
	tr := NewTracker(time.Minute, nil)
	tr.ReportFailure(failure("c", "h", t0))
	tr.MarkRequested("c", "h", "call", t0.Add(time.Second))
	newer := failure("c", "h", t0.Add(2*time.Second))
	newer.Kind = "network"
	newer.State = StateConsumed // ignored: a report is always "failed"
	newer.ToolCallID = "bogus"
	tr.ReportFailure(newer)
	r, ok := tr.Pending("c", "h", t0.Add(3*time.Second))
	if !ok || r.Kind != "network" || r.State != StateFailed || r.ToolCallID != "" {
		t.Fatalf("got %+v, %v", r, ok)
	}
	if n := len(tr.Snapshot()); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}
	// Records without a command hash are ignored.
	tr.ReportFailure(Record{ConversationID: "c"})
	if n := len(tr.Snapshot()); n != 1 {
		t.Fatalf("records = %d after empty hash", n)
	}
	// Zero timestamps are filled in.
	tr.ReportFailure(Record{ConversationID: "z", CommandHash: "zz"})
	for _, r := range tr.Snapshot() {
		if r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() {
			t.Fatalf("zero timestamps in %+v", r)
		}
	}
}

func TestTTLExpiry(t *testing.T) {
	p := &recPersister{}
	tr := NewTracker(time.Minute, p)
	tr.ReportFailure(failure("c", "h", t0))
	if _, ok := tr.Pending("c", "h", t0.Add(time.Minute)); !ok {
		t.Fatal("expired exactly at the TTL; the TTL is inclusive")
	}
	if _, ok := tr.Pending("c", "h", t0.Add(time.Minute+time.Nanosecond)); ok {
		t.Fatal("pending after TTL")
	}
	if got := p.states(); fmt.Sprint(got) != fmt.Sprint([]State{StateFailed, StateExpired}) {
		t.Fatalf("transitions = %v", got)
	}
	// An expired escalation cannot be requested.
	tr.MarkRequested("c", "h", "call", t0.Add(2*time.Minute))
	if s := tr.Snapshot()[0].State; s != StateExpired {
		t.Fatalf("state = %s", s)
	}

	// The TTL counts from the last transition: a request refreshes it.
	tr.ReportFailure(failure("c", "h2", t0))
	tr.MarkRequested("c", "h2", "call", t0.Add(50*time.Second))
	if _, ok := tr.Pending("c", "h2", t0.Add(100*time.Second)); !ok {
		t.Fatal("requested escalation expired before its TTL")
	}
	// MarkRequested after the TTL expires instead of requesting.
	tr.ReportFailure(failure("c", "h3", t0))
	tr.MarkRequested("c", "h3", "call3", t0.Add(2*time.Minute))
	for _, r := range tr.Snapshot() {
		if r.CommandHash == "h3" && r.State != StateExpired {
			t.Fatalf("h3 state = %s", r.State)
		}
	}
}

func TestSweep(t *testing.T) {
	p := &recPersister{}
	tr := NewTracker(time.Minute, p)
	tr.ReportFailure(failure("c", "old", t0))
	tr.ReportFailure(failure("c", "fresh", t0.Add(90*time.Second)))
	tr.ReportFailure(failure("c", "used", t0))
	tr.MarkRequested("c", "used", "call", t0.Add(10*time.Second))
	tr.Complete("c", "call", t0.Add(20*time.Second))

	n := tr.Sweep(t0.Add(100 * time.Second))
	if n != 2 { // "old" expired, "used" consumed long ago
		t.Fatalf("Sweep removed %d, want 2", n)
	}
	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].CommandHash != "fresh" {
		t.Fatalf("snapshot after sweep = %+v", snap)
	}
	expired := 0
	p.mu.Lock()
	for _, r := range p.recs {
		if r.State == StateExpired && r.CommandHash == "old" {
			expired++
		}
	}
	p.mu.Unlock()
	if expired != 1 {
		t.Fatalf("expiry of swept record persisted %d times", expired)
	}
	if n := tr.Sweep(t0.Add(100 * time.Second)); n != 0 {
		t.Fatalf("second sweep removed %d", n)
	}
	if n := tr.Sweep(t0.Add(time.Hour)); n != 1 {
		t.Fatalf("late sweep removed %d", n)
	}
}

func TestDefaultTTL(t *testing.T) {
	if NewTracker(0, nil).TTL() != DefaultTTL || NewTracker(-time.Second, nil).TTL() != DefaultTTL {
		t.Fatal("non-positive TTL must fall back to DefaultTTL")
	}
}

func TestRestore(t *testing.T) {
	tr := NewTracker(time.Minute, nil)
	tr.ReportFailure(failure("c", "a", t0.Add(30*time.Second)))
	old := failure("c", "a", t0)
	consumed := failure("c", "b", t0)
	consumed.State = StateConsumed
	req := failure("c", "r", t0)
	req.State = StateRequested
	req.ToolCallID = "call"
	tr.Restore([]Record{old, consumed, req, {State: StateFailed}})
	snap := tr.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("restored %+v", snap)
	}
	if r, _ := tr.Pending("c", "a", t0.Add(40*time.Second)); !r.UpdatedAt.Equal(t0.Add(30 * time.Second)) {
		t.Fatal("Restore replaced a newer record")
	}
	tr.Complete("c", "call", t0.Add(time.Second))
	if _, ok := tr.Pending("c", "r", t0.Add(2*time.Second)); ok {
		t.Fatal("restored requested record was not consumable")
	}
}

// reentrantPersister calls back into the tracker from SaveEscalation.
type reentrantPersister struct {
	t     *Tracker
	calls int
}

func (p *reentrantPersister) SaveEscalation(r Record) {
	p.calls++
	p.t.Snapshot()
	p.t.Pending(r.ConversationID, r.CommandHash, r.UpdatedAt)
	if r.State == StateFailed && r.CommandHash == "first" {
		p.t.ReportFailure(failure(r.ConversationID, "second", r.UpdatedAt))
	}
}

func TestReentrantPersister(t *testing.T) {
	p := &reentrantPersister{}
	tr := NewTracker(time.Minute, p)
	p.t = tr
	done := make(chan struct{})
	go func() {
		tr.ReportFailure(failure("c", "first", t0))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock with a re-entrant persister")
	}
	if p.calls != 2 {
		t.Fatalf("persister calls = %d, want 2", p.calls)
	}
}

func TestConcurrency(t *testing.T) {
	p := &recPersister{}
	tr := NewTracker(time.Minute, p)
	const convs, cmds = 8, 25
	var wg sync.WaitGroup
	for c := 0; c < convs; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			conv := fmt.Sprintf("conv-%d", c)
			for i := 0; i < cmds; i++ {
				h := fmt.Sprintf("h%d", i)
				now := t0.Add(time.Duration(i) * time.Millisecond)
				tr.ReportFailure(failure(conv, h, now))
				if _, ok := tr.Pending(conv, h, now); !ok {
					t.Errorf("%s/%s not pending", conv, h)
				}
				call := fmt.Sprintf("%s-call-%d", conv, i)
				tr.MarkRequested(conv, h, call, now)
				tr.Complete(conv, call, now)
				if _, ok := tr.Pending(conv, h, now); ok {
					t.Errorf("%s/%s pending after Complete", conv, h)
				}
				tr.Snapshot()
			}
		}(c)
	}
	for k := 0; k < 4; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				tr.Sweep(t0)
			}
		}()
	}
	wg.Wait()
	if got, want := p.len(), convs*cmds*3; got != want {
		t.Fatalf("persisted %d transitions, want %d", got, want)
	}
	for _, r := range tr.Snapshot() {
		if r.State != StateConsumed {
			t.Fatalf("record %s/%s in state %s", r.ConversationID, r.CommandHash, r.State)
		}
	}
	// Per record, transitions reach the persister in order.
	p.mu.Lock()
	defer p.mu.Unlock()
	last := map[string]State{}
	order := map[State]int{StateFailed: 0, StateRequested: 1, StateConsumed: 2}
	for _, r := range p.recs {
		k := r.ConversationID + "/" + r.CommandHash
		if prev, ok := last[k]; ok && order[r.State] <= order[prev] {
			t.Fatalf("%s: %s persisted after %s", k, r.State, prev)
		}
		last[k] = r.State
	}
}
