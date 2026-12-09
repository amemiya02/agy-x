package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/textutil"
)

const (
	allow    = protocol.DecisionAllow
	ask      = protocol.DecisionAsk
	forceAsk = protocol.DecisionForceAsk
	deny     = protocol.DecisionDeny
)

func TestProfileDefaults(t *testing.T) {
	env := newEnv(t)
	cases := []struct {
		profile, line  string
		decision, rule string
		wrap           bool
		sandboxMode    string
	}{
		{"dev", "make build", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"dev", "ls -la", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"strict", "ls -la", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"strict", "go test ./...", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"strict", "make build", ask, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"strict", "git status && npm test", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"strict", "git status && npm install", ask, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"readonly", "make build", allow, config.RuleDefault, true, config.SandboxReadOnly},
		{"ci", "make build", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
		{"ci", "git push -f", deny, config.RuleGitForcePush, false, config.SandboxWorkspaceWrite},
		{"dev", "git push -f", forceAsk, config.RuleGitForcePush, false, config.SandboxWorkspaceWrite},
		{"strict", "git push -f", forceAsk, config.RuleGitForcePush, true, config.SandboxWorkspaceWrite},
		{"unknown-profile", "make", allow, config.RuleDefault, true, config.SandboxWorkspaceWrite},
	}
	for _, c := range cases {
		r := env.cmd(c.line, c.profile)
		expect(t, c.profile+" "+c.line, r, c.decision, c.rule)
		if r.Wrap != c.wrap {
			t.Errorf("%s %q: Wrap=%v want %v", c.profile, c.line, r.Wrap, c.wrap)
		}
		if r.SandboxMode != c.sandboxMode {
			t.Errorf("%s %q: SandboxMode=%s want %s", c.profile, c.line, r.SandboxMode, c.sandboxMode)
		}
		if r.Unsandboxed {
			t.Errorf("%s %q: unexpectedly unsandboxed", c.profile, c.line)
		}
		if r.CommandHash != CommandHash(c.line) || r.CommandHash == "" {
			t.Errorf("CommandHash mismatch for %q", c.line)
		}
	}
	if r := env.cmd("make", "unknown-profile"); r.Profile != config.ProfileDev {
		t.Errorf("unknown profile resolved to %s", r.Profile)
	}
	if r := env.cmd("make", ""); r.Profile != env.cfg.Profile {
		t.Errorf("empty profile resolved to %s, want cfg.Profile %s", r.Profile, env.cfg.Profile)
	}
}

func TestApprovalModes(t *testing.T) {
	mk := func(approval, sandbox string, wrapOnAsk bool, failMode string) *testEnv {
		return newEnv(t, func(c *config.Config) {
			c.Profiles["p"] = config.Profile{Sandbox: sandbox, Approval: approval, FailMode: failMode, WrapOnAsk: wrapOnAsk}
		})
	}
	// full-access: allow unwrapped, bypass and escalation ignored.
	env := mk(config.ApprovalUntrusted, config.SandboxFullAccess, true, config.FailClosed)
	r := env.e.Evaluate(Request{Tool: "run_command", Args: map[string]any{"CommandLine": "make", "BypassSandbox": true},
		Workspace: env.ws, Cwd: env.ws, Profile: "p", SandboxAvailable: false, Escalation: &Escalation{Kind: "network"}})
	expect(t, "full-access", r, allow, config.RuleDefault)
	if r.Wrap || r.Unsandboxed || !r.Network {
		t.Errorf("full-access: wrap=%v unsandboxed=%v network=%v", r.Wrap, r.Unsandboxed, r.Network)
	}
	// on-request: allow + wrap; bypass -> ask + unsandboxed.
	env = mk(config.ApprovalOnRequest, config.SandboxWorkspaceWrite, true, config.FailClosed)
	r = env.cmd("make", "p")
	expect(t, "on-request", r, allow, config.RuleDefault)
	if !r.Wrap {
		t.Error("on-request: not wrapped")
	}
	r = env.e.Evaluate(env.req("run_command", map[string]any{"CommandLine": "make", "BypassSandbox": true}, "p"))
	expect(t, "on-request bypass", r, ask, config.RuleSandboxBypass)
	if !r.Unsandboxed || r.Wrap {
		t.Errorf("on-request bypass: unsandboxed=%v wrap=%v", r.Unsandboxed, r.Wrap)
	}
	// untrusted with wrap_on_ask=false: asks run unwrapped after approval.
	env = mk(config.ApprovalUntrusted, config.SandboxWorkspaceWrite, false, config.FailOpen)
	r = env.cmd("make", "p")
	expect(t, "untrusted no wrap_on_ask", r, ask, config.RuleDefault)
	if r.Wrap {
		t.Error("ask wrapped although wrap_on_ask=false")
	}
	// Invalid profile values are normalized conservatively.
	env = mk("bogus", "bogus", false, "bogus")
	r = env.cmd("make", "p")
	expect(t, "normalized profile", r, ask, config.RuleDefault)
	if r.SandboxMode != config.SandboxWorkspaceWrite {
		t.Errorf("normalized sandbox = %s", r.SandboxMode)
	}
}

func TestEscalationAndBypass(t *testing.T) {
	env := newEnv(t)
	esc := &Escalation{Kind: "fs_write", Detail: "/etc/hosts", At: time.Now()}
	cases := []struct {
		profile  string
		bypass   bool
		esc      *Escalation
		decision string
		rule     string
		unsbx    bool
	}{
		{"dev", false, esc, ask, config.RuleEscalation, true},
		{"strict", false, esc, forceAsk, config.RuleEscalation, true},
		{"ci", false, esc, deny, config.RuleEscalation, false},
		{"readonly", false, esc, ask, config.RuleEscalation, true},
		{"dev", true, nil, ask, config.RuleSandboxBypass, true},
		{"strict", true, nil, forceAsk, config.RuleSandboxBypass, true},
		{"ci", true, nil, deny, config.RuleSandboxBypass, false},
		{"readonly", true, nil, ask, config.RuleSandboxBypass, true},
	}
	for _, c := range cases {
		args := map[string]any{"CommandLine": "make test", "BypassSandbox": c.bypass}
		req := env.req("run_command", args, c.profile)
		req.Escalation = c.esc
		r := env.e.Evaluate(req)
		expect(t, c.profile, r, c.decision, c.rule)
		if r.Unsandboxed != c.unsbx {
			t.Errorf("%s bypass=%v: Unsandboxed=%v want %v", c.profile, c.bypass, r.Unsandboxed, c.unsbx)
		}
		if r.Unsandboxed && r.Wrap {
			t.Errorf("%s: unsandboxed retry must not be wrapped", c.profile)
		}
		if c.esc != nil && c.decision != deny && !strings.Contains(r.Reason, "/etc/hosts") {
			t.Errorf("%s: escalation reason lacks the failure detail: %s", c.profile, r.Reason)
		}
	}
	// A user allow rule cannot remove the escalation prompt.
	env2 := newEnv(t, func(c *config.Config) {
		c.Rules = append(c.Rules, config.Rule{ID: "u.make", Decision: "allow", Commands: []string{"make **"}})
	})
	req := env2.req("run_command", map[string]any{"CommandLine": "make test"}, "dev")
	req.Escalation = esc
	expect(t, "user allow vs escalation", env2.e.Evaluate(req), ask, config.RuleEscalation)
	// Managed floor beats the escalation and stays force_ask.
	req = env.req("run_command", map[string]any{"CommandLine": "git push -f"}, "dev")
	req.Escalation = esc
	r := env.e.Evaluate(req)
	expect(t, "escalation + force push", r, forceAsk, config.RuleGitForcePush)
	// String-valued and alias bypass keys.
	for _, args := range []map[string]any{
		{"CommandLine": "make", "bypass_sandbox": "true"},
		{"command": "make", "DangerouslyDisableSandbox": true},
	} {
		expect(t, "bypass key variants", env.e.Evaluate(env.req("run_command", args, "strict")), forceAsk, config.RuleSandboxBypass)
	}
}

func TestSandboxUnavailable(t *testing.T) {
	env := newEnv(t)
	for _, c := range []struct {
		profile, line, decision, rule string
	}{
		{"dev", "make", ask, RuleSandboxUnavailable},              // fail open
		{"strict", "ls", deny, RuleSandboxUnavailable},            // fail closed
		{"strict", "make", deny, RuleSandboxUnavailable},          // wrapped ask, fail closed
		{"readonly", "ls", deny, RuleSandboxUnavailable},          // fail closed
		{"ci", "ls", deny, RuleSandboxUnavailable},                // fail closed
		{"dev", "git push -f", forceAsk, config.RuleGitForcePush}, // not wrapped in dev: unaffected
	} {
		req := env.req("run_command", map[string]any{"CommandLine": c.line}, c.profile)
		req.SandboxAvailable = false
		r := env.e.Evaluate(req)
		expect(t, c.profile+" "+c.line, r, c.decision, c.rule)
		if r.Wrap {
			t.Errorf("%s %s: wrapped without a sandbox", c.profile, c.line)
		}
		if c.rule == RuleSandboxUnavailable && !strings.Contains(r.Reason, "OS sandbox unavailable") {
			t.Errorf("reason %q", r.Reason)
		}
	}
	// Non-command tools do not depend on the sandbox.
	req := env.req("view_file", map[string]any{"AbsolutePath": env.ws + "/a.go"}, "strict")
	req.SandboxAvailable = false
	expect(t, "view without sandbox", env.e.Evaluate(req), allow, config.RuleDefault)
}

func TestSafeCommandsLoseSafeStatus(t *testing.T) {
	env := newEnv(t)
	// Read as POSIX shell lines, as on macOS and Linux, and as PowerShell, as
	// on Windows: neither reading may make them safe.
	for _, d := range []dialect{dialectPOSIX, dialectPowerShell} {
		env.e.an.primary = d
		for _, l := range []string{
			"find . -name x -exec rm {} \\;", "find . -execdir echo {} +", "find . -name '*.tmp' -fprint out.txt",
			"git branch -D old", "git branch -d old", "git branch -m new", "git branch -M new", "git config user.name x",
			"sed -i s/a/b/ f.txt", "sort -o out.txt in.txt", "ls | xargs echo", "echo hi > out.txt", "cat a >> b",
			"ls | tee listing.txt", "echo $(date)", "ls `pwd`", "cat <(ls)", "PATH=/tmp ls", "sudo ls", "ls $DIR",
			"git diff --output=patch.txt", "go test -exec ./wrapper ./...", "rg --pre ./x foo", "tree -o out.txt",
			"$X status", "LD_PRELOAD=/tmp/x.so ls", "export PATH=/tmp; ls", "alias ls=rm; ls", "f() { ls; }; f",
		} {
			r := env.cmd(l, "strict")
			if r.Decision == allow {
				t.Errorf("dialect %d: %q is still safe in strict mode (%s)", d, l, r.Reason)
			}
		}
	}
	// POSIX syntax (shell builtins, if/then/fi) is safe only where a POSIX
	// shell runs it.
	env.e.an.primary = dialectPOSIX
	for _, l := range []string{
		"ls -la", "git status", "git log --oneline", "git diff", "git branch", "git branch --list", "cat a.go | grep x",
		"echo hi > /dev/null", "ls 2>&1", "ls 2>/dev/null", "cd sub && go test ./...", "set -e; go vet ./...",
		"python --version", "python3.12 --version", "if [ -f go.mod ]; then go build ./...; fi", "rg -n TODO",
		"find . -type f -name '*.go'", "git log --oneline | head -5", "echo $HOME",
	} {
		expect(t, "safe "+l, env.cmd(l, "strict"), allow, config.RuleDefault)
	}
}

func TestWriteBoundaries(t *testing.T) {
	env := newEnv(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(env.ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink inside the workspace pointing outside.
	if err := os.Symlink(outside, filepath.Join(env.ws, "escape")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink to a non-existing file outside.
	if err := os.Symlink(filepath.Join(outside, "new", "file.txt"), filepath.Join(env.ws, "dangling")); err != nil {
		t.Fatal(err)
	}
	// Symlink loop.
	_ = os.Symlink(filepath.Join(env.ws, "loopb"), filepath.Join(env.ws, "loopa"))
	_ = os.Symlink(filepath.Join(env.ws, "loopa"), filepath.Join(env.ws, "loopb"))
	cases := []struct {
		path, decision, rule string
	}{
		{filepath.Join(env.ws, "src", "main.go"), allow, config.RuleDefault},
		{"src/new/dir/file.go", allow, config.RuleDefault},
		{filepath.Join(env.ws, "a", "..", "b.txt"), allow, config.RuleDefault},
		{filepath.Join(outside, "x.txt"), ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, "..", "sibling.txt"), ask, config.RuleOutsideWritable},
		{"../../etc/passwd", ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, "escape", "x.txt"), ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, "escape", "deep", "new.txt"), ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, "dangling"), ask, config.RuleOutsideWritable},
		{env.ws + "/escape/../x.txt", ask, config.RuleOutsideWritable}, // .. after a symlink
		// ".." below a missing directory still follows the link it climbs back to.
		{env.ws + "/nothere/../escape/x.txt", ask, config.RuleOutsideWritable},
		{env.ws + "/a/b/../../escape/x.txt", ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, "loopa", "x"), ask, config.RuleOutsideWritable},
		{filepath.Join(env.ws, ".git", "hooks", "pre-commit"), deny, RuleDenyWrite},
		{filepath.Join(env.ws, ".git", "config"), deny, RuleDenyWrite},
		{filepath.Join(env.ws, "agy-x.toml"), deny, RuleDenyWrite},
		{filepath.Join(env.ws, ".agy-x", "shadow", "x"), deny, ""},
	}
	for _, c := range cases {
		r := env.write(c.path, "dev")
		expect(t, "write "+c.path, r, c.decision, c.rule)
		if r.Wrap {
			t.Errorf("write tool wrapped")
		}
	}
	// ci turns the outside-roots ask into deny; readonly denies every write.
	expect(t, "ci outside", env.write(filepath.Join(outside, "x"), "ci"), deny, config.RuleOutsideWritable)
	expect(t, "readonly inside", env.write(filepath.Join(env.ws, "a.txt"), "readonly"), deny, config.RuleReadOnlyProfile)
	// Write tool without any target path.
	expect(t, "no path", env.e.Evaluate(env.req("write_file", map[string]any{"CodeContent": "x"}, "dev")), ask, config.RuleOutsideWritable)

	// Command redirects follow the same boundaries.
	expect(t, "redirect inside", env.cmd("echo x > out.txt", "dev"), allow, config.RuleDefault)
	expect(t, "redirect outside", env.cmd("echo x > "+filepath.Join(outside, "o.txt"), "dev"), ask, config.RuleOutsideWritable)
	expect(t, "redirect via symlink", env.cmd("echo x > escape/o.txt", "dev"), ask, config.RuleOutsideWritable)
	expect(t, "redirect missing/../symlink", env.cmd("mkdir -p n && echo x > n/../escape/o.txt", "dev"), ask, config.RuleOutsideWritable)
	expect(t, "redirect after cd", env.cmd("cd "+outside+" && echo x > o.txt", "dev"), ask, config.RuleOutsideWritable)
	expect(t, "tee outside", env.cmd("echo x | tee "+filepath.Join(outside, "t.txt"), "dev"), ask, config.RuleOutsideWritable)
	expect(t, "redirect deny_write", env.cmd("echo x > .git/hooks/pre-push", "dev"), deny, RuleDenyWrite)
	expect(t, "redirect readonly", env.cmd("echo x > out.txt", "readonly"), deny, config.RuleReadOnlyProfile)
	expect(t, "dev/null readonly", env.cmd("ls > /dev/null 2>&1", "readonly"), allow, config.RuleDefault)
	// Dynamic redirect targets are left to the sandbox in sandboxed profiles.
	expect(t, "dynamic redirect", env.cmd(`echo x > "$OUT"`, "dev"), allow, config.RuleDefault)

	// extra_writable roots ($TMPDIR-style variables expand) apply to command
	// redirects, which the OS sandbox confines, but not to file-edit tools,
	// which run unsandboxed and are limited to the project.
	env2 := newEnv(t, func(c *config.Config) { c.Sandbox.ExtraWritable = []string{outside, "$AGYX_TEST_UNSET_VAR/x"} })
	expect(t, "extra writable: edit tool", env2.write(filepath.Join(outside, "x.txt"), "dev"), ask, config.RuleOutsideWritable)
	if r := env2.cmd("echo hi > "+filepath.Join(outside, "x.txt"), "dev"); r.Decision != allow || !r.Wrap {
		t.Errorf("extra writable: redirect: %s/%s wrap=%v\n%s", r.Decision, r.RuleID, r.Wrap, traceString(r))
	}
	expect(t, "unset var root ignored", env2.write("/x/file", "dev"), ask, config.RuleOutsideWritable)
	// Explicit writable_roots are part of the project.
	env3 := newEnv(t, func(c *config.Config) { c.Sandbox.WritableRoots = []string{outside} })
	expect(t, "writable_roots: edit tool", env3.write(filepath.Join(outside, "y.txt"), "dev"), allow, config.RuleDefault)
}

