package transcript

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/config"
)

// chaosSession is a multibyte-heavy transcript with two lines longer than
// the 1 MiB scan chunk.
func chaosSession(n int, seed int64, tag string) []byte {
	rng := rand.New(rand.NewSource(seed))
	words := []string{"café", "naïve", "中文字符", "日本語のテキスト", "🚀🔥", "ε = ½·mv²", "👩‍💻", "ascii", "Ünïcödé", "\t"}
	text := func(k int) string {
		var sb strings.Builder
		for i := 0; i < k; i++ {
			sb.WriteString(words[rng.Intn(len(words))])
			sb.WriteByte(' ')
		}
		return sb.String()
	}
	longAt := map[int]bool{n / 3: true, 2 * n / 3: true}
	b := newBuilder()
	b.system("<SYSTEM_MESSAGE>\nWorkspace /work/" + tag + "\n</SYSTEM_MESSAGE>")
	for b.idx < n {
		if rng.Intn(12) == 0 {
			b.tick(time.Minute).user(tag + ": " + text(1+rng.Intn(60)))
			continue
		}
		path := fmt.Sprintf("/work/%s/pkg/file%02d.go", tag, rng.Intn(30))
		cmd := fmt.Sprintf("go test ./pkg/%d/...", rng.Intn(5))
		content := ""
		if rng.Intn(3) == 0 {
			content = "We will use the " + text(3) + " approach because " + text(8)
		}
		b.tick(time.Second).planner("gemini-test-pro", 100+rng.Intn(900), rng.Intn(60000), 10+rng.Intn(400), content,
			call("read_file", "Path", path), call("run_command", "CommandLine", cmd, "Cwd", "/work/"+tag))
		body := text(rng.Intn(400))
		if longAt[b.idx] || longAt[b.idx-1] {
			body = strings.Repeat("长行🚀 "+text(20), 9000) // ~1.2 MiB on one line
		}
		b.tick(time.Second).output(time.Duration(rng.Intn(900))*time.Millisecond, body)
		b.commandOutput(time.Duration(rng.Intn(4000))*time.Millisecond, rng.Intn(3)/2, text(rng.Intn(200)))
	}
	return b.bytes()
}

