package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Event is an Antigravity lifecycle hook event name as written in hooks.json.
type Event string

const (
	EventSessionStart   Event = "SessionStart"
	EventPreInvocation  Event = "PreInvocation"
	EventPostInvocation Event = "PostInvocation"
	EventPreToolUse     Event = "PreToolUse"
	EventPostToolUse    Event = "PostToolUse"
	EventStop           Event = "Stop"
)

// AllEvents lists the six host events. There is deliberately no SessionEnd.
var AllEvents = []Event{EventSessionStart, EventPreInvocation, EventPostInvocation, EventPreToolUse, EventPostToolUse, EventStop}

// ParseEvent accepts the hooks.json name or the CLI alias
// (session-start, pre-invocation, post-invocation, pre-tool, post-tool, stop).
func ParseEvent(s string) (Event, error) {
	norm := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(s))
	switch norm {
	case "sessionstart":
		return EventSessionStart, nil
	case "preinvocation":
		return EventPreInvocation, nil
	case "postinvocation":
		return EventPostInvocation, nil
	case "pretooluse", "pretool":
		return EventPreToolUse, nil
	case "posttooluse", "posttool":
		return EventPostToolUse, nil
	case "stop":
		return EventStop, nil
	}
	return "", fmt.Errorf("unknown hook event %q", s)
}

// Method returns the daemon RPC method that handles this event.
func (e Event) Method() string { return "hook." + string(e) }

// ToolCall is the host tool call attached to PreToolUse / PostToolUse.
type ToolCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// HookInput is the union of every hook stdin payload. Unknown fields are kept
// in Extra so future host fields survive a round-trip through the daemon.
type HookInput struct {
	// Common fields.
	ConversationID        string   `json:"conversationId,omitempty"`
	WorkspacePaths        []string `json:"workspacePaths,omitempty"`
	TranscriptPath        string   `json:"transcriptPath,omitempty"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath,omitempty"`
	ModelName             string   `json:"modelName,omitempty"`
	LastUserInput         string   `json:"lastUserInput,omitempty"`
	HookEventName         string   `json:"hookEventName,omitempty"`
	Cwd                   string   `json:"cwd,omitempty"`

	// PreToolUse / PostToolUse.
	ToolCall *ToolCall `json:"toolCall,omitempty"`
	StepIdx  *int      `json:"stepIdx,omitempty"`
	Error    string    `json:"error,omitempty"`

	// PreInvocation / PostInvocation.
	InvocationNum   *int `json:"invocationNum,omitempty"`
	InitialNumSteps *int `json:"initialNumSteps,omitempty"`

	// Stop.
	ExecutionNum       *int   `json:"executionNum,omitempty"`
	TerminationReason  string `json:"terminationReason,omitempty"`
	FullyIdle          *bool  `json:"fullyIdle,omitempty"`
	ContinuationActive *bool  `json:"continuationActive,omitempty"`

	Extra map[string]json.RawMessage `json:"-"`
}

var knownHookKeys = map[string]bool{
	"conversationId": true, "workspacePaths": true, "transcriptPath": true, "artifactDirectoryPath": true,
	"modelName": true, "lastUserInput": true, "hookEventName": true, "cwd": true, "toolCall": true,
	"stepIdx": true, "error": true, "invocationNum": true, "initialNumSteps": true, "executionNum": true,
	"terminationReason": true, "fullyIdle": true, "continuationActive": true,
}

// UnmarshalJSON decodes known fields and preserves unknown ones.
func (h *HookInput) UnmarshalJSON(b []byte) error {
	type plain HookInput
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*h = HookInput(p)
	for k, v := range raw {
		if !knownHookKeys[k] {
			if h.Extra == nil {
				h.Extra = make(map[string]json.RawMessage)
			}
			h.Extra[k] = v
		}
	}
	return nil
}

