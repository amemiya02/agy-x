package transcript

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

const benchSteps = 50_000

// bench50k is a 50k-step synthetic transcript written once per test binary
// run and removed by TestMain.
var bench50k struct {
	once sync.Once
	dir  string
	path string
	size int64
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if bench50k.dir != "" {
		os.RemoveAll(bench50k.dir)
	}
	os.Exit(code)
}

func bench50kFile(tb testing.TB) (string, int64) {
	tb.Helper()
	bench50k.once.Do(func() {
		dir, err := os.MkdirTemp("", "agyx-transcript-bench-")
		if err != nil {
			bench50k.err = err
			return
		}
		bench50k.dir = dir
		data := synthSession(benchSteps, 1)
		bench50k.path = filepath.Join(dir, "transcript.jsonl")
		bench50k.size = int64(len(data))
		bench50k.err = os.WriteFile(bench50k.path, data, 0o600)
	})
	if bench50k.err != nil {
		tb.Fatal(bench50k.err)
	}
	return bench50k.path, bench50k.size
}

// ingestFile tails path to the end in daemon-sized calls, feeding a ledger.
func ingestFile(tb testing.TB, path string, budget int64) (*Ledger, int, int) {
	tb.Helper()
	l := NewLedger("conv-bench", config.TranscriptConfig{})
	cur := Cursor{Path: path, LastStep: -1}
	n, calls := 0, 0
	for {
		steps, next, _, skipped, err := Tail(cur, budget)
		if err != nil {
			tb.Fatal(err)
		}
		if skipped != 0 {
			tb.Fatalf("skipped %d lines", skipped)
		}
		calls++
		l.Add(steps...)
		n += len(steps)
		cur = next
		if cur.CaughtUp() {
			return l, n, calls
		}
	}
}

// retainedHeap is the live heap held by a ledger fed the whole file
// (measured after GC, with the ledger alive).
func retainedHeap(tb testing.TB, path string) (int64, *Ledger) {
	tb.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	l, _, _ := ingestFile(tb, path, 4<<20)
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(l)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc), l
}

// BenchmarkTailAdd50k measures a cold catch-up of a 50k-step (~70 MB)
// transcript: Tail in 4 MiB calls, every step added to a Ledger.
func BenchmarkTailAdd50k(b *testing.B) {
	path, size := bench50kFile(b)
	retained, _ := retainedHeap(b, path)
	b.SetBytes(size)
	b.ReportAllocs()
	b.ResetTimer()
	calls := 0
	for i := 0; i < b.N; i++ {
		_, n, c := ingestFile(b, path, 4<<20)
		if n != benchSteps {
			b.Fatalf("%d steps", n)
		}
		calls = c
	}
	b.StopTimer()
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*benchSteps), "ns/step")
	b.ReportMetric(float64(calls), "tail-calls/op")
	b.ReportMetric(float64(retained), "retained-B")
}

// BenchmarkTailIdle is the cost of a poll that finds nothing new.
func BenchmarkTailIdle(b *testing.B) {
	path, size := bench50kFile(b)
	cur := Cursor{Path: path, LastStep: benchSteps - 1, Offset: size, Size: size}
	var err error
	cur.Inode, err = FileIdentity(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		steps, next, reset, _, err := Tail(cur, 4<<20)
		if err != nil || reset || len(steps) != 0 || next != cur {
			b.Fatalf("idle tail: %d steps reset=%v err=%v", len(steps), reset, err)
		}
	}
}

var bench50kLedger struct {
	once sync.Once
	l    *Ledger
}

func ledger50k(b *testing.B) *Ledger {
	path, _ := bench50kFile(b)
	bench50kLedger.once.Do(func() { bench50kLedger.l, _, _ = ingestFile(b, path, 4<<20) })
	return bench50kLedger.l
}

func BenchmarkXRay50k(b *testing.B) {
	l := ledger50k(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := l.XRay(XRayOptions{MCPSchemas: []MCPSchemaCost{{Server: "github", Tools: 40, Bytes: 90_000}}})
		if r.Steps != benchSteps {
			b.Fatalf("%d steps", r.Steps)
		}
		_ = r.Text()
	}
}

func BenchmarkCompactBrief50k(b *testing.B) {
	l := ledger50k(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s := l.CompactBrief("validator handlers mod007"); len(s) > BriefCap {
			b.Fatal(len(s))
		}
	}
}

func BenchmarkToolOutputFor50k(b *testing.B) {
	l := ledger50k(b)
	// The newest retained read: a hit scans from the newest end.
	var args map[string]any
	for idx := l.LastStep(); idx >= 0; idx-- {
		if rec, ok := l.ToolAt(idx); ok && rec.Retained && rec.Name == "read_file" {
			args = map[string]any{"Path": rec.Target}
			break
		}
	}
	if args == nil {
		b.Fatal("no retained read")
	}
	b.Run("hit", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, ok := l.ToolOutputFor("read_file", args); !ok {
				b.Fatal("miss")
			}
		}
	})
	b.Run("miss", func(b *testing.B) {
		miss := map[string]any{"Path": "/nowhere/file.go"}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, ok := l.ToolOutputFor("read_file", miss); ok {
				b.Fatal("hit")
			}
		}
	})
}

// TestLedgerMemory50k bounds what a ledger retains for a long conversation
// (the daemon's whole RSS budget is 80 MB).
func TestLedgerMemory50k(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and ingests a ~70 MB transcript")
	}
	path, size := bench50kFile(t)
	retained, l := retainedHeap(t, path)
	const limit = 24 << 20
	t.Logf("50k steps, %d MB file: ledger retains %d bytes (%.1f MiB, %d B/step)",
		size>>20, retained, float64(retained)/(1<<20), retained/benchSteps)
	if retained > limit {
		t.Fatalf("ledger retains %d bytes, limit %d", retained, limit)
	}
	if l.Len() != benchSteps || l.LastStep() != benchSteps-1 {
		t.Fatalf("ledger has %d steps, last %d", l.Len(), l.LastStep())
	}
	r := l.XRay(XRayOptions{})
	if r.Steps != benchSteps || r.Totals.ToolOutputs == 0 || r.Totals.Compactions != len(r.Compactions) || len(r.Compactions) == 0 {
		t.Fatalf("report: steps %d outputs %d compactions %d", r.Steps, r.Totals.ToolOutputs, r.Totals.Compactions)
	}
	if text := r.Text(); len(text) == 0 {
		t.Fatal("empty report text")
	}
}