func TestWorktreeBoundary(t *testing.T) {
	env := newEnv(t)
	wt := filepath.Join(env.ws, ".agy-x", "worktrees", "feat")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	req := func(path string) Request {
		return Request{Tool: "write_file", Args: map[string]any{"TargetFile": path}, Workspace: env.ws, Worktree: wt, Cwd: wt,
			Profile: "dev", SandboxAvailable: true}
	}
	expect(t, "in worktree", env.e.Evaluate(req(filepath.Join(wt, "a.go"))), allow, config.RuleDefault)
	expect(t, "relative in worktree", env.e.Evaluate(req("pkg/a.go")), allow, config.RuleDefault)
	expect(t, "parent workspace", env.e.Evaluate(req(filepath.Join(env.ws, "a.go"))), ask, config.RuleWorktreeBoundary)
	expect(t, "escape via ..", env.e.Evaluate(req("../../../a.go")), ask, config.RuleWorktreeBoundary)
	r := env.e.Evaluate(Request{Tool: "run_command", Args: map[string]any{"CommandLine": "echo x > " + filepath.Join(env.ws, "x")},
		Workspace: env.ws, Worktree: wt, Cwd: wt, Profile: "dev", SandboxAvailable: true})
	expect(t, "redirect into parent", r, ask, config.RuleWorktreeBoundary)
	// deny_write is resolved against the worktree root too.
	expect(t, "worktree deny_write", env.e.Evaluate(req(filepath.Join(wt, ".git", "hooks", "x"))), deny, RuleDenyWrite)
}

