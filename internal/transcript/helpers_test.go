package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/store"
)

// native is a fixture path as Target and Paths report it: cleaned with the
// platform's separators (\work\shop\x.go on Windows).
func native(p string) string { return filepath.FromSlash(p) }

// builder writes synthetic transcripts in the host's encoding: snake_case
// keys, JSON-encoded tool-call argument values, "Created At"/"Completed At"
// headers on GENERIC outputs.
type builder struct {
	buf   bytes.Buffer
	idx   int
	clock time.Time
}

func newBuilder() *builder {
	return &builder{clock: time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)}
}

// tick advances the clock.
func (b *builder) tick(d time.Duration) *builder { b.clock = b.clock.Add(d); return b }

func (b *builder) emit(m map[string]any) int {
	m["step_index"] = b.idx
	if _, ok := m["created_at"]; !ok {
		m["created_at"] = b.clock.Format(time.RFC3339)
	}
	if _, ok := m["status"]; !ok {
		m["status"] = StatusDone
	}
	raw, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	b.buf.Write(raw)
	b.buf.WriteByte('\n')
	b.idx++
	return b.idx - 1
}

func (b *builder) user(text string) int {
	return b.emit(map[string]any{"source": SourceUser, "type": TypeUserInput, "content": "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"})
}

func (b *builder) system(text string) int {
	return b.emit(map[string]any{"source": SourceSystem, "type": TypeSystemMessage, "content": text})
}

type tcall struct {
	name string
	args map[string]any
}

func call(name string, kv ...any) tcall {
	args := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		args[kv[i].(string)] = kv[i+1]
	}
	return tcall{name: name, args: args}
}

func encodeArgs(args map[string]any) map[string]string {
	out := make(map[string]string, len(args))
	for k, v := range args {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		out[k] = string(raw)
	}
	return out
}

func (b *builder) planner(model string, in, cache, out int, content string, calls ...tcall) int {
	m := map[string]any{"source": SourceModel, "type": TypePlannerResponse, "model": model,
		"input_tokens": in, "cache_read_tokens": cache, "output_tokens": out}
	if content != "" {
		m["content"] = content
	}
	if len(calls) > 0 {
		var tcs []map[string]any
		for _, c := range calls {
			tcs = append(tcs, map[string]any{"name": c.name, "args": encodeArgs(c.args)})
		}
		m["tool_calls"] = tcs
	}
	return b.emit(m)
}

// output writes a GENERIC tool output that ran for d.
func (b *builder) output(d time.Duration, body string) int {
	return b.outputStatus(d, body, StatusDone)
}

func (b *builder) outputStatus(d time.Duration, body, status string) int {
	start := b.clock
	h := "Created At: " + start.Format(time.RFC3339) + "\n"
	if status != StatusRunning {
		h += "Completed At: " + start.Add(d).Format(time.RFC3339) + "\n"
	}
	return b.emit(map[string]any{"source": SourceModel, "type": TypeGeneric, "status": status, "content": h + body,
		"created_at": start.Format(time.RFC3339)})
}

func (b *builder) commandOutput(d time.Duration, exit int, out string) int {
	return b.output(d, fmt.Sprintf("Command exited with code %d.\n\nCommand output: \n%s", exit, out))
}

func (b *builder) bytes() []byte { return bytes.Clone(b.buf.Bytes()) }

func (b *builder) steps(t testing.TB) []Step {
	t.Helper()
	return parseAll(t, b.buf.Bytes())
}

func parseAll(t testing.TB, data []byte) []Step {
	t.Helper()
	var out []Step
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		s, err := ParseLine(line)
		if err != nil {
			t.Fatalf("parse %q: %v", clip(string(line), 200), err)
		}
		out = append(out, s)
	}
	return out
}