// TestChaosTailRacingWriter tails a transcript while a writer appends it in
// random partial chunks (splitting lines and UTF-8 sequences), rotates it
// once to a new file, and a third goroutine queries the ledger throughout.
// Run with -race.
func TestChaosTailRacingWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	data1 := chaosSession(900, 1, "alpha")
	data2 := chaosSession(1300, 2, "beta")
	if len(data1) == len(data2) {
		t.Fatal("generated files must differ in size")
	}

	var (
		wrote1, wrote2 atomic.Bool
		midRune        atomic.Int64
		rotate         = make(chan struct{})
		stop           = make(chan struct{})
		wg             sync.WaitGroup
	)
	appendChunks := func(rng *rand.Rand, data []byte) error {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		for len(data) > 0 {
			var k int
			switch rng.Intn(4) {
			case 0:
				k = 1 + rng.Intn(3)
			case 1:
				k = 1 + rng.Intn(100)
			case 2:
				k = 1 + rng.Intn(8<<10)
			default:
				k = 1 + rng.Intn(64<<10)
			}
			k = min(k, len(data))
			if k < len(data) && !utf8.RuneStart(data[k]) {
				midRune.Add(1)
			}
			if _, err := f.Write(data[:k]); err != nil {
				f.Close()
				return err
			}
			data = data[k:]
			if rng.Intn(2) == 0 {
				time.Sleep(time.Duration(rng.Intn(400)) * time.Microsecond)
			}
		}
		return f.Close()
	}

	wg.Add(1)
	go func() { // writer
		defer wg.Done()
		rng := rand.New(rand.NewSource(42))
		if err := appendChunks(rng, data1); err != nil {
			t.Error(err)
			return
		}
		wrote1.Store(true)
		select {
		case <-rotate:
		case <-stop:
			return
		}
		// Rotate: the old file keeps its inode under another name, so the
		// new file cannot reuse it; the reader sees the path missing briefly.
		if err := os.Rename(path, path+".1"); err != nil {
			t.Error(err)
			return
		}
		if err := appendChunks(rng, data2); err != nil {
			t.Error(err)
			return
		}
		wrote2.Store(true)
	}()

	l := NewLedger("conv-chaos", config.TranscriptConfig{})
	wg.Add(1)
	var queries atomic.Int64
	go func() { // concurrent reader of the ledger
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			r := l.XRay(XRayOptions{TopN: 5})
			if txt := r.Text(); !utf8.ValidString(txt) {
				t.Error("invalid UTF-8 in X-Ray text")
			}
			l.ToolOutputFor("read_file", map[string]any{"Path": "/work/beta/pkg/file01.go"})
			if b := l.CompactBrief("file01 approach"); len(b) > BriefCap || !utf8.ValidString(b) {
				t.Errorf("brief %d bytes", len(b))
			}
			l.RecentErrors(3)
			l.TurnOf(l.LastStep())
			_ = l.Turns()
			queries.Add(1)
		}
	}()
	defer func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		wg.Wait()
	}()

	rng := rand.New(rand.NewSource(7))
	budgets := []int64{1, 512, 4 << 10, 4 << 10, 64 << 10, 64 << 10, 4 << 20}
	cur := Cursor{Path: path, LastStep: -1}
	var got, first []Step
	resets, calls, missing, partial := 0, 0, 0, 0
	rotated := false
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("no convergence: offset %d size %d, %d steps, %d resets", cur.Offset, cur.Size, len(got), resets)
		}
		steps, next, reset, skipped, err := Tail(cur, budgets[rng.Intn(len(budgets))])
		calls++
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && (rotated || cur.Inode == "") {
				missing++
				runtime.Gosched()
				continue
			}
			t.Fatal(err)
		}
		if skipped != 0 {
			t.Fatalf("skipped %d lines at offset %d", skipped, cur.Offset)
		}
		if reset {
			resets++
			first, got = got, nil
			l.Reset()
		}
		for _, s := range steps {
			if s.Index != len(got) {
				t.Fatalf("step %d arrived after %d steps", s.Index, len(got))
			}
			got = append(got, s)
		}
		l.Add(steps...)
		if next.Offset < cur.Offset && !reset {
			t.Fatalf("offset went back from %d to %d without a reset", cur.Offset, next.Offset)
		}
		if next.Offset < next.Size && next.Size-next.Offset < 512<<10 {
			partial++ // stopped before a line still being written
		}
		cur = next
		if !rotated && wrote1.Load() && cur.Offset == int64(len(data1)) {
			rotated = true
			close(rotate)
		}
		if rotated && resets == 1 && wrote2.Load() && cur.Offset == int64(len(data2)) {
			break
		}
		if len(steps) == 0 {
			runtime.Gosched()
		}
	}
	close(stop)
	wg.Wait()

	if resets != 1 {
		t.Fatalf("%d resets, want 1", resets)
	}
	if want := parseAll(t, data1); !reflect.DeepEqual(first, want) {
		t.Fatalf("first file: %d steps, want %d (or content differs)", len(first), len(want))
	}
	want := parseAll(t, data2)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("second file: %d steps, want %d (or content differs)", len(got), len(want))
	}
	if cur.LastStep != want[len(want)-1].Index || l.Len() != len(want) {
		t.Fatalf("cursor last step %d, ledger %d steps", cur.LastStep, l.Len())
	}

	// The incrementally fed ledger matches one built in a single batch.
	ref := NewLedger("conv-chaos", config.TranscriptConfig{})
	ref.Add(want...)
	if !reflect.DeepEqual(l.Turns(), ref.Turns()) {
		t.Error("turns differ from a batch-built ledger")
	}
	if a, b := l.XRay(XRayOptions{}).Text(), ref.XRay(XRayOptions{}).Text(); a != b {
		t.Errorf("X-Ray differs from a batch-built ledger:\n%s\n---\n%s", a, b)
	}
	if a, b := l.CompactBrief("approach"), ref.CompactBrief("approach"); a != b {
		t.Errorf("brief differs from a batch-built ledger:\n%s\n---\n%s", a, b)
	}
	if !reflect.DeepEqual(l.RecentErrors(0), ref.RecentErrors(0)) {
		t.Error("recent errors differ from a batch-built ledger")
	}
	if midRune.Load() == 0 || partial == 0 {
		t.Errorf("%d writes split a UTF-8 sequence, %d reads saw a partial line; the test lost its point", midRune.Load(), partial)
	}
	t.Logf("%d Tail calls (%d at a partial line, %d while rotating), %d writes split a rune, %d concurrent query rounds",
		calls, partial, missing, midRune.Load(), queries.Load())
}