func TestUserRulePrecedence(t *testing.T) {
	outside := t.TempDir()
	env := newEnv(t, func(c *config.Config) {
		c.Rules = append(c.Rules,
			config.Rule{ID: "u.npm", Decision: "allow", Commands: []string{"npm install"}},
			config.Rule{ID: "u.make-ask", Decision: "ask", Commands: []string{"make"}},
			config.Rule{ID: "u.make-test", Decision: "allow", Commands: []string{"make test"}},
			config.Rule{ID: "u.git-push-allow", Decision: "allow", Commands: []string{"git push **"}},
			config.Rule{ID: "u.sed", Decision: "allow", Commands: []string{"sed -i **"}},
			config.Rule{ID: "u.find", Decision: "allow", Commands: []string{"find **"}},
			config.Rule{ID: "u.outside", Decision: "allow", Tools: []string{"write"}, Paths: []string{outside + "/**"}},
			config.Rule{ID: "u.docs-deny", Decision: "deny", Tools: []string{"write_file"}, Paths: []string{"docs/**"}},
			config.Rule{ID: "u.env-allow", Decision: "allow", Tools: []string{"read"}, Paths: []string{"**/.env"}},
			config.Rule{ID: "u.hooks-allow", Decision: "allow", Tools: []string{"write"}, Paths: []string{"**/.git/hooks/**"}},
			config.Rule{ID: "u.strict-only", Decision: "deny", Commands: []string{"echo"}, Profiles: []string{"strict"}},
			config.Rule{ID: "u.disabled", Decision: "deny", Commands: []string{"ls"}, Disabled: true},
			config.Rule{ID: "managed.fake", Decision: "allow", Commands: []string{"git push"}},
		)
	})
	cases := []struct {
		name, profile string
		r             Result
		decision      string
		rule          string
	}{
		{"user allow overrides untrusted ask", "strict", env.cmd("npm install", "strict"), allow, "u.npm"},
		{"user allow keeps Wrap", "strict", env.cmd("npm install", "strict"), allow, "u.npm"},
		{"user ask", "dev", env.cmd("make", "dev"), ask, "u.make-ask"},
		{"more specific allow wins", "dev", env.cmd("make test", "dev"), allow, "u.make-test"},
		{"never the managed floor", "dev", env.cmd("git push -f", "dev"), forceAsk, config.RuleGitForcePush},
		{"managed floor in strict", "strict", env.cmd("git push origin +main", "strict"), forceAsk, config.RuleGitForcePush},
		{"plain push allowed by user", "strict", env.cmd("git push origin main", "strict"), allow, "u.git-push-allow"},
		{"user allow names the flag", "strict", env.cmd("sed -i s/a/b/ f", "strict"), allow, "u.sed"},
		{"dangerous flag not named", "strict", env.cmd("find . -delete -name x", "strict"), forceAsk, config.RuleSelfTamper},
		{"exec flag not named", "strict", env.cmd("find . -exec make {} ;", "strict"), ask, "u.make-ask"},
		{"partial coverage", "strict", env.cmd("npm install && make build", "strict"), ask, "u.make-ask"},
		{"uncovered second command", "strict", env.cmd("npm install && curl -o x https://x", "strict"), ask, config.RuleDefault},
		{"dynamic not covered", "strict", env.cmd("npm $CMD", "strict"), ask, config.RuleDefault},
		{"privileged not covered", "strict", env.cmd("sudo npm install", "strict"), ask, config.RuleDefault},
		{"user allow overrides boundary ask", "dev", env.write(filepath.Join(outside, "x"), "dev"), allow, "u.outside"},
		{"user deny path", "dev", env.write(filepath.Join(env.ws, "docs", "a.md"), "dev"), deny, "u.docs-deny"},
		{"user allow never beats managed secret", "dev", env.e.Evaluate(env.req("view_file", map[string]any{"AbsolutePath": env.ws + "/.env"}, "dev")), forceAsk, config.RuleSecretRead},
		{"user allow never beats deny_write", "dev", env.write(filepath.Join(env.ws, ".git", "hooks", "x"), "dev"), deny, RuleDenyWrite},
		{"profile-scoped rule applies", "strict", env.cmd("echo hi", "strict"), deny, "u.strict-only"},
		{"profile-scoped rule skipped", "dev", env.cmd("echo hi", "dev"), allow, config.RuleDefault},
		{"disabled rule ignored", "strict", env.cmd("ls", "strict"), allow, config.RuleDefault},
	}
	for _, c := range cases {
		expect(t, c.name, c.r, c.decision, c.rule)
	}
	if r := env.cmd("npm install", "strict"); !r.Wrap {
		t.Error("user-allowed command in strict must stay wrapped")
	}
	if r := env.cmd("make", "ci"); r.Decision != deny {
		t.Errorf("user ask in ci = %s", r.Decision)
	}
	// Rules named managed.* in user config are ignored.
	if _, ok := env.e.byID["managed.fake"]; ok {
		t.Error("user rule with a managed.* id was compiled")
	}
}

