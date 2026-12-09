package config

import (
	"fmt"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// Issue severities.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Issue is one validation finding addressed by a dotted path.
type Issue struct {
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

func (i Issue) String() string { return fmt.Sprintf("%s %s: %s", i.Severity, i.Path, i.Message) }

var (
	validDecisions = map[string]bool{"allow": true, "ask": true, "force_ask": true, "deny": true}
	validSandbox   = map[string]bool{SandboxReadOnly: true, SandboxWorkspaceWrite: true, SandboxFullAccess: true}
	validApproval  = map[string]bool{ApprovalOnFailure: true, ApprovalOnRequest: true, ApprovalUntrusted: true, ApprovalNever: true}
	validFail      = map[string]bool{FailOpen: true, FailClosed: true}
	validTools     = map[string]bool{"*": true, "read": true, "write": true, "command": true, "mcp": true, "browser": true, "network": true, "other": true}
	validShells    = map[string]bool{"powershell": true, "pwsh": true, "cmd": true}
	validLogLevels = map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
)

// Validate checks semantic constraints the type system cannot express.
func Validate(c *Config) []Issue {
	var out []Issue
	add := func(sev, path, format string, args ...any) {
		out = append(out, Issue{Severity: sev, Path: path, Message: fmt.Sprintf(format, args...)})
	}
	if c.Version != CurrentVersion {
		add(SeverityError, "version", "unsupported version %d (want %d)", c.Version, CurrentVersion)
	}
	if len(c.Profiles) == 0 {
		add(SeverityError, "profiles", "at least one profile is required")
	}
	if _, ok := c.Profiles[c.Profile]; !ok && c.Profile != "" {
		add(SeverityError, "profile", "default profile %q is not defined", c.Profile)
	}
	for _, name := range []string{ProfileReadOnly, ProfileDev, ProfileStrict, ProfileCI} {
		if _, ok := c.Profiles[name]; !ok {
			add(SeverityWarning, "profiles."+name, "built-in profile %q is missing", name)
		}
	}
	for name, p := range c.Profiles {
		base := "profiles." + name
		if !validSandbox[p.Sandbox] {
			add(SeverityError, base+".sandbox", "must be one of read-only, workspace-write, full-access (got %q)", p.Sandbox)
		}
		if !validApproval[p.Approval] {
			add(SeverityError, base+".approval", "must be one of on-failure, on-request, untrusted, never (got %q)", p.Approval)
		}
		if !validFail[p.FailMode] {
			add(SeverityError, base+".fail_mode", "must be open or closed (got %q)", p.FailMode)
		}
		if p.Sandbox == SandboxFullAccess && p.FailMode == FailOpen && p.Approval == ApprovalNever {
			add(SeverityWarning, base, "full-access + never + fail open disables every safety layer except managed rules")
		}
	}
	if c.Sandbox.WindowsShell != "" && !validShells[strings.ToLower(c.Sandbox.WindowsShell)] {
		add(SeverityError, "sandbox.windows_shell", "must be powershell, pwsh or cmd")
	}
	if c.Sandbox.CommandTimeout.Duration < 0 {
		add(SeverityError, "sandbox.command_timeout", "must not be negative")
	}
	for i, p := range c.Sandbox.DenyWrite {
		if strings.TrimSpace(p) == "" {
			add(SeverityError, fmt.Sprintf("sandbox.deny_write[%d]", i), "empty path")
		}
	}
	ids := map[string]int{}
	for i, r := range c.Rules {
		base := fmt.Sprintf("rules[%d]", i)
		if r.ID != "" {
			base = "rules." + r.ID
		}
		if r.ID == "" {
			add(SeverityError, base+".id", "rule id is required")
		} else if prev, dup := ids[r.ID]; dup {
			add(SeverityError, base, "duplicate rule id (also at index %d)", prev)
		}
		ids[r.ID] = i
		if !validDecisions[r.Decision] {
			add(SeverityError, base+".decision", "must be allow, ask, force_ask or deny (got %q)", r.Decision)
		}
		if len(r.Commands) == 0 && len(r.Paths) == 0 && len(r.Tools) == 0 && !r.Managed {
			add(SeverityError, base, "rule matches nothing: set tools, commands or paths")
		}
		for j, t := range r.Tools {
			if !validTools[t] && !looksLikeToolName(t) {
				add(SeverityError, fmt.Sprintf("%s.tools[%d]", base, j), "unknown tool selector %q", t)
			}
		}
		for j, p := range append(append([]string{}, r.Paths...), r.ExceptPaths...) {
			if !doublestar.ValidatePattern(p) {
				add(SeverityError, fmt.Sprintf("%s.paths[%d]", base, j), "invalid glob %q", p)
			}
		}
		for j, cmd := range r.Commands {
			if strings.TrimSpace(cmd) == "" {
				add(SeverityError, fmt.Sprintf("%s.commands[%d]", base, j), "empty command prefix")
			}
		}
		for j, pn := range r.Profiles {
			if _, ok := c.Profiles[pn]; !ok {
				add(SeverityWarning, fmt.Sprintf("%s.profiles[%d]", base, j), "unknown profile %q", pn)
			}
		}
	}
	if c.Gate.MaxAttempts < 1 {
		add(SeverityError, "gate.max_attempts", "must be >= 1")
	}
	if c.Gate.Timeout.Duration <= 0 {
		add(SeverityError, "gate.timeout", "must be > 0")
	}
	names := map[string]bool{}
	for i, ch := range c.Gate.Checks {
		base := fmt.Sprintf("gate.checks[%d]", i)
		if ch.Name == "" {
			add(SeverityError, base+".name", "check name is required")
		} else if names[ch.Name] {
			add(SeverityError, base+".name", "duplicate check %q", ch.Name)
		}
		names[ch.Name] = true
		if strings.TrimSpace(ch.Command) == "" {
			add(SeverityError, base+".command", "command is required")
		}
		if len(ch.Match) == 0 {
			add(SeverityError, base+".match", "at least one glob is required")
		}
		for j, g := range ch.Match {
			if !doublestar.ValidatePattern(g) {
				add(SeverityError, fmt.Sprintf("%s.match[%d]", base, j), "invalid glob %q", g)
			}
		}
	}
	if c.Memory.TopK < 0 || c.Memory.TopK > 50 {
		add(SeverityError, "memory.top_k", "must be between 0 and 50")
	}
	if c.Memory.MaxInjectBytes < 0 || c.Memory.MaxInjectBytes > 32*1024 {
		add(SeverityError, "memory.max_inject_bytes", "must be between 0 and 32768")
	}
	if c.CodeIntel.MaxServers < 0 {
		add(SeverityError, "codeintel.max_servers", "must not be negative")
	}
	for name, s := range c.CodeIntel.Servers {
		if len(s.Command) == 0 && !s.Disabled {
			add(SeverityError, "codeintel.servers."+name+".command", "command is required")
		}
		if len(s.Extensions) == 0 {
			add(SeverityWarning, "codeintel.servers."+name+".extensions", "no extensions: server is never used")
		}
	}
	if c.Bridge.MaxBytes < 0 || c.Bridge.MaxBytes > 32*1024 {
		add(SeverityError, "bridge.max_bytes", "must be between 0 and 32768")
	}
	if c.Worktree.MaxActive < 1 {
		add(SeverityError, "worktree.max_active", "must be >= 1")
	}
	if c.Worktree.BranchPrefix == "" {
		add(SeverityError, "worktree.branch_prefix", "must not be empty")
	}
	if c.Daemon.LogLevel != "" && !validLogLevels[c.Daemon.LogLevel] {
		add(SeverityError, "daemon.log_level", "must be debug, info, warn or error")
	}
	if b := c.Daemon.PreToolBudget.Duration; b < 0 || b > 5_000_000_000 {
		add(SeverityError, "daemon.pre_tool_budget", "must be between 0 and 5s")
	}
	return out
}

func looksLikeToolName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || r == '.' || r == '*' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}
