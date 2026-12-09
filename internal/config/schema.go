// Package config owns the agy-x.toml schema: typed structs, embedded
// defaults, layered loading (defaults → global → workspace), validation,
// JSON Schema export and comment-preserving write-back.
package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// CurrentVersion is the only schema version this build understands.
const CurrentVersion = 1

// Sandbox modes.
const (
	SandboxReadOnly       = "read-only"
	SandboxWorkspaceWrite = "workspace-write"
	SandboxFullAccess     = "full-access"
)

// Approval policies.
const (
	ApprovalOnFailure = "on-failure" // run sandboxed silently, escalate once on sandbox/network failure
	ApprovalOnRequest = "on-request" // run sandboxed; escalate only when the agent asks (BypassSandbox)
	ApprovalUntrusted = "untrusted"  // only safe_commands run unattended; everything else asks
	ApprovalNever     = "never"      // no human: ask/force_ask become deny
)

// Fail modes for daemon timeout / unavailability.
const (
	FailOpen   = "open"
	FailClosed = "closed"
)

// Built-in profile names.
const (
	ProfileReadOnly = "readonly"
	ProfileDev      = "dev"
	ProfileStrict   = "strict"
	ProfileCI       = "ci"
)

// Config is the fully merged agy-x.toml.
type Config struct {
	Version      int                `toml:"version" json:"version"`
	Profile      string             `toml:"profile" json:"profile"`
	Sandbox      SandboxConfig      `toml:"sandbox" json:"sandbox"`
	Profiles     map[string]Profile `toml:"profiles" json:"profiles"`
	Rules        []Rule             `toml:"rules" json:"rules"`
	Executables  map[string]string  `toml:"executables" json:"executables"`
	SafeCommands []string           `toml:"safe_commands" json:"safe_commands"`
	Gate         GateConfig         `toml:"gate" json:"gate"`
	Memory       MemoryConfig       `toml:"memory" json:"memory"`
	CodeIntel    CodeIntelConfig    `toml:"codeintel" json:"codeintel"`
	Transcript   TranscriptConfig   `toml:"transcript" json:"transcript"`
	Bridge       BridgeConfig       `toml:"bridge" json:"bridge"`
	Worktree     WorktreeConfig     `toml:"worktree" json:"worktree"`
	Daemon       DaemonConfig       `toml:"daemon" json:"daemon"`
}

// SandboxConfig holds profile-independent sandbox boundaries.
type SandboxConfig struct {
	// WritableRoots are extra writable roots beyond the workspace (and the
	// bound worktree). Variables and ~ are expanded.
	WritableRoots []string `toml:"writable_roots" json:"writable_roots"`
	// ExtraWritable are tool caches that stay writable in workspace-write mode.
	ExtraWritable []string `toml:"extra_writable" json:"extra_writable"`
	// DenyRead paths are unreadable inside the OS sandbox (all modes but full-access).
	DenyRead []string `toml:"deny_read" json:"deny_read"`
	// DenyWrite paths are read-only even inside writable roots (relative paths
	// are resolved against each writable root).
	DenyWrite []string `toml:"deny_write" json:"deny_write"`
	// CommandTimeout kills sandboxed commands after this duration (0 = none).
	CommandTimeout Duration `toml:"command_timeout" json:"command_timeout"`
	// WindowsShell is the host shell used to run commands on Windows.
	WindowsShell string `toml:"windows_shell" json:"windows_shell"`
	// EscalationTTL bounds how long a recorded sandbox failure can be retried with elevation.
	EscalationTTL Duration `toml:"escalation_ttl" json:"escalation_ttl"`
}

// Profile is one named execution profile.
type Profile struct {
	Description string `toml:"description" json:"description"`
	Sandbox     string `toml:"sandbox" json:"sandbox"`
	Network     bool   `toml:"network" json:"network"`
	Approval    string `toml:"approval" json:"approval"`
	FailMode    string `toml:"fail_mode" json:"fail_mode"`
	// WrapOnAsk keeps the OS sandbox even after a human approves a command.
	WrapOnAsk bool `toml:"wrap_on_ask" json:"wrap_on_ask"`
	// Gate enables the Stop quality gate.
	Gate bool `toml:"gate" json:"gate"`
}