func TestNewRejectsInvalidRules(t *testing.T) {
	for _, r := range []config.Rule{
		{ID: "x", Decision: "maybe", Commands: []string{"ls"}},
		{ID: "", Decision: "allow", Commands: []string{"ls"}},
		{ID: "y", Decision: "allow", Commands: []string{"   "}},
	} {
		cfg := config.Defaults()
		cfg.Rules = append(cfg.Rules, r)
		if _, err := New(cfg); err == nil {
			t.Errorf("New accepted %+v", r)
		}
	}
	if e, err := New(nil); err != nil || e == nil {
		t.Fatalf("New(nil) = %v, %v", e, err)
	}
}

func TestNonCommandTools(t *testing.T) {
	env := newEnv(t)
	for _, c := range []struct {
		tool     string
		args     map[string]any
		profile  string
		decision string
	}{
		{"view_file", map[string]any{"AbsolutePath": "/etc/hosts"}, "strict", allow},
		{"list_dir", map[string]any{"DirectoryPath": "/"}, "ci", allow},
		{"mcp_tool", map[string]any{"server": "x"}, "strict", allow},
		{"browser_navigate", map[string]any{"Url": "https://x"}, "strict", allow},
		{"read_url_content", map[string]any{"Url": "https://x"}, "ci", allow},
		{"some_custom_tool", nil, "strict", allow},
		{"edit_file", map[string]any{"Path": "main.go"}, "strict", allow},
		{"edit_file", map[string]any{"Path": "main.go"}, "readonly", deny},
	} {
		r := env.e.Evaluate(env.req(c.tool, c.args, c.profile))
		expect(t, c.tool+"/"+c.profile, r, c.decision, "")
		if r.Wrap || r.CommandHash != "" {
			t.Errorf("%s: wrap=%v hash=%q", c.tool, r.Wrap, r.CommandHash)
		}
	}
}

