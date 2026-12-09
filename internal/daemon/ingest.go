package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/transcript"
)

// Transcript ingestion. PostToolUse carries no tool output, so the daemon
// tails each conversation's transcript.jsonl (file identity + byte offset)
// into an in-memory ledger that powers X-Ray, compaction briefs, memory
// extraction and output recovery. The ledger is rebuilt from offset 0 after
// a daemon restart (step rows already persisted are not rewritten).

const (
	// Memory bounds (the daemon's RSS budget is 80 MB): a cold catch-up of
	// a long transcript holds at most one Tail chunk, one queued step batch
	// and the extraction buffer at a time.
	tailChunk       = 1 << 20 // bytes read per Tail call
	stepFlushBatch  = 256     // persisted step rows per transaction
	stepFlushBytes  = 2 << 20 // or this much raw transcript, whichever first
	pendingMaxSteps = 2000    // newest steps buffered for memory extraction
	pendingMaxBytes = 4 << 20

	kvReinject  = "transcript.reinjected:" // last CHECKPOINT step whose context was restored
	kvExtracted = "memory.extracted:"      // last step mined for memories
)

type stepTurn struct {
	step transcript.Step
	turn int
}

// convTail is one conversation's transcript state. Fields below sem are
// guarded by holding sem (a channel lock so hook paths can wait bounded).
type convTail struct {
	sem  chan struct{}
	conv string
	ws   string
	path string

	cursor       transcript.Cursor
	ledger       *transcript.Ledger
	loaded       bool
	savedStep    int // highest step index persisted to transcript_steps
	savedTurn    int // turns at or above this index are re-saved on change
	unsaved      []stepTurn
	unsavedBytes int
	pending      []transcript.Step // not yet mined for memories
	pendingBytes int
	extracted    int           // last step index mined for memories
	inflight     chan struct{} // closed when the last queued step batch is written
	checkpoints  []int         // CHECKPOINT (host compaction) step indexes
	handled      int           // last CHECKPOINT index whose context was restored
	baseline     bool          // first catch-up of a conversation unknown to agy-x
	readErr      string
	savedOffset  int64 // cursor last persisted
	savedInode   string

	flagMu  sync.Mutex
	running bool
	again   bool

	lastUse atomic.Int64
}

func (t *convTail) acquire(ctx context.Context) bool {
	select {
	case t.sem <- struct{}{}:
		t.lastUse.Store(time.Now().UnixMilli())
		return true
	case <-ctx.Done():
		return false
	}
}

func (t *convTail) release() { <-t.sem }

// pendingCompaction reports the newest host compaction not yet handled.
// Caller holds sem.
func (t *convTail) pendingCompaction() (int, bool) {
	if t.baseline || len(t.checkpoints) == 0 {
		return 0, false
	}
	last := t.checkpoints[len(t.checkpoints)-1]
	return last, last > t.handled
}

func (p *phase2) tail(conv string) *convTail {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tails[conv]
}

// tailFor returns (creating) the tail for a conversation with a transcript.
func (d *Daemon) tailFor(c conversation) *convTail {
	if c.Transcript == "" {
		return nil
	}
	p := &d.sub.phase2
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.tails[c.ID]
	if t != nil && t.path == c.Transcript {
		if c.Workspace != "" {
			t.ws = c.Workspace
		}
		return t
	}
	t = &convTail{
		sem:       make(chan struct{}, 1),
		conv:      c.ID,
		ws:        c.Workspace,
		path:      c.Transcript,
		savedStep: -1,
		extracted: -1,
		handled:   -1,
	}
	t.lastUse.Store(time.Now().UnixMilli())
	p.tails[c.ID] = t
	return t
}

// pruneTails drops ledgers unused for maxAge (rebuilt from disk on demand).
func (p *phase2) pruneTails(d *Daemon, now time.Time, maxAge time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, t := range p.tails {
		if now.Sub(time.UnixMilli(t.lastUse.Load())) < maxAge {
			continue
		}
		if c, ok := d.convs.get(id); ok && !c.Finalized && now.Sub(c.LastSeen) < maxAge {
			continue
		}
		// Only drop a tail nobody is using or about to use.
		t.flagMu.Lock()
		busy := t.running
		t.flagMu.Unlock()
		if busy {
			continue
		}
		select {
		case t.sem <- struct{}{}:
			delete(p.tails, id)
			<-t.sem
		default:
		}
	}
}

