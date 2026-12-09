package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseFixtureEveryStepType(t *testing.T) {
	data := fixtureBytes(t)
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	types := map[string]int{}
	var steps []Step
	for i, line := range lines {
		s, err := ParseLine(line)
		if err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if s.Index != i || s.RawBytes != len(line) {
			t.Fatalf("line %d: index %d rawBytes %d (len %d)", i, s.Index, s.RawBytes, len(line))
		}
		if s.CreatedAt.IsZero() || s.CreatedAt.Location() != time.UTC {
			t.Fatalf("line %d: created_at %v", i, s.CreatedAt)
		}
		types[s.Type]++
		steps = append(steps, s)
	}
	for _, typ := range []string{TypeUserInput, TypePlannerResponse, TypeGeneric, TypeSystemMessage, TypeCheckpoint, TypeErrorMessage} {
		if types[typ] == 0 {
			t.Fatalf("fixture lacks %s: %v", typ, types)
		}
	}

	user := stepByIndex(t, steps, 1)
	if user.Source != SourceUser || len(user.Media) != 1 || user.Media[0].MimeType != "image/png" {
		t.Fatalf("user step: %+v", user)
	}
	if got := UserText(user.Content); got != "Fix the failing TestInvoiceTotals in internal/billing and keep the rounding rules unchanged." {
		t.Fatalf("UserText = %q", got)
	}

	pr := stepByIndex(t, steps, 2)
	if pr.Model != "gemini-test-pro" || pr.InputTokens != 5210 || pr.CacheReadTokens != 0 || pr.OutputTokens != 310 || pr.PromptTokens() != 5210 {
		t.Fatalf("planner tokens: %+v", pr)
	}
	if pr.Thinking == "" || len(pr.ToolCalls) != 3 {
		t.Fatalf("planner: thinking %q calls %d", pr.Thinking, len(pr.ToolCalls))
	}
	read := pr.ToolCalls[1]
	if read.Name != "read_file" || read.Args["Path"] != "/work/shop/internal/billing/invoice.go" || read.Args["StartLine"] != float64(1) || read.Args["EndLine"] != float64(120) {
		t.Fatalf("read_file args not decoded: %#v", read.Args)
	}
	cmd := pr.ToolCalls[2]
	if cmd.Args["CommandLine"] != "go test ./internal/billing/..." || cmd.Target() != "go test ./internal/billing/..." || cmd.Class() != "command" {
		t.Fatalf("run_command: %#v target %q", cmd.Args, cmd.Target())
	}
	if read.Target() != native("/work/shop/internal/billing/invoice.go") || read.Class() != "read" {
		t.Fatalf("read target %q class %q", read.Target(), read.Class())
	}

	plan := stepByIndex(t, steps, 13).ToolCalls[0]
	if list, ok := plan.Args["steps"].([]any); !ok || len(list) != 3 {
		t.Fatalf("update_steps steps should decode to a list: %#v", plan.Args["steps"])
	}

	failing := stepByIndex(t, steps, 15)
	if !failing.Truncated("content") || failing.ContentElided != 18342 || failing.ContentBytes() != len(failing.Content)+18342 {
		t.Fatalf("truncated content: elided %d", failing.ContentElided)
	}
	if !failing.Failed() {
		t.Fatal("exit 1 output must be Failed")
	}

	errStep := stepByIndex(t, steps, 17)
	if errStep.Type != TypeErrorMessage || !strings.Contains(errStep.Error, "RESOURCE_EXHAUSTED") || !errStep.Failed() {
		t.Fatalf("error step: %+v", errStep)
	}

	ck := stepByIndex(t, steps, 18)
	if ck.ContentElided != 9120 || ck.InputTokens != 2300 || ck.CacheReadTokens != 6100 || ck.OutputTokens != 900 {
		t.Fatalf("checkpoint: %+v", ck)
	}

	write := stepByIndex(t, steps, 19)
	if write.ArgsElided != 28013 {
		t.Fatalf("args elided %d", write.ArgsElided)
	}
	content, _ := write.ToolCalls[1].Args["Content"].(string)
	if !strings.HasPrefix(content, "package api\n\n// generated fixture\n") || !strings.HasSuffix(content, "\n<truncated 28013 bytes>") {
		t.Fatalf("truncated arg not decoded to head+marker: %q…%q", clip(content, 40), content[max(0, len(content)-40):])
	}
	if write.ToolCalls[1].Args["Overwrite"] != true {
		t.Fatalf("plain JSON literal arg: %#v", write.ToolCalls[1].Args["Overwrite"])
	}

	running := stepByIndex(t, steps, 23)
	if running.Status != StatusRunning || running.Failed() {
		t.Fatalf("running step: %+v", running)
	}
}