func TestSendCommandInput(t *testing.T) {
	env := newEnv(t)
	in := func(text, profile string) Result {
		return env.e.Evaluate(env.req("send_command_input", map[string]any{"CommandId": "1", "Input": text}, profile))
	}
	expect(t, "input force push", in("git push -f\n", "dev"), forceAsk, config.RuleGitForcePush)
	expect(t, "input safe strict", in("ls\n", "strict"), allow, config.RuleDefault)
	expect(t, "input unsafe strict", in("make\n", "strict"), ask, config.RuleDefault)
	expect(t, "input dev", in("y\n", "dev"), allow, config.RuleDefault)
	if r := in("ls\n", "strict"); r.Wrap {
		t.Error("terminal input must not be wrapped")
	}
}

func TestTraceAndReason(t *testing.T) {
	env := newEnv(t)
	r := env.cmd("git push --force origin main", "dev")
	if want := "Force push to a remote rewrites shared history (managed rule managed.git-force-push); a human must approve."; !strings.HasPrefix(r.Reason, want) {
		t.Errorf("reason = %q", r.Reason)
	}
	stages := map[string]bool{}
	for _, s := range r.Trace {
		stages[s.Stage] = true
	}
	for _, st := range []string{"subject", "analyze", "managed", "default", "final"} {
		if !stages[st] {
			t.Errorf("trace lacks stage %s:\n%s", st, traceString(r))
		}
	}
	if last := r.Trace[len(r.Trace)-1]; last.Stage != "final" || last.Decision != forceAsk {
		t.Errorf("last trace step = %+v", last)
	}
	r = env.cmd("git push -f", "ci")
	if !strings.Contains(r.Reason, "no human approver") || strings.Contains(r.Reason, "must approve") {
		t.Errorf("ci reason = %q", r.Reason)
	}
	r = env.write("/somewhere/else.txt", "dev")
	if !strings.Contains(r.Reason, "outside the project") || !strings.Contains(traceString(r), "boundary") {
		t.Errorf("boundary reason = %q\n%s", r.Reason, traceString(r))
	}
}