// ingestAsync schedules a background catch-up, coalescing bursts.
func (d *Daemon) ingestAsync(c conversation) {
	t := d.tailFor(c)
	if t == nil {
		return
	}
	t.flagMu.Lock()
	if t.running {
		t.again = true
		t.flagMu.Unlock()
		return
	}
	t.running = true
	t.flagMu.Unlock()
	d.goJob("transcript-ingest", func(ctx context.Context) {
		for {
			d.ingest(ctx, c, 30*time.Second)
			t.flagMu.Lock()
			if !t.again || ctx.Err() != nil {
				t.running = false
				t.flagMu.Unlock()
				return
			}
			t.again = false
			t.flagMu.Unlock()
		}
	})
}

// ingest reads new transcript lines for at most budget and reports whether
// the ledger reached the end of the file.
func (d *Daemon) ingest(ctx context.Context, c conversation, budget time.Duration) bool {
	t := d.tailFor(c)
	if t == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if !t.acquire(ctx) {
		return false
	}
	defer t.release()
	if !t.loaded {
		d.loadTailState(ctx, t)
	}
	caughtUp := false
	for ctx.Err() == nil {
		steps, next, reset, skipped, err := transcript.Tail(t.cursor, tailChunk)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				caughtUp = true
				break
			}
			if msg := err.Error(); msg != t.readErr {
				t.readErr = msg
				d.log.Warn("transcript read", "conversation", t.conv, "path", t.path, "err", err)
			}
			break
		}
		t.readErr = ""
		if reset {
			d.log.Info("transcript rotated or truncated; rebuilding ledger", "conversation", t.conv)
			t.resetLedger(d.workspaceConfig(t.ws).Config.Transcript)
		}
		if skipped > 0 {
			d.log.Debug("malformed transcript lines skipped", "conversation", t.conv, "count", skipped)
		}
		t.cursor = next
		if len(steps) > 0 {
			t.add(steps)
			if len(t.unsaved) >= stepFlushBatch || t.unsavedBytes >= stepFlushBytes {
				d.persistTail(ctx, t)
			}
		}
		if next.Offset >= next.Size {
			caughtUp = true
			break
		}
		if len(steps) == 0 {
			// Only a partial line remains.
			caughtUp = true
			break
		}
	}
	if caughtUp && t.baseline {
		// Compactions that happened before agy-x saw this conversation
		// are not ours to restore.
		t.baseline = false
		if n := len(t.checkpoints); n > 0 {
			t.handled = t.checkpoints[n-1]
			d.setKVAsync(kvReinject+t.conv, strconv.Itoa(t.handled))
		}
	}
	d.persistTail(ctx, t)
	return caughtUp
}

// loadTailState restores persisted progress. Caller holds sem.
func (d *Daemon) loadTailState(ctx context.Context, t *convTail) {
	t.loaded = true
	t.ledger = transcript.NewLedger(t.conv, d.workspaceConfig(t.ws).Config.Transcript)
	t.cursor = transcript.Cursor{Path: t.path, LastStep: -1}
	known := false
	if cur, ok, err := transcript.LoadCursor(d.store.DB(), t.path); err == nil && ok {
		t.savedStep = cur.LastStep
		known = true
	}
	if v, ok := d.getKV(ctx, kvReinject+t.conv); ok {
		t.handled = atoiDefault(v, -1)
		known = true
	}
	if v, ok := d.getKV(ctx, kvExtracted+t.conv); ok {
		t.extracted = atoiDefault(v, -1)
	} else if t.savedStep >= 0 {
		// Persisted steps predate extraction tracking: do not re-mine them.
		t.extracted = t.savedStep
	}
	t.baseline = !known
}

// resetLedger restarts after rotation/truncation. Caller holds sem.
func (t *convTail) resetLedger(cfg config.TranscriptConfig) {
	t.ledger = transcript.NewLedger(t.conv, cfg)
	t.savedStep, t.savedTurn = -1, 0
	t.unsaved, t.unsavedBytes = nil, 0
	t.pending, t.pendingBytes = nil, 0
	t.extracted = -1
	t.checkpoints = nil
	t.handled = -1
}

