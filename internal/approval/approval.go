// Package approval tracks sandbox escalations: a sandboxed command failed
// because of the sandbox (failed), the policy engine asked a human to retry
// it unsandboxed (requested), and the approved retry ran (consumed).
// Escalations are one-shot and expire after a TTL.
package approval

import (
	"sort"
	"sync"
	"time"
)

// State is the lifecycle state of an escalation.
type State string

// Escalation states.
const (
	StateFailed    State = "failed"    // sandboxed run failed because of the sandbox
	StateRequested State = "requested" // an unsandboxed retry was put to a human
	StateConsumed  State = "consumed"  // the approved retry ran (terminal)
	StateExpired   State = "expired"   // the TTL passed before it was used (terminal)
)

// DefaultTTL applies when NewTracker gets a non-positive TTL.
const DefaultTTL = 10 * time.Minute

// Record is one escalation.
type Record struct {
	ConversationID, Workspace, CommandHash, Command, Kind, Detail string
	State                                                         State
	ToolCallID                                                    string
	CreatedAt, UpdatedAt                                          time.Time
}

// Persister receives every state transition (audit trail). Optional.
type Persister interface{ SaveEscalation(Record) }

type key struct{ conv, hash string }

// Tracker holds escalations in memory. It is safe for concurrent use.
// Persister calls happen outside the tracker's lock, in transition order,
// so a Persister may call back into the Tracker.
type Tracker struct {
	ttl time.Duration
	p   Persister

	mu    sync.Mutex
	recs  map[key]*Record
	queue []Record

	pmu sync.Mutex // serializes persister delivery
}

// NewTracker returns a tracker whose pending escalations expire after ttl.
func NewTracker(ttl time.Duration, p Persister) *Tracker {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Tracker{ttl: ttl, p: p, recs: map[key]*Record{}}
}

// TTL returns the effective time-to-live of pending escalations.
func (t *Tracker) TTL() time.Duration { return t.ttl }

func pending(s State) bool { return s == StateFailed || s == StateRequested }

// emitLocked queues a transition for the persister; t.mu must be held.
func (t *Tracker) emitLocked(r *Record) {
	if t.p != nil {
		t.queue = append(t.queue, *r)
	}
}

// flush delivers queued transitions. Only one goroutine delivers at a time;
// others leave their items to it.
func (t *Tracker) flush() {
	if t.p == nil {
		return
	}
	for {
		if !t.pmu.TryLock() {
			return
		}
		t.mu.Lock()
		q := t.queue
		t.queue = nil
		t.mu.Unlock()
		for _, r := range q {
			t.p.SaveEscalation(r)
		}
		t.pmu.Unlock()
		t.mu.Lock()
		empty := len(t.queue) == 0
		t.mu.Unlock()
		if empty {
			return
		}
	}
}

// expiredLocked transitions a pending record past its TTL; t.mu held.
func (t *Tracker) expiredLocked(r *Record, now time.Time) bool {
	if pending(r.State) && now.Sub(r.UpdatedAt) > t.ttl {
		r.State = StateExpired
		r.UpdatedAt = now
		t.emitLocked(r)
		return true
	}
	return false
}

// ReportFailure records a sandbox failure (state failed), replacing any
// older record for the same conversation and command hash.
func (t *Tracker) ReportFailure(r Record) {
	if r.CommandHash == "" {
		return
	}
	now := r.UpdatedAt
	if now.IsZero() {
		now = time.Now()
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	r.State = StateFailed
	r.ToolCallID = ""
	t.mu.Lock()
	rec := r
	t.recs[key{r.ConversationID, r.CommandHash}] = &rec
	t.emitLocked(&rec)
	t.mu.Unlock()
	t.flush()
}

// Pending returns the failed or requested escalation for a command within
// the TTL.
func (t *Tracker) Pending(conv, hash string, now time.Time) (Record, bool) {
	t.mu.Lock()
	r, ok := t.recs[key{conv, hash}]
	if !ok || !pending(r.State) {
		t.mu.Unlock()
		return Record{}, false
	}
	if t.expiredLocked(r, now) {
		t.mu.Unlock()
		t.flush()
		return Record{}, false
	}
	out := *r
	t.mu.Unlock()
	return out, true
}

// MarkRequested records that the unsandboxed retry was put to a human as
// tool call toolCallID.
func (t *Tracker) MarkRequested(conv, hash, toolCallID string, now time.Time) {
	t.mu.Lock()
	r, ok := t.recs[key{conv, hash}]
	if !ok || !pending(r.State) {
		t.mu.Unlock()
		return
	}
	if !t.expiredLocked(r, now) {
		r.State = StateRequested
		r.ToolCallID = toolCallID
		r.UpdatedAt = now
		t.emitLocked(r)
	}
	t.mu.Unlock()
	t.flush()
}

// Complete consumes the escalation that was requested as toolCallID
// (PostToolUse of that call). After it, the same command is sandboxed again.
func (t *Tracker) Complete(conv, toolCallID string, now time.Time) {
	if toolCallID == "" {
		return
	}
	t.mu.Lock()
	for k, r := range t.recs {
		if k.conv != conv || r.ToolCallID != toolCallID || r.State != StateRequested {
			continue
		}
		r.State = StateConsumed
		r.UpdatedAt = now
		t.emitLocked(r)
	}
	t.mu.Unlock()
	t.flush()
}

// Sweep expires pending records past the TTL and drops terminal records
// (consumed or expired) older than the TTL. It returns how many records
// were removed.
func (t *Tracker) Sweep(now time.Time) int {
	removed := 0
	t.mu.Lock()
	for k, r := range t.recs {
		switch {
		case pending(r.State):
			if t.expiredLocked(r, now) {
				delete(t.recs, k)
				removed++
			}
		case now.Sub(r.UpdatedAt) > t.ttl:
			delete(t.recs, k)
			removed++
		}
	}
	t.mu.Unlock()
	t.flush()
	return removed
}

// Snapshot returns a copy of all records, oldest first.
func (t *Tracker) Snapshot() []Record {
	t.mu.Lock()
	out := make([]Record, 0, len(t.recs))
	for _, r := range t.recs {
		out = append(out, *r)
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].ConversationID != out[j].ConversationID {
			return out[i].ConversationID < out[j].ConversationID
		}
		return out[i].CommandHash < out[j].CommandHash
	})
	return out
}

// Restore loads previously persisted records (for example after a daemon
// restart). Only pending records are kept; a record never replaces a newer
// one for the same conversation and command. The persister is not called.
func (t *Tracker) Restore(records []Record) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range records {
		if r.CommandHash == "" || !pending(r.State) {
			continue
		}
		k := key{r.ConversationID, r.CommandHash}
		if cur, ok := t.recs[k]; ok && !cur.UpdatedAt.Before(r.UpdatedAt) {
			continue
		}
		rec := r
		t.recs[k] = &rec
	}
}