// Rule is one declarative policy rule. A rule matches when every non-empty
// matcher (tools, commands, paths) matches.
type Rule struct {
	ID          string   `toml:"id" json:"id"`
	Description string   `toml:"description,omitempty" json:"description,omitempty"`
	Decision    string   `toml:"decision" json:"decision"`
	Reason      string   `toml:"reason,omitempty" json:"reason,omitempty"`
	Tools       []string `toml:"tools,omitempty" json:"tools,omitempty"`
	Commands    []string `toml:"commands,omitempty" json:"commands,omitempty"`
	Paths       []string `toml:"paths,omitempty" json:"paths,omitempty"`
	ExceptPaths []string `toml:"except_paths,omitempty" json:"except_paths,omitempty"`
	Profiles    []string `toml:"profiles,omitempty" json:"profiles,omitempty"`
	// Managed rules are compiled into the binary; they cannot be disabled,
	// overridden or downgraded by configuration or session approvals.
	Managed bool `toml:"-" json:"managed,omitempty"`
	// Disabled lets a user switch off one of their own rules without deleting it.
	Disabled bool `toml:"disabled,omitempty" json:"disabled,omitempty"`
}

// GateConfig configures the Stop quality gate.
type GateConfig struct {
	Enabled        bool        `toml:"enabled" json:"enabled"`
	Timeout        Duration    `toml:"timeout" json:"timeout"`
	MaxAttempts    int         `toml:"max_attempts" json:"max_attempts"`
	MaxReportBytes int         `toml:"max_report_bytes" json:"max_report_bytes"`
	Checks         []GateCheck `toml:"checks" json:"checks"`
}

// GateCheck is one targeted check. Command templates may reference
// {files} {dirs} {packages} {root} (shell-quoted, space separated).
type GateCheck struct {
	Name      string   `toml:"name" json:"name"`
	Languages []string `toml:"languages,omitempty" json:"languages,omitempty"`
	Match     []string `toml:"match" json:"match"`
	Command   string   `toml:"command" json:"command"`
	// RequireFile gates the check on a marker file existing at the root (e.g. go.mod).
	RequireFile string   `toml:"require_file,omitempty" json:"require_file,omitempty"`
	Timeout     Duration `toml:"timeout,omitempty" json:"timeout,omitempty"`
	Profiles    []string `toml:"profiles,omitempty" json:"profiles,omitempty"`
	Disabled    bool     `toml:"disabled,omitempty" json:"disabled,omitempty"`
}

// MemoryConfig configures two-stage memory.
type MemoryConfig struct {
	Enabled          bool     `toml:"enabled" json:"enabled"`
	TopK             int      `toml:"top_k" json:"top_k"`
	MaxInjectBytes   int      `toml:"max_inject_bytes" json:"max_inject_bytes"`
	GovernInterval   Duration `toml:"govern_interval" json:"govern_interval"`
	StagingThreshold int      `toml:"staging_threshold" json:"staging_threshold"`
	MinUtility       float64  `toml:"min_utility" json:"min_utility"`
	StaleAfter       Duration `toml:"stale_after" json:"stale_after"`
	ArchiveAfter     Duration `toml:"archive_after" json:"archive_after"`
	RequireApproval  bool     `toml:"require_approval" json:"require_approval"`
}

// CodeIntelConfig configures the LSP pool and tree-sitter engine.
type CodeIntelConfig struct {
	Enabled    bool                 `toml:"enabled" json:"enabled"`
	IdleTTL    Duration             `toml:"idle_ttl" json:"idle_ttl"`
	MaxServers int                  `toml:"max_servers" json:"max_servers"`
	Servers    map[string]LSPServer `toml:"servers" json:"servers"`
}