// add feeds steps to the ledger and the persistence/extraction buffers.
// Caller holds sem.
func (t *convTail) add(steps []transcript.Step) {
	t.ledger.Add(steps...)
	for _, s := range steps {
		if s.Type == transcript.TypeCheckpoint {
			t.checkpoints = append(t.checkpoints, s.Index)
			if len(t.checkpoints) > 64 {
				t.checkpoints = t.checkpoints[len(t.checkpoints)-64:]
			}
		}
		if s.Index > t.savedStep {
			t.unsaved = append(t.unsaved, stepTurn{step: s, turn: t.ledger.TurnOf(s.Index)})
			t.unsavedBytes += s.RawBytes
		}
		if s.Index > t.extracted {
			t.pending = append(t.pending, s)
			t.pendingBytes += s.RawBytes
		}
	}
	drop := 0
	for len(t.pending)-drop > pendingMaxSteps || (t.pendingBytes > pendingMaxBytes && len(t.pending)-drop > 1) {
		t.pendingBytes -= t.pending[drop].RawBytes
		drop++
	}
	if drop > 0 {
		// Shift in place and clear the tail: re-slicing would keep the
		// dropped steps' content reachable through the backing array.
		n := copy(t.pending, t.pending[drop:])
		clear(t.pending[n:])
		t.pending = t.pending[:n]
	}
}

// persistTail writes the cursor, buffered step rows and changed turns.
// At most one batch per conversation is queued: the next waits for the
// previous to commit (or for ctx, leaving the rows buffered for the next
// call), so a fast reader cannot park a whole transcript's content in the
// writer queue. Caller holds sem.
func (d *Daemon) persistTail(ctx context.Context, t *convTail) {
	cur := t.cursor
	conv := t.conv
	if len(t.unsaved) == 0 && cur.Offset == t.savedOffset && cur.Inode == t.savedInode {
		return
	}
	if t.inflight != nil {
		select {
		case <-t.inflight:
			t.inflight = nil
		case <-ctx.Done():
			return
		}
	}
	t.savedOffset, t.savedInode = cur.Offset, cur.Inode
	var batch []transcript.Step
	turnOf := map[int]int{}
	for _, st := range t.unsaved {
		batch = append(batch, st.step)
		turnOf[st.step.Index] = st.turn
		if st.step.Index > t.savedStep {
			t.savedStep = st.step.Index
		}
	}
	t.unsaved, t.unsavedBytes = nil, 0
	cur.LastStep = t.savedStep
	turns := t.ledger.Turns()
	from := 0
	for i, tr := range turns {
		if tr.Index >= t.savedTurn {
			from = i
			break
		}
		from = i + 1
	}
	changed := append([]transcript.Turn(nil), turns[from:]...)
	if n := len(turns); n > 0 {
		// The last turn keeps growing: re-save it next time too.
		t.savedTurn = turns[n-1].Index
	}
	done := make(chan struct{})
	t.inflight = done
	go func() {
		defer close(done)
		err := d.store.Write(context.Background(), func(tx *sql.Tx) error {
			if err := transcript.SaveCursor(tx, conv, cur); err != nil {
				return err
			}
			for i := 0; i < len(batch); i += stepFlushBatch {
				end := min(i+stepFlushBatch, len(batch))
				if err := transcript.SaveSteps(tx, conv, func(idx int) int { return turnOf[idx] }, batch[i:end]); err != nil {
					return err
				}
			}
			if len(changed) > 0 {
				return transcript.SaveTurns(tx, conv, changed)
			}
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrClosed) {
			d.log.Warn("persist transcript steps", "conversation", conv, "err", err)
		}
	}()
}

// --- kv helpers ------------------------------------------------------------------

func (d *Daemon) getKV(ctx context.Context, key string) (string, bool) {
	v, ok, err := d.store.GetKV(ctx, key)
	if err != nil {
		return "", false
	}
	return v, ok
}

func (d *Daemon) setKV(ctx context.Context, key, value string) {
	if err := d.store.SetKV(ctx, key, value); err != nil {
		d.log.Warn("kv write", "key", key, "err", err)
	}
}

func (d *Daemon) setKVAsync(key, value string) {
	now := store.Now()
	d.store.WriteAsync(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO kv(key, value, updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, now)
		return err
	})
}

func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// ledgerView runs fn with the conversation's ledger brought up to date
// (bounded by wait). It reports false when no transcript is known.
func (d *Daemon) ledgerView(ctx context.Context, c conversation, wait time.Duration, fn func(l *transcript.Ledger)) bool {
	if c.Transcript == "" {
		return false
	}
	d.ingest(ctx, c, wait)
	t := d.tailFor(c)
	if t == nil {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, wait+time.Second)
	defer cancel()
	if !t.acquire(lctx) {
		return false
	}
	defer t.release()
	if t.ledger == nil {
		return false
	}
	fn(t.ledger)
	return true
}