func TestParseLineNumericStringsAndTimestamps(t *testing.T) {
	want := time.Date(2026, 11, 3, 9, 15, 0, 0, time.UTC)
	sec := want.Unix()
	cases := []struct {
		name, created string
		want          time.Time
	}{
		{"rfc3339 utc", `"2026-11-03T09:15:00Z"`, want},
		{"rfc3339 offset", `"2026-11-03T10:15:00+01:00"`, want},
		{"rfc3339 nano", `"2026-11-03T09:15:00.250Z"`, want.Add(250 * time.Millisecond)},
		{"space separated", `"2026-11-03 09:15:00"`, want},
		{"no zone", `"2026-11-03T09:15:00"`, want},
		{"epoch seconds", fmt.Sprint(sec), want},
		{"epoch seconds fraction", fmt.Sprint(sec) + ".5", want.Add(500 * time.Millisecond)},
		{"epoch millis", fmt.Sprint(sec * 1000), want},
		{"epoch micros", fmt.Sprint(sec * 1_000_000), want},
		{"epoch nanos", fmt.Sprint(sec * 1_000_000_000), want},
		{"epoch string", fmt.Sprintf(`"%d"`, sec*1000), want},
		{"proto object", fmt.Sprintf(`{"seconds":"%d","nanos":0}`, sec), want},
		{"garbage", `"yesterday"`, time.Time{}},
		{"null", `null`, time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := `{"step_index":"7","type":"PLANNER_RESPONSE","created_at":` + c.created +
				`,"input_tokens":"1200","cache_read_tokens":3400.0,"output_tokens":" 56 ","extra":{"x":[1,2]}}`
			s, err := ParseLine([]byte(line))
			if err != nil {
				t.Fatal(err)
			}
			if s.Index != 7 || s.InputTokens != 1200 || s.CacheReadTokens != 3400 || s.OutputTokens != 56 {
				t.Fatalf("numbers: %+v", s)
			}
			if !s.CreatedAt.Equal(c.want) {
				t.Fatalf("created_at = %v, want %v", s.CreatedAt, c.want)
			}
		})
	}
}

func TestParseLineRejects(t *testing.T) {
	for _, line := range []string{"", "   ", "\r", `[1,2]`, `"text"`, `42`, `{"step_index":`, `{"type":"GENERIC"}`,
		`{"step_index":1}`, `{"step_index":"x","type":"GENERIC"}`, `{"step_index":null,"type":"GENERIC"}`, `not json`} {
		if _, err := ParseLine([]byte(line)); err == nil {
			t.Fatalf("ParseLine(%q) accepted", line)
		}
	}
	_, err := ParseLine([]byte(`{"type":"GENERIC","content":"x"}`))
	if !errors.Is(err, ErrNotStep) {
		t.Fatalf("missing index: %v", err)
	}
}

