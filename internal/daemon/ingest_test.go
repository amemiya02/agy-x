package daemon

import (
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/transcript"
)

// The extraction buffer keeps only the newest steps, and trimming releases
// the dropped steps (no references left in the backing array).
func TestTailPendingBounded(t *testing.T) {
	tail := &convTail{conv: "c", extracted: -1, savedStep: 1 << 30}
	tail.ledger = transcript.NewLedger("c", config.TranscriptConfig{})
	content := strings.Repeat("x", 1024)
	idx := 0
	for range 5 {
		batch := make([]transcript.Step, 1000)
		for i := range batch {
			batch[i] = transcript.Step{Index: idx, Type: transcript.TypeGeneric, Content: content, RawBytes: 1100}
			idx++
		}
		tail.add(batch)
	}
	if len(tail.pending) != pendingMaxSteps {
		t.Fatalf("pending = %d steps, want %d", len(tail.pending), pendingMaxSteps)
	}
	if first := tail.pending[0].Index; first != idx-pendingMaxSteps {
		t.Fatalf("oldest pending step %d, want %d", first, idx-pendingMaxSteps)
	}
	if tail.pendingBytes != pendingMaxSteps*1100 {
		t.Fatalf("pendingBytes = %d", tail.pendingBytes)
	}
	for i, s := range tail.pending[len(tail.pending):cap(tail.pending)] {
		if s.Content != "" {
			t.Fatalf("backing array slot %d still references dropped content", len(tail.pending)+i)
		}
	}

	// The byte bound applies too.
	big := &convTail{conv: "c", extracted: -1, savedStep: 1 << 30}
	big.ledger = transcript.NewLedger("c", config.TranscriptConfig{})
	for i := range 10 {
		big.add([]transcript.Step{{Index: i, Type: transcript.TypeGeneric, RawBytes: 1 << 20}})
	}
	if big.pendingBytes > pendingMaxBytes || len(big.pending) != pendingMaxBytes>>20 {
		t.Fatalf("byte bound: %d steps, %d bytes", len(big.pending), big.pendingBytes)
	}
}

func TestRSSBytesCurrent(t *testing.T) {
	rss := rssBytes()
	if rss == 0 {
		t.Skip("RSS not available on this platform")
	}
	if rss < 1<<20 || rss > 1<<40 {
		t.Fatalf("rssBytes = %d", rss)
	}
}

func TestPeakRSSBytes(t *testing.T) {
	// The current size first: the process may grow between the two reads,
	// and a high-water mark read later covers an earlier size.
	rss := rssBytes()
	peak := peakRSSBytes()
	if peak == 0 {
		t.Skip("peak RSS not available on this platform")
	}
	if peak < 1<<20 || peak > 1<<40 {
		t.Fatalf("peakRSSBytes = %d", peak)
	}
	// The kernel syncs per-thread RSS counters lazily, so allow a few pages.
	if runtime.GOOS == "linux" && peak+256<<10 < rss {
		t.Fatalf("VmHWM %d below VmRSS %d", peak, rss)
	}
}