// MarshalJSON re-emits known and unknown fields.
func (h HookInput) MarshalJSON() ([]byte, error) {
	type plain HookInput
	b, err := json.Marshal(plain(h))
	if err != nil || len(h.Extra) == 0 {
		return b, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	for k, v := range h.Extra {
		if _, exists := m[k]; !exists {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

// Int dereferences an optional int.
func Int(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// Bool dereferences an optional bool.
func Bool(p *bool) bool { return p != nil && *p }

// Decision values for PreToolUse.
const (
	DecisionAllow    = "allow"
	DecisionDeny     = "deny"
	DecisionAsk      = "ask"
	DecisionForceAsk = "force_ask"
	// DecisionContinue is the Stop-hook value that blocks the stop.
	DecisionContinue = "continue"
)

// DecisionRank orders decisions by strictness for "most restrictive wins".
func DecisionRank(d string) int {
	switch d {
	case DecisionDeny:
		return 4
	case DecisionForceAsk:
		return 3
	case DecisionAsk:
		return 2
	case DecisionAllow:
		return 1
	}
	return 0
}

// PreToolUseOutput is the PreToolUse stdout contract.
type PreToolUseOutput struct {
	Decision            string         `json:"decision,omitempty"`
	Reason              string         `json:"reason,omitempty"`
	PermissionOverrides []string       `json:"permissionOverrides,omitempty"`
	Overwrite           map[string]any `json:"overwrite,omitempty"`
}

// PostToolUseOutput is the PostToolUse stdout contract.
type PostToolUseOutput struct {
	OverwriteResult *string `json:"overwriteResult,omitempty"`
}

// SystemMessageStep is the nested systemMessage payload.
type SystemMessageStep struct {
	SystemMessage string         `json:"systemMessage"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// ErrorMessageStep shows an error to the user without sending it to the model.
type ErrorMessageStep struct {
	UserMessage string `json:"userMessage"`
}

// InjectStep is one injected trajectory step. Exactly one field is set.
type InjectStep struct {
	SystemMessage *SystemMessageStep `json:"systemMessage,omitempty"`
	UserMessage   *string            `json:"userMessage,omitempty"`
	ErrorMessage  *ErrorMessageStep  `json:"errorMessage,omitempty"`
}

// SystemStep builds a model-visible system message step.
func SystemStep(text string) InjectStep {
	return InjectStep{SystemMessage: &SystemMessageStep{SystemMessage: text}}
}

// UserMarkdownStep builds a step whose markdown is shown to the user while
// the model sees modelText (which may be empty).
func UserMarkdownStep(modelText, markdown string) InjectStep {
	return InjectStep{SystemMessage: &SystemMessageStep{SystemMessage: modelText, Metadata: map[string]any{"user_markdown": markdown}}}
}

// ErrorStep builds a user-visible error step.
func ErrorStep(msg string) InjectStep {
	return InjectStep{ErrorMessage: &ErrorMessageStep{UserMessage: msg}}
}

// Termination behaviors.
const (
	TerminateNone          = ""
	TerminateNow           = "terminate"
	TerminateForceContinue = "force_continue"
)

// InjectOutput serves SessionStart, PreInvocation and PostInvocation.
type InjectOutput struct {
	InjectSteps         []InjectStep `json:"injectSteps,omitempty"`
	TerminationBehavior string       `json:"terminationBehavior,omitempty"`
}

// StopOutput is the Stop stdout contract.
type StopOutput struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// HookRequest is the daemon RPC param for every hook.* method.
type HookRequest struct {
	Event   Event     `json:"event"`
	Input   HookInput `json:"input"`
	Profile string    `json:"profile,omitempty"` // profile the client resolved (for audit)
	SentAt  int64     `json:"sentAt,omitempty"`  // unix nanos, for latency accounting
}

// HookResponse wraps the raw stdout JSON to print plus diagnostics.
type HookResponse struct {
	Output   json.RawMessage `json:"output"`
	Warnings []string        `json:"warnings,omitempty"`
}
