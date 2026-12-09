package daemon

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// conversation is the daemon's live view of one Antigravity conversation.
type conversation struct {
	ID            string
	Workspace     string
	Transcript    string
	Model         string
	Worktree      string // bound agy-x worktree path ("" = none)
	Turn          int
	TurnKey       string // turn boundary detector (initialNumSteps, else user input hash)
	LastUserInput string
	LastSeen      time.Time
	LastEvent     string
	Finalized     bool

	// turnCkpt is closed when the current turn's checkpoint finished.
	turnCkpt chan struct{}
	// lastCheckpoint is the newest checkpoint id of this conversation.
	lastCheckpoint string
	// turnStart is the checkpoint representing the state at the start of the
	// current turn (may be the previous turn's stop checkpoint when nothing
	// changed in between and the shadow deduplicated the snapshot).
	turnStart string
}

type registry struct {
	mu    sync.Mutex
	convs map[string]*conversation
}

func newRegistry() *registry { return &registry{convs: map[string]*conversation{}} }

// observe records a hook event and returns a snapshot plus whether the
// conversation is new to this daemon.
func (r *registry) observe(in *protocol.HookInput, ev protocol.Event, ws string) (conversation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := in.ConversationID
	if id == "" {
		id = "unknown"
	}
	c, ok := r.convs[id]
	if !ok {
		c = &conversation{ID: id}
		r.convs[id] = c
	}
	if ws != "" {
		c.Workspace = ws
	}
	if in.TranscriptPath != "" {
		c.Transcript = in.TranscriptPath
	}
	if in.ModelName != "" {
		c.Model = in.ModelName
	}
	if in.LastUserInput != "" {
		c.LastUserInput = in.LastUserInput
	}
	c.LastSeen = time.Now()
	c.LastEvent = string(ev)
	c.Finalized = false
	return *c, !ok
}

func (r *registry) get(id string) (conversation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.convs[id]
	if !ok {
		return conversation{}, false
	}
	return *c, true
}

// update mutates a conversation under the lock.
func (r *registry) update(id string, fn func(c *conversation)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.convs[id]; ok {
		fn(c)
	}
}

// beginTurn advances the turn counter when key changes and returns the new
// turn index and true; otherwise the current index and false.
func (r *registry) beginTurn(id string, key string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.convs[id]
	if !ok {
		return 0, false
	}
	if c.Turn > 0 && (key == "" || c.TurnKey == key) {
		return c.Turn, false
	}
	c.Turn++
	c.TurnKey = key
	return c.Turn, true
}

func (r *registry) activeCount(now time.Time, idle time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.convs {
		if !c.Finalized && now.Sub(c.LastSeen) < idle {
			n++
		}
	}
	return n
}

// idle returns non-finalized conversations silent for longer than idle.
func (r *registry) idle(now time.Time, idle time.Duration) []*conversation {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*conversation
	for _, c := range r.convs {
		if !c.Finalized && now.Sub(c.LastSeen) >= idle {
			cp := *c
			out = append(out, &cp)
		}
	}
	return out
}

// markFinalized flips the finalized flag once; false if already finalized.
func (r *registry) markFinalized(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.convs[id]
	if !ok || c.Finalized {
		return false
	}
	c.Finalized = true
	return true
}

// forget drops conversations finalized long ago (bounded memory).
func (r *registry) forget(now time.Time, after time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for id, c := range r.convs {
		if c.Finalized && now.Sub(c.LastSeen) > after {
			delete(r.convs, id)
			n++
		}
	}
	return n
}

func (r *registry) all() []conversation {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]conversation, 0, len(r.convs))
	for _, c := range r.convs {
		out = append(out, *c)
	}
	return out
}

// workspaceOf resolves the workspace root for a hook input.
func workspaceOf(in *protocol.HookInput) string {
	ws, err := paths.WorkspaceRoot(in.WorkspacePaths, in.Cwd)
	if err != nil {
		return ""
	}
	return ws
}

// persistConversation upserts the conversation row asynchronously.
func (d *Daemon) persistConversation(c conversation) {
	now := store.Now()
	d.store.WriteAsync(func(tx storeTx) error {
		_, err := tx.Exec(`INSERT INTO conversations(id, workspace_root, transcript_path, model, worktree, turn_index, last_user_input, started_at, last_seen_at, last_event)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET workspace_root=excluded.workspace_root, transcript_path=excluded.transcript_path,
  model=excluded.model, worktree=excluded.worktree, turn_index=excluded.turn_index, last_user_input=excluded.last_user_input,
  last_seen_at=excluded.last_seen_at, last_event=excluded.last_event, finalized_at=NULL`,
			c.ID, c.Workspace, c.Transcript, c.Model, c.Worktree, c.Turn, truncateRunes(c.LastUserInput, 2000), now, now, c.LastEvent)
		return err
	})
}

// restoreConversation loads persisted state (turn index, worktree binding)
// for a conversation first seen by this daemon process.
func (d *Daemon) restoreConversation(ctx context.Context, id string) {
	var turn int
	var worktree string
	err := d.store.DB().QueryRowContext(ctx, `SELECT turn_index, worktree FROM conversations WHERE id=?`, id).Scan(&turn, &worktree)
	if err != nil {
		return
	}
	d.convs.update(id, func(c *conversation) {
		if c.Turn < turn {
			c.Turn = turn
		}
		if c.Worktree == "" {
			c.Worktree = worktree
		}
	})
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// turnSeq makes invocation-0 turn keys unique within this daemon process.
var turnSeq atomic.Uint64

// turnKey identifies the execution a PreInvocation belongs to. The host's
// initialNumSteps (steps present when the execution started) changes on every
// new user turn. Without it, invocationNum 0 starts a turn and later
// invocations continue it (""); with neither, a changed user input does.
func turnKey(in *protocol.HookInput) string {
	switch {
	case in.InitialNumSteps != nil:
		return "s" + strconv.Itoa(*in.InitialNumSteps)
	case in.InvocationNum != nil && *in.InvocationNum == 0:
		// Every invocation 0 is a new turn: the key must be unique even for
		// events within one clock tick (wall clocks are µs-granular).
		return "i0:" + strconv.FormatUint(turnSeq.Add(1), 36)
	case in.InvocationNum != nil:
		return ""
	}
	return "u:" + textutil.ShortHash(in.LastUserInput)
}