func TestParseLineToleratesOddFieldTypes(t *testing.T) {
	s, err := ParseLine([]byte("\xef\xbb\xbf" + `{"step_index":3,"type":"GENERIC","status":"DONE","content":42,"error":{"code":13,"message":"boom"},"truncated_fields":"content","media":[{"mime_type":"image/png"}]}` + "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Index != 3 || s.Content != "" || s.Error != `{"code":13,"message":"boom"}` || len(s.Media) != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestParseLineArgsVariants(t *testing.T) {
	cases := []struct {
		name, args string
		check      func(map[string]any) bool
	}{
		{"native values", `{"Path":"/a/b.go","StartLine":3,"Recursive":true}`, func(a map[string]any) bool {
			return a["Path"] == "/a/b.go" && a["StartLine"] == float64(3) && a["Recursive"] == true
		}},
		{"encoded values", `{"Path":"\"/a/b.go\"","StartLine":"3","Edits":"[{\"Path\":\"/a/c.go\"}]"}`, func(a map[string]any) bool {
			e, ok := a["Edits"].([]any)
			return a["Path"] == "/a/b.go" && a["StartLine"] == float64(3) && ok && len(e) == 1
		}},
		{"args as string", `"{\"CommandLine\":\"\\\"ls -la\\\"\"}"`, func(a map[string]any) bool { return a["CommandLine"] == "ls -la" }},
		{"plain non-json string", `{"Query":"where is main"}`, func(a map[string]any) bool { return a["Query"] == "where is main" }},
		{"null args", `null`, func(a map[string]any) bool { return a == nil }},
		{"array args", `[1]`, func(a map[string]any) bool { return a == nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := ParseLine([]byte(`{"step_index":1,"type":"PLANNER_RESPONSE","tool_calls":[{"name":"x","args":` + c.args + `}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if !c.check(s.ToolCalls[0].Args) {
				t.Fatalf("args %#v", s.ToolCalls[0].Args)
			}
		})
	}

	// Truncated values: a string cut inside an escape sequence and a JSON
	// array that can no longer be decoded.
	line := `{"step_index":2,"type":"PLANNER_RESPONSE","truncated_fields":["tool_calls"],"tool_calls":[{"name":"edit_file","args":{` +
		`"Replacement":"\"caf\\u00e9 \\u00e\n<truncated 120 bytes>",` +
		`"Edits":"[{\"Path\":\"/a.go\",\"Tar\n<truncated 4000 bytes>"}}]}`
	s, err := ParseLine([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if s.ArgsElided != 4120 {
		t.Fatalf("elided %d", s.ArgsElided)
	}
	rep := s.ToolCalls[0].Args["Replacement"].(string)
	if rep != "café \n<truncated 120 bytes>" || !utf8.ValidString(rep) {
		t.Fatalf("replacement %q", rep)
	}
	if edits := s.ToolCalls[0].Args["Edits"].(string); !strings.HasPrefix(edits, `[{"Path":"/a.go"`) || !strings.HasSuffix(edits, "<truncated 4000 bytes>") {
		t.Fatalf("edits %q", edits)
	}
	// Without truncated_fields a marker-looking value is left alone.
	s, err = ParseLine([]byte(`{"step_index":3,"type":"PLANNER_RESPONSE","tool_calls":[{"name":"write_file","args":{"Content":"\"see <truncated 5 bytes> marker\""}}]}`))
	if err != nil || s.ArgsElided != 0 || s.ToolCalls[0].Args["Content"] != "see <truncated 5 bytes> marker" {
		t.Fatalf("untruncated marker text: %v %+v", err, s.ToolCalls)
	}
}

func TestParseToolOutput(t *testing.T) {
	two := "Created At: 2026-11-03T10:15:07+01:00\nCompleted At: 2026-11-03T10:15:09+01:00\nCreated At: 2026-11-03T10:15:07+01:00\nCompleted At: 2026-11-03T10:15:11+01:00\n" +
		"Command exited with code 2.\n\nCommand output: \nboom\n"
	o := ParseToolOutput(two)
	if o.Duration() != 4*time.Second || o.ExitCode == nil || *o.ExitCode != 2 || !strings.HasPrefix(o.Body, "Command exited with code 2.") {
		t.Fatalf("%+v", o)
	}
	o = ParseToolOutput("Created At: 2026-11-03T10:15:07Z\nTask Description: go test\n")
	if o.CreatedAt.IsZero() || !o.CompletedAt.IsZero() || o.Duration() != 0 || o.ExitCode != nil || o.Body != "Task Description: go test\n" {
		t.Fatalf("running: %+v", o)
	}
	o = ParseToolOutput("plain output\nExit code: -1\n")
	if o.Body != "plain output\nExit code: -1\n" || o.ExitCode == nil || *o.ExitCode != -1 {
		t.Fatalf("no header: %+v", o)
	}
	o = ParseToolOutput("Created At: 2026-11-03T10:15:07Z\nCompleted At: 2026-11-03T10:15:07Z")
	if o.Body != "" || o.ExitCode != nil {
		t.Fatalf("header only: %+v", o)
	}
	if o := ParseToolOutput("output mentioning Command exited with code 3 inline"); o.ExitCode != nil {
		t.Fatal("exit code must start a line")
	}
}

func TestUserText(t *testing.T) {
	cases := map[string]string{
		"<USER_REQUEST>\n do it \n</USER_REQUEST>\n<ADDITIONAL_METADATA>t</ADDITIONAL_METADATA>": "do it",
		"plain words": "plain words",
		"ask <ADDITIONAL_METADATA>\nx\n</ADDITIONAL_METADATA> more":                         "ask  more",
		"<USER_SETTINGS_CHANGE>m</USER_SETTINGS_CHANGE>hello<SKILL name=\"a\">body</SKILL>": "hello",
		"<SKILLS>kept</SKILLS> <SKILL>gone</SKILL>":                                         "<SKILLS>kept</SKILLS>",
		"<USER_REQUEST>unclosed request":                                                    "unclosed request",
		"head <ADDITIONAL_METADATA> never closed":                                           "head",
	}
	for in, want := range cases {
		if got := UserText(in); got != want {
			t.Errorf("UserText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseLineUTF8(t *testing.T) {
	// Invalid bytes inside a JSON string become U+FFFD; multibyte text survives.
	line := []byte("{\"step_index\":1,\"type\":\"USER_INPUT\",\"content\":\"héllo 日本語 \xff\xfe 🚀\"}")
	s, err := ParseLine(line)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(s.Content) || !strings.Contains(s.Content, "日本語") || !strings.Contains(s.Content, "🚀") || !strings.Contains(s.Content, "\uFFFD") {
		t.Fatalf("content %q", s.Content)
	}
	// clip never splits a rune.
	for n := 0; n < 30; n++ {
		if c := clip("日本語のテキストです", n); !utf8.ValidString(c) || len(c) > n {
			t.Fatalf("clip(%d) = %q", n, c)
		}
	}
}

func BenchmarkParseLine(b *testing.B) {
	data := fixtureBytes(b)
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		for _, l := range lines {
			if _, err := ParseLine(l); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func TestToolCallTargetDecodesURIs(t *testing.T) {
	if c := (ToolCall{Name: "view_file", Args: map[string]any{"Uri": "file:///c%3A/x/a%20b.go"}}); c.Target() != filepath.Clean("c:/x/a b.go") {
		t.Errorf("URI target %q", c.Target())
	}
}
