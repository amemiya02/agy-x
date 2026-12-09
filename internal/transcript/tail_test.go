package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTailFixtureFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	data := fixtureBytes(t)
	writeFile(t, path, data)
	steps, next, reset, skipped, err := Tail(Cursor{Path: path, LastStep: -1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if reset || skipped != 0 || len(steps) != 27 || next.Offset != int64(len(data)) || next.Size != int64(len(data)) ||
		next.LastStep != 26 || !next.CaughtUp() || next.Inode == "" || next.Path != path {
		t.Fatalf("steps %d reset %v skipped %d next %+v", len(steps), reset, skipped, next)
	}
	again, same, reset, skipped, err := Tail(next, 0)
	if err != nil || len(again) != 0 || reset || skipped != 0 || same != next {
		t.Fatalf("idle tail: %d steps, %+v, %v %d %v", len(again), same, reset, skipped, err)
	}
}

func TestTailPartialLastLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	b.user("first")
	b.planner("m", 10, 0, 5, "hello")
	b.system("sys")
	full := b.bytes()
	b.planner("m", 20, 10, 5, "the last step, written in two parts")
	last := b.bytes()[len(full):]
	cut := len(last) / 2
	writeFile(t, path, append(bytes.Clone(full), last[:cut]...))

	steps, next, reset, skipped, err := Tail(Cursor{Path: path, LastStep: -1}, 0)
	if err != nil || reset || skipped != 0 || len(steps) != 3 {
		t.Fatalf("steps %d reset %v skipped %d err %v", len(steps), reset, skipped, err)
	}
	if next.Offset != int64(len(full)) || next.Size != int64(len(full)+cut) || next.CaughtUp() || next.LastStep != 2 {
		t.Fatalf("cursor %+v", next)
	}
	// Still partial: nothing new, cursor unchanged apart from size.
	steps, next2, _, _, err := Tail(next, 0)
	if err != nil || len(steps) != 0 || next2.Offset != next.Offset {
		t.Fatalf("partial re-read: %d steps %+v %v", len(steps), next2, err)
	}
	appendFile(t, path, last[cut:])
	steps, next3, reset, skipped, err := Tail(next2, 0)
	if err != nil || reset || skipped != 0 || len(steps) != 1 || steps[0].Content != "the last step, written in two parts" || next3.LastStep != 3 || !next3.CaughtUp() {
		t.Fatalf("completion: %+v %+v %v", steps, next3, err)
	}
}

func TestTailBudgetDrainsBacklog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	for i := 0; i < 300; i++ {
		b.planner("m", i, i, 1, fmt.Sprintf("response %d %s", i, strings.Repeat("·", i%40)))
	}
	writeFile(t, path, b.bytes())
	const budget = 1024
	cur := Cursor{Path: path, LastStep: -1}
	var got []Step
	for !cur.CaughtUp() || cur.Size == 0 {
		steps, next, reset, skipped, err := Tail(cur, budget)
		if err != nil || reset || skipped != 0 {
			t.Fatalf("%v %v %d", err, reset, skipped)
		}
		if next.Offset-cur.Offset > budget {
			t.Fatalf("read %d bytes with a %d budget", next.Offset-cur.Offset, budget)
		}
		if next.Offset == cur.Offset {
			t.Fatal("no progress")
		}
		got = append(got, steps...)
		cur = next
	}
	if len(got) != 300 {
		t.Fatalf("got %d steps", len(got))
	}
	for i, s := range got {
		if s.Index != i {
			t.Fatalf("step %d has index %d", i, s.Index)
		}
	}
}

func TestTailTruncationResets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	for i := 0; i < 10; i++ {
		b.planner("m", 1, 1, 1, "long enough content to make the file grow")
	}
	writeFile(t, path, b.bytes())
	_, cur, _, _ := drain(t, Cursor{Path: path, LastStep: -1}, 0)
	id := cur.Inode

	nb := newBuilder()
	nb.user("restarted")
	nb.planner("m", 1, 1, 1, "x")
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, nb.bytes())
	steps, next, reset, _, err := Tail(cur, 0)
	if err != nil || !reset || len(steps) != 2 || steps[0].Type != TypeUserInput || next.LastStep != 1 || next.Inode != id {
		t.Fatalf("truncate: reset %v steps %d next %+v err %v", reset, len(steps), next, err)
	}
}

func TestTailRewriteInPlaceDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	b.user("a")
	b.planner("m", 1, 1, 1, "short")
	writeFile(t, path, b.bytes())
	_, cur, _, _ := drain(t, Cursor{Path: path, LastStep: -1}, 0)

	// Same file, rewritten with longer lines: the old offset now falls
	// inside a line.
	nb := newBuilder()
	nb.user(strings.Repeat("rewritten ", 23))
	nb.planner("m", 1, 1, 1, "z")
	if nb.bytes()[cur.Offset-1] == '\n' {
		t.Fatal("test precondition: the old offset must fall inside a rewritten line")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(nb.bytes()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	steps, _, reset, _, err := Tail(cur, 0)
	if err != nil || !reset || len(steps) != 2 {
		t.Fatalf("rewrite: reset %v steps %d err %v", reset, len(steps), err)
	}
}

func TestTailRotationNewInode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	b := newBuilder()
	for i := 0; i < 5; i++ {
		b.planner("m", 1, 1, 1, "before rotation")
	}
	writeFile(t, path, b.bytes())
	_, cur, _, _ := drain(t, Cursor{Path: path, LastStep: -1}, 0)
	oldID, err := FileIdentity(path)
	if err != nil || oldID != cur.Inode {
		t.Fatalf("identity %q vs cursor %q (%v)", oldID, cur.Inode, err)
	}
	appendFile(t, path, []byte(`{"step_index":5,"type":"GENERIC","content":"same file"}`+"\n"))
	if id, _ := FileIdentity(path); id != oldID {
		t.Fatal("identity must not change on append")
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	nb := newBuilder()
	nb.user("new conversation file, larger than the old one so size alone cannot tell")
	nb.planner("m", 1, 1, 1, strings.Repeat("new ", 200))
	writeFile(t, path, nb.bytes())
	newID, _ := FileIdentity(path)
	if newID == oldID {
		t.Fatal("rotated file must have a new identity")
	}
	steps, next, reset, _, err := Tail(cur, 0)
	if err != nil || !reset || len(steps) != 2 || next.Inode != newID || next.LastStep != 1 || steps[0].Type != TypeUserInput {
		t.Fatalf("rotation: reset %v steps %d next %+v err %v", reset, len(steps), next, err)
	}
}

func TestTailMalformedLinesSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	content := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","content":"ok"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE",`, // torn JSON
		``,
		`   `,
		`{"note":"not a step"}`,
		`[1,2,3]`,
		"\x00\x01binary",
		`{"step_index":2,"type":"GENERIC","content":"ok too"}`,
	}, "\n") + "\n"
	writeFile(t, path, []byte(content))
	steps, next, _, skipped, err := Tail(Cursor{Path: path, LastStep: -1}, 0)
	if err != nil || len(steps) != 2 || skipped != 4 || !next.CaughtUp() || next.LastStep != 2 {
		t.Fatalf("steps %d skipped %d next %+v err %v", len(steps), skipped, next, err)
	}
}

func TestTailVeryLongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	huge := strings.Repeat("ünïcödé-", 3<<20/10) // ~3.3 MiB of multibyte text
	b := newBuilder()
	b.user("before")
	b.emit(map[string]any{"source": SourceModel, "type": TypeGeneric, "content": huge})
	b.planner("m", 1, 1, 1, "after")
	writeFile(t, path, b.bytes())

	cur := Cursor{Path: path, LastStep: -1}
	steps, cur, _, _, err := Tail(cur, 1<<20)
	if err != nil || len(steps) != 1 || steps[0].Type != TypeUserInput {
		t.Fatalf("first call: %d steps %v", len(steps), err)
	}
	steps, cur, _, skipped, err := Tail(cur, 1<<20)
	if err != nil || skipped != 0 || len(steps) != 1 || steps[0].Content != huge || steps[0].RawBytes < len(huge) {
		t.Fatalf("long line: %d steps skipped %d err %v", len(steps), skipped, err)
	}
	steps, cur, _, _, err = Tail(cur, 1<<20)
	if err != nil || len(steps) != 1 || steps[0].Content != "after" || !cur.CaughtUp() {
		t.Fatalf("after long line: %d steps %+v %v", len(steps), cur, err)
	}
}

func TestTailLineBeyondMaxLineBytesSkipped(t *testing.T) {
	old := maxLineBytes
	maxLineBytes = 2 << 20
	defer func() { maxLineBytes = old }()

	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	b.emit(map[string]any{"source": SourceModel, "type": TypeGeneric, "content": strings.Repeat("y", 5<<20)})
	b.planner("m", 1, 1, 1, "survivor")
	writeFile(t, path, b.bytes())
	steps, cur, _, skipped := drain(t, Cursor{Path: path, LastStep: -1}, 1<<20)
	if skipped != 1 || len(steps) != 1 || steps[0].Content != "survivor" || !cur.CaughtUp() {
		t.Fatalf("steps %d skipped %d cur %+v", len(steps), skipped, cur)
	}
}

func TestTailLongLineStillBeingWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	b := newBuilder()
	b.emit(map[string]any{"source": SourceModel, "type": TypeGeneric, "content": strings.Repeat("z", 3<<20)})
	line := b.bytes()
	writeFile(t, path, line[:2<<20])
	steps, cur, _, skipped, err := Tail(Cursor{Path: path, LastStep: -1}, 512<<10)
	if err != nil || len(steps) != 0 || skipped != 0 || cur.Offset != 0 || cur.Size != 2<<20 {
		t.Fatalf("in-progress long line: %d %d %+v %v", len(steps), skipped, cur, err)
	}
	appendFile(t, path, line[2<<20:])
	steps, cur, _, _, err = Tail(cur, 512<<10)
	if err != nil || len(steps) != 1 || len(steps[0].Content) != 3<<20 || !cur.CaughtUp() {
		t.Fatalf("completed long line: %d %+v %v", len(steps), cur, err)
	}
}

func TestTailUTF8SplitAcrossWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	text := "naïve 日本語 emoji 🚀 done"
	line := []byte(`{"step_index":0,"type":"USER_INPUT","content":"` + text + `"}` + "\n")
	split := bytes.Index(line, []byte("🚀")) + 2 // inside the 4-byte rune
	writeFile(t, path, line[:split])
	steps, cur, _, _, err := Tail(Cursor{Path: path, LastStep: -1}, 0)
	if err != nil || len(steps) != 0 || cur.Offset != 0 {
		t.Fatalf("split rune: %d %+v %v", len(steps), cur, err)
	}
	appendFile(t, path, line[split:])
	steps, _, _, _, err = Tail(cur, 0)
	if err != nil || len(steps) != 1 || steps[0].Content != text {
		t.Fatalf("joined: %+v %v", steps, err)
	}
}

func TestTailMissingFileAndEmptyPath(t *testing.T) {
	cur := Cursor{Path: filepath.Join(t.TempDir(), "absent.jsonl"), LastStep: -1}
	_, next, _, _, err := Tail(cur, 0)
	if !errors.Is(err, fs.ErrNotExist) || next != cur {
		t.Fatalf("missing: %v %+v", err, next)
	}
	if _, err := FileIdentity(cur.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("identity of missing file: %v", err)
	}
	if _, _, _, _, err := Tail(Cursor{}, 0); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestTailEmptyFileAndBlankLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeFile(t, path, nil)
	steps, cur, reset, skipped, err := Tail(Cursor{Path: path, LastStep: -1}, 0)
	if err != nil || len(steps) != 0 || reset || skipped != 0 || cur.Size != 0 || !cur.CaughtUp() {
		t.Fatalf("empty: %+v %v", cur, err)
	}
	appendFile(t, path, []byte("\n\r\n  \n"))
	steps, cur, _, skipped, err = Tail(cur, 0)
	if err != nil || len(steps) != 0 || skipped != 0 || cur.Offset != 6 {
		t.Fatalf("blank lines: %d %d %+v %v", len(steps), skipped, cur, err)
	}
	// A cursor with a negative offset is treated as corrupt and restarts.
	_, cur, reset, _, err = Tail(Cursor{Path: path, Offset: -5}, 0)
	if err != nil || !reset || cur.Offset != 6 {
		t.Fatalf("negative offset: %v %+v %v", reset, cur, err)
	}
}

func TestFileIdentityFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	writeFile(t, path, []byte("x"))
	id, err := FileIdentity(path)
	if err != nil || !strings.Contains(id, ":") || len(id) < 3 {
		t.Fatalf("identity %q %v", id, err)
	}
	time.Sleep(time.Millisecond)
	again, _ := FileIdentity(path)
	if again != id {
		t.Fatalf("unstable identity %q vs %q", id, again)
	}
}
