package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHookInputPreservesUnknownFields(t *testing.T) {
	in := `{"conversationId":"c1","toolCall":{"id":"t1","name":"run_command","args":{"CommandLine":"ls"}},"stepIdx":3,"futureField":{"x":1}}`
	var h HookInput
	if err := json.Unmarshal([]byte(in), &h); err != nil {
		t.Fatal(err)
	}
	if h.ConversationID != "c1" || h.ToolCall.Name != "run_command" || Int(h.StepIdx) != 3 {
		t.Fatalf("decode: %+v", h)
	}
	if _, ok := h.Extra["futureField"]; !ok {
		t.Fatal("unknown field dropped")
	}
	out, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"futureField":{"x":1}`) {
		t.Fatalf("unknown field not re-emitted: %s", out)
	}
}

func TestParseEventAliases(t *testing.T) {
	cases := map[string]Event{
		"pre-tool": EventPreToolUse, "PreToolUse": EventPreToolUse, "post_tool": EventPostToolUse,
		"session-start": EventSessionStart, "stop": EventStop, "PreInvocation": EventPreInvocation,
		"post-invocation": EventPostInvocation,
	}
	for in, want := range cases {
		got, err := ParseEvent(in)
		if err != nil || got != want {
			t.Fatalf("%s: got %v %v", in, got, err)
		}
	}
	if _, err := ParseEvent("SessionEnd"); err == nil {
		t.Fatal("SessionEnd must not exist")
	}
}

func TestDecisionRank(t *testing.T) {
	if !(DecisionRank(DecisionDeny) > DecisionRank(DecisionForceAsk) && DecisionRank(DecisionForceAsk) > DecisionRank(DecisionAsk) && DecisionRank(DecisionAsk) > DecisionRank(DecisionAllow)) {
		t.Fatal("rank order")
	}
}

func TestInjectStepShapes(t *testing.T) {
	b, _ := json.Marshal(InjectOutput{InjectSteps: []InjectStep{SystemStep("hi"), UserMarkdownStep("", "**md**"), ErrorStep("boom")}})
	s := string(b)
	for _, want := range []string{`{"systemMessage":{"systemMessage":"hi"}}`, `"user_markdown":"**md**"`, `{"errorMessage":{"userMessage":"boom"}}`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
}

func TestRequestResponse(t *testing.T) {
	req, err := NewRequest(7, MethodPing, map[string]int{"a": 1})
	if err != nil || string(req.ID) != "7" || req.IsNotification() {
		t.Fatal(req, err)
	}
	n, _ := NewRequest(0, "x", nil)
	if !n.IsNotification() {
		t.Fatal("id 0 should be notification")
	}
	resp := NewError(nil, Errorf(CodeTimeout, "slow"))
	if resp.Error.Code != CodeTimeout || string(resp.ID) != "null" {
		t.Fatal(resp)
	}
}