// LSPServer describes how to launch one language server.
type LSPServer struct {
	Command     []string       `toml:"command" json:"command"`
	Extensions  []string       `toml:"extensions" json:"extensions"`
	LanguageID  string         `toml:"language_id" json:"language_id"`
	RootMarkers []string       `toml:"root_markers" json:"root_markers"`
	InitOptions map[string]any `toml:"init_options,omitempty" json:"init_options,omitempty"`
	Disabled    bool           `toml:"disabled,omitempty" json:"disabled,omitempty"`
}

// TranscriptConfig tunes the context X-ray thresholds.
type TranscriptConfig struct {
	LargeReadBytes     int  `toml:"large_read_bytes" json:"large_read_bytes"`
	VerboseOutputBytes int  `toml:"verbose_output_bytes" json:"verbose_output_bytes"`
	ProbeMCP           bool `toml:"probe_mcp" json:"probe_mcp"`
	ContextWindow      int  `toml:"context_window" json:"context_window"`
}

// BridgeConfig configures cross-ecosystem rule discovery.
type BridgeConfig struct {
	Enabled       bool     `toml:"enabled" json:"enabled"`
	IncludeGlobal bool     `toml:"include_global" json:"include_global"`
	MaxBytes      int      `toml:"max_bytes" json:"max_bytes"`
	Sources       []string `toml:"sources" json:"sources"`
}

// WorktreeConfig configures parallel worktree orchestration.
type WorktreeConfig struct {
	Dir          string   `toml:"dir" json:"dir"`
	BranchPrefix string   `toml:"branch_prefix" json:"branch_prefix"`
	MaxActive    int      `toml:"max_active" json:"max_active"`
	VerifyChecks []string `toml:"verify_checks" json:"verify_checks"`
}

// DaemonConfig configures the resident daemon.
type DaemonConfig struct {
	IdleExit         Duration `toml:"idle_exit" json:"idle_exit"`
	ReapInterval     Duration `toml:"reap_interval" json:"reap_interval"`
	ConversationIdle Duration `toml:"conversation_idle" json:"conversation_idle"`
	MaxRSSMB         int      `toml:"max_rss_mb" json:"max_rss_mb"`
	LogLevel         string   `toml:"log_level" json:"log_level"`
	PreToolBudget    Duration `toml:"pre_tool_budget" json:"pre_tool_budget"`
}

// Duration is a time.Duration that (un)marshals as a Go duration string.
type Duration struct{ time.Duration }

// D builds a Duration.
func D(d time.Duration) Duration { return Duration{d} }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "0" {
		d.Duration = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	if d.Duration == 0 {
		return []byte("0s"), nil
	}
	return []byte(d.Duration.String()), nil
}

// UnmarshalJSON accepts a string duration or a number of nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		return d.UnmarshalText([]byte(s))
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("invalid duration %s", b)
	}
	d.Duration = time.Duration(n)
	return nil
}

// MarshalJSON emits the duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	t, _ := d.MarshalText()
	return json.Marshal(string(t))
}

// ActiveProfile returns the named profile, falling back to dev.
func (c *Config) ActiveProfile(name string) (string, Profile) {
	if name == "" {
		name = c.Profile
	}
	if p, ok := c.Profiles[name]; ok {
		return name, p
	}
	return ProfileDev, c.Profiles[ProfileDev]
}

// ProfileNames returns the configured profile names in a stable order.
func (c *Config) ProfileNames() []string {
	order := []string{ProfileReadOnly, ProfileDev, ProfileStrict, ProfileCI}
	seen := map[string]bool{}
	var out []string
	for _, n := range order {
		if _, ok := c.Profiles[n]; ok {
			out = append(out, n)
			seen[n] = true
		}
	}
	var extra []string
	for n := range c.Profiles {
		if !seen[n] {
			extra = append(extra, n)
		}
	}
	sortStrings(extra)
	return append(out, extra...)
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