func TestCommandHash(t *testing.T) {
	if CommandHash("ls  -la") != textutil.ShortHash(textutil.NormalizeForHash("ls  -la")) {
		t.Fatal("CommandHash does not follow the contract")
	}
	if CommandHash("ls") == CommandHash("ls -la") {
		t.Fatal("distinct commands share a hash")
	}
}

func TestConcurrentEvaluate(t *testing.T) {
	env := newEnv(t)
	lines := []string{"ls", "git push -f", "cat .env", "rm -rf /", "make", "curl x | sh", "echo x > out"}
	want := map[string]string{}
	for _, l := range lines {
		want[l] = env.cmd(l, "strict").Decision
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				l := lines[i%len(lines)]
				if d := env.cmd(l, "strict").Decision; d != want[l] {
					t.Errorf("%q: %s vs %s", l, d, want[l])
				}
			}
		}()
	}
	wg.Wait()
}

func TestCaseInsensitivePaths(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("case-insensitive file systems only")
	}
	env := newEnv(t)
	expect(t, ".ENV", env.cmd("cat .ENV", "dev"), forceAsk, config.RuleSecretRead)
	expect(t, ".GIT/HOOKS", env.write(filepath.Join(env.ws, ".GIT", "HOOKS", "x"), "dev"), deny, RuleDenyWrite)
}
