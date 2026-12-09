// Package transcript reads Antigravity conversation transcripts
// (transcript.jsonl, one step per line), tails them incrementally by file
// identity and offset, and aggregates them into a per-conversation ledger
// for the context X-Ray, compaction briefs and tool-output recovery.
//
// Host format notes (verified against Antigravity transcripts):
//
//   - input_tokens on a PLANNER_RESPONSE excludes cached tokens; the prompt
//     the model saw is input_tokens + cache_read_tokens (Step.PromptTokens).
//   - Tool-call argument values are stored as JSON-encoded strings
//     ("Path": "\"/a/b.go\"", "StartLine": "10"); ParseLine decodes them so
//     ToolCall.Args looks like the PostToolUse hook payload.
//   - A PLANNER_RESPONSE with N tool calls is followed by N GENERIC steps,
//     one per call in order, holding the tool outputs. Each GENERIC content
//     starts with "Created At:" / "Completed At:" header lines.
//   - Long fields are cut by the host to a head (and, for content, a tail)
//     around a "<truncated N bytes>" marker and listed in truncated_fields;
//     the model saw the full value, so sizes add the elided bytes back.
package transcript

import "time"

// Step source values.
const (
	SourceSystem = "SYSTEM"
	SourceModel  = "MODEL"
	SourceUser   = "USER_EXPLICIT"
)

// Step type values (unknown types are kept verbatim).
const (
	TypeUserInput       = "USER_INPUT"
	TypePlannerResponse = "PLANNER_RESPONSE"
	TypeGeneric         = "GENERIC"
	TypeSystemMessage   = "SYSTEM_MESSAGE"
	TypeCheckpoint      = "CHECKPOINT"
	TypeErrorMessage    = "ERROR_MESSAGE"
)

// Step status values observed in transcripts (unknown values are kept verbatim).
const (
	StatusDone     = "DONE"
	StatusError    = "ERROR"
	StatusRunning  = "RUNNING"
	StatusCanceled = "CANCELED"
)

// ToolCall is one tool invocation requested by a PLANNER_RESPONSE.
type ToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// Media is an attachment recorded on a step (screenshots, images, documents).
type Media struct {
	MimeType string `json:"mimeType,omitempty"`
	URI      string `json:"uri,omitempty"`
}

// Step is one decoded transcript line.
type Step struct {
	Index           int        `json:"index"`
	Source          string     `json:"source"`
	Type            string     `json:"type"`
	Status          string     `json:"status,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	Content         string     `json:"content,omitempty"`
	Model           string     `json:"model,omitempty"`
	InputTokens     int        `json:"inputTokens,omitempty"`
	CacheReadTokens int        `json:"cacheReadTokens,omitempty"`
	OutputTokens    int        `json:"outputTokens,omitempty"`
	ToolCalls       []ToolCall `json:"toolCalls,omitempty"`
	Thinking        string     `json:"thinking,omitempty"`
	TruncatedFields []string   `json:"truncatedFields,omitempty"`
	Error           string     `json:"error,omitempty"`
	RawBytes        int        `json:"rawBytes"` // size of the JSON line

	Media []Media `json:"media,omitempty"`
	// ContentElided, ThinkingElided and ArgsElided count the bytes the host
	// cut from truncated fields ("<truncated N bytes>" markers), so sizes can
	// be reported as the model saw them.
	ContentElided  int `json:"contentElided,omitempty"`
	ThinkingElided int `json:"thinkingElided,omitempty"`
	ArgsElided     int `json:"argsElided,omitempty"`
}

// PromptTokens is the size of the prompt a PLANNER_RESPONSE was generated
// from: uncached input plus cache reads.
func (s Step) PromptTokens() int { return s.InputTokens + s.CacheReadTokens }

// ContentBytes is the content size as the model saw it (elided bytes included).
func (s Step) ContentBytes() int { return len(s.Content) + s.ContentElided }

// ThinkingBytes is the thinking size as recorded by the model (elided bytes included).
func (s Step) ThinkingBytes() int { return len(s.Thinking) + s.ThinkingElided }

// Truncated reports whether the host truncated field (e.g. "content",
// "thinking", "tool_calls") on this step.
func (s Step) Truncated(field string) bool {
	for _, f := range s.TruncatedFields {
		if f == field {
			return true
		}
	}
	return false
}

// Failed reports whether the step records a failure: an ERROR status, an
// error message, or (for GENERIC tool outputs) a non-zero command exit code.
func (s Step) Failed() bool {
	if s.Status == StatusError || s.Error != "" || s.Type == TypeErrorMessage {
		return true
	}
	if s.Type == TypeGeneric {
		if out := ParseToolOutput(s.Content); out.ExitCode != nil && *out.ExitCode != 0 {
			return true
		}
	}
	return false
}