func fixtureBytes(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fixtureSteps(t testing.TB) []Step { return parseAll(t, fixtureBytes(t)) }

func fixtureLedger(t testing.TB) *Ledger {
	l := NewLedger("conv-fixture", config.TranscriptConfig{})
	l.Add(fixtureSteps(t)...)
	return l
}

func stepByIndex(t testing.TB, steps []Step, idx int) Step {
	t.Helper()
	for _, s := range steps {
		if s.Index == idx {
			return s
		}
	}
	t.Fatalf("no step %d", idx)
	return Step{}
}

func writeFile(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t testing.TB, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// drain tails path from cur until caught up.
func drain(t testing.TB, cur Cursor, maxBytes int64) ([]Step, Cursor, bool, int) {
	t.Helper()
	var all []Step
	resetSeen, skipped := false, 0
	for i := 0; ; i++ {
		steps, next, reset, sk, err := Tail(cur, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if next.Offset == cur.Offset && len(steps) == 0 && !next.CaughtUp() && !reset && sk == 0 {
			return all, next, resetSeen, skipped // partial line at the end
		}
		all = append(all, steps...)
		resetSeen = resetSeen || reset
		skipped += sk
		cur = next
		if cur.CaughtUp() {
			return all, cur, resetSeen, skipped
		}
		if i > 1_000_000 {
			t.Fatal("tail does not make progress")
		}
	}
}

func openStore(t testing.TB) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "agy-x.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// synthSession writes a realistic n-step conversation: a user turn every
// ~200 steps, responses with 1-3 tool calls (reads, edits, commands),
// outputs of 0.2-6 KiB with occasional host truncation, thinking, cache
// growth and a compaction every ~5000 steps.
func synthSession(n int, seed int64) []byte {
	rng := rand.New(rand.NewSource(seed))
	b := newBuilder()
	files := make([]string, 400)
	for i := range files {
		files[i] = fmt.Sprintf("/work/mono/pkg/mod%03d/file%02d.go", i/8, i%8)
	}
	cmds := []string{"go test ./...", "go vet ./...", "git status --short", "go build ./cmd/server", "make lint", "rg -n deprecated pkg"}
	prompt := 6000
	para := strings.Repeat("The handler validates the request, decodes the payload and stores the record. ", 4)
	b.system("<SYSTEM_MESSAGE>\nWorkspace /work/mono.\n</SYSTEM_MESSAGE>")
	for b.idx < n {
		if b.idx%200 == 1 || b.idx == 1 {
			b.tick(30 * time.Second).user(fmt.Sprintf("Continue with step %d of the migration: update the handlers in pkg/mod%03d and keep the API stable.", b.idx/200, rng.Intn(50)))
			continue
		}
		if b.idx%5000 == 4999 {
			b.tick(5 * time.Second).emit(map[string]any{"source": SourceSystem, "type": TypeCheckpoint, "input_tokens": 3000,
				"cache_read_tokens": prompt, "output_tokens": 6000, "content": "<summary>\n" + para + "\n<truncated 8000 bytes>\n</summary>",
				"truncated_fields": []string{"content"}})
			prompt = 12000
			continue
		}
		k := 1 + rng.Intn(3)
		var calls []tcall
		for j := 0; j < k; j++ {
			f := files[rng.Intn(len(files))]
			switch rng.Intn(4) {
			case 0, 1:
				calls = append(calls, call("read_file", "Path", f, "StartLine", 1+rng.Intn(50), "EndLine", 100+rng.Intn(200)))
			case 2:
				calls = append(calls, call("edit_file", "Path", f, "Target", "func old() {}", "Replacement", "func updated() error { return nil }"))
			default:
				calls = append(calls, call("run_command", "CommandLine", cmds[rng.Intn(len(cmds))], "Cwd", "/work/mono", "WaitMsBeforeAsync", 5000))
			}
		}
		prompt += 300 + rng.Intn(1500)
		cache := prompt - 200 - rng.Intn(400)
		if rng.Intn(40) == 0 {
			cache = 0
		}
		content := ""
		if rng.Intn(6) == 0 {
			content = "I will use the shared validator instead of the per-handler checks because it keeps the error format consistent."
		}
		b.tick(time.Duration(1+rng.Intn(6)) * time.Second)
		pr := map[string]any{"source": SourceModel, "type": TypePlannerResponse, "model": "gemini-test-pro",
			"input_tokens": prompt - cache, "cache_read_tokens": cache, "output_tokens": 50 + rng.Intn(800),
			"thinking": para[:100+rng.Intn(len(para)-100)]}
		if content != "" {
			pr["content"] = content
		}
		var tcs []map[string]any
		for _, c := range calls {
			tcs = append(tcs, map[string]any{"name": c.name, "args": encodeArgs(c.args)})
		}
		pr["tool_calls"] = tcs
		b.emit(pr)
		b.tick(time.Duration(1+rng.Intn(5)) * time.Second)
		for _, c := range calls {
			if b.idx >= n {
				break
			}
			size := 200 + rng.Intn(6000)
			body := strings.Repeat("x", size)
			switch c.name {
			case "read_file":
				body = "Showing lines 1-300 of 300\n" + strings.Repeat("12: \tif err := validate(req); err != nil {\n", size/40)
			case "run_command":
				exit := 0
				if rng.Intn(8) == 0 {
					exit = 1
					body = "--- FAIL: TestHandler (0.01s)\n    handler_test.go:42: unexpected status 500\nFAIL\n"
				}
				body = fmt.Sprintf("Command exited with code %d.\n\nCommand output: \n%s", exit, body)
			case "edit_file":
				body = "Applied 1 edit (1 replacement) to " + c.args["Path"].(string)
			}
			m := map[string]any{"source": SourceModel, "type": TypeGeneric,
				"content": "Created At: " + b.clock.Format(time.RFC3339) + "\nCompleted At: " + b.clock.Add(time.Duration(rng.Intn(3000))*time.Millisecond).Format(time.RFC3339) + "\n" + body}
			if full := m["content"].(string); size > 4000 && len(full) > 2000 {
				m["content"] = full[:2000] + fmt.Sprintf("\n<truncated %d bytes>\n", 10000+rng.Intn(40000)) + "FAIL\n"
				m["truncated_fields"] = []string{"content"}
			}
			b.emit(m)
		}
	}
	return b.bytes()
}
