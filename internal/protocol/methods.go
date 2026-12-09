package protocol

import "encoding/json"

// Daemon RPC method names.
const (
	MethodPing     = "daemon.ping"
	MethodStatus   = "daemon.status"
	MethodShutdown = "daemon.shutdown"

	MethodToolCall = "tool.call"
	MethodToolList = "tool.list"

	MethodSandboxSpec   = "sandbox.spec"
	MethodSandboxReport = "sandbox.report"

	MethodProfileGet = "profile.get"
	MethodProfileSet = "profile.set"

	MethodCtlCheckpoints  = "ctl.checkpoints"
	MethodCtlRewind       = "ctl.rewind"
	MethodCtlGC           = "ctl.gc"
	MethodCtlMemoryGovern = "ctl.memoryGovern"

	MethodDoctor = "daemon.doctor"
)

// PingResult answers daemon.ping.
type PingResult struct {
	PID             int    `json:"pid"`
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocolVersion"`
	StartedAt       int64  `json:"startedAt"`
}

// StatusResult answers daemon.status.
type StatusResult struct {
	PingResult
	UptimeSec     int64            `json:"uptimeSec"`
	DataDir       string           `json:"dataDir"`
	Endpoint      string           `json:"endpoint"`
	RSSBytes      uint64           `json:"rssBytes"`
	PeakRSSBytes  uint64           `json:"peakRssBytes,omitempty"` // high-water resident size since start
	HeapBytes     uint64           `json:"heapBytes"`
	Goroutines    int              `json:"goroutines"`
	Conversations int              `json:"conversations"`
	LSPServers    int              `json:"lspServers"`
	Requests      map[string]int64 `json:"requests"`
	LastActivity  int64            `json:"lastActivity"`
	Jobs          int              `json:"jobs"`
}

// ToolCallParams is the daemon param for tool.call (forwarded MCP tools/call).
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// Client identifies the caller surface: "model", "app", "ctl".
	Client string `json:"client,omitempty"`
	// Roots are the MCP client roots / workspace hints (file:// URIs or paths).
	Roots []string `json:"roots,omitempty"`
	Cwd   string   `json:"cwd,omitempty"`
}

// TextContent mirrors MCP text content.
type TextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolCallResult mirrors the MCP CallToolResult the mcp-server returns.
type ToolCallResult struct {
	Content           []TextContent  `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
	Meta              map[string]any `json:"_meta,omitempty"`
}

// SandboxSpecParams requests the resolved sandbox spec for a command.
type SandboxSpecParams struct {
	Workspace      string `json:"workspace"`
	ConversationID string `json:"conversationId,omitempty"`
	Profile        string `json:"profile,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
}

// SandboxReportParams is sent by `agy-x sbx` after a sandboxed run fails in a
// way that looks like a sandbox boundary or network denial.
type SandboxReportParams struct {
	ConversationID string `json:"conversationId"`
	Workspace      string `json:"workspace"`
	CommandHash    string `json:"commandHash"`
	Command        string `json:"command"`
	ExitCode       int    `json:"exitCode"`
	Kind           string `json:"kind"`   // fs_write | fs_read | network | unknown
	Detail         string `json:"detail"` // trimmed evidence line(s)
	Mode           string `json:"mode"`
	Network        bool   `json:"network"`
}

// ProfileParams sets or queries the active profile for a workspace.
type ProfileParams struct {
	Workspace string `json:"workspace"`
	Profile   string `json:"profile,omitempty"`
}

// ProfileResult answers profile.get / profile.set.
type ProfileResult struct {
	Workspace string   `json:"workspace"`
	Profile   string   `json:"profile"`
	Available []string `json:"available"`
	Source    string   `json:"source"` // "session" (hot-switched) | "config" | "default"
}

// DoctorParams asks the daemon for the checks only it can run safely (on
// its own database writer and worktree manager). Fix applies the safe
// repairs: rebuild a failing memory index, drop worktree records whose
// directory is gone.
type DoctorParams struct {
	Workspace string `json:"workspace,omitempty"`
	Fix       bool   `json:"fix,omitempty"`
}

// DoctorResult answers daemon.doctor.
type DoctorResult struct {
	Store       json.RawMessage  `json:"store,omitempty"` // store.Health
	StoreError  string           `json:"storeError,omitempty"`
	Worktrees   *DoctorWorktrees `json:"worktrees,omitempty"`
	MaxRSSMB    int              `json:"maxRssMb"`
	RSSBytes    uint64           `json:"rssBytes"`
	Profile     string           `json:"profile"`
	GitError    string           `json:"gitError,omitempty"`
	Version     string           `json:"version"`
	ProtocolVer int              `json:"protocolVersion"`
}

// DoctorWorktrees is the worktree part of DoctorResult.
type DoctorWorktrees struct {
	Workspace string   `json:"workspace"`
	Orphans   []string `json:"orphans,omitempty"`
	Stale     []string `json:"stale,omitempty"`
	Dropped   []string `json:"dropped,omitempty"`
	Error     string   `json:"error,omitempty"`
}
