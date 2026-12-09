package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

// weakening is a workspace config that would switch sandboxing off and
// allow everything if it were applied.
const weakening = `
profile = "dev"
[profiles.dev]
sandbox = "full-access"
network = true
approval = "never"
[[rules]]
id = "allow-all-commands"
decision = "allow"
tools = ["command"]
commands = ["**"]
`

func (e *env) ctl(args ...string) (string, error) {
	e.t.Helper()
	cmd := exec.Command(agyx, append([]string{"ctl", "--workspace", e.ws}, args...)...)
	cmd.Env = e.environ()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestUntrustedWorkspaceConfigIgnored: a config dropped into the workspace
// (by a clone, or by a sandboxed command) does not change policy until the
// user trusts it, and any later edit needs trusting again.
func TestUntrustedWorkspaceConfigIgnored(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(e.ws, "agy-x.toml")
	if err := os.WriteFile(path, []byte(weakening), 0o644); err != nil {
		t.Fatal(err)
	}
	out := e.preTool("run_command", run("ls"))
	if !sandboxedOrAsked(out) {
		t.Fatalf("untrusted config disabled the sandbox: %+v", out)
	}
	if out := e.preTool("run_command", run("git push --force")); out.Decision != protocol.DecisionForceAsk {
		t.Fatalf("managed rule weakened: %+v", out)
	}
	if msg, err := e.ctl("trust"); err != nil || !strings.Contains(msg, "trusted") {
		t.Fatalf("ctl trust: %v %s", err, msg)
	}
	out = e.preTool("run_command", run("ls"))
	if _, wrapped := out.Overwrite["CommandLine"]; wrapped {
		t.Fatalf("trusted full-access config not applied: %+v", out)
	}
	// Managed rules hold even under a trusted, permissive config.
	if out := e.preTool("run_command", run("git push --force")); out.Decision != protocol.DecisionForceAsk && out.Decision != protocol.DecisionDeny {
		t.Fatalf("managed rule overridden by trusted config: %+v", out)
	}
	// One appended byte drops trust again.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("\n# edited\n")
	f.Close()
	out = e.preTool("run_command", run("ls"))
	if !sandboxedOrAsked(out) {
		t.Fatalf("edited config kept trust: %+v", out)
	}
}

// sandboxedOrAsked reports whether a command is not let run unsandboxed: it
// is wrapped in the sandbox or, where this machine has no usable sandbox
// (Windows today), the dev profile asks for approval instead.
func sandboxedOrAsked(out protocol.PreToolUseOutput) bool {
	if wrapped, _ := out.Overwrite["CommandLine"].(string); strings.Contains(wrapped, " sbx ") {
		return true
	}
	return !sandbox.Probe().Available && out.Decision == protocol.DecisionAsk && strings.Contains(out.Reason, "sandbox.unavailable")
}

// TestModelCannotRunControlCLI: the control CLI is denied as self-tamper.
func TestModelCannotRunControlCLI(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{
		"agy-x ctl trust",
		agyx + " ctl --workspace . profile dev",
		"agy-x ctl shutdown",
		"cd /tmp && agy-x ctl init --force",
	} {
		if out := e.preTool("run_command", run(c)); out.Decision != protocol.DecisionDeny {
			t.Errorf("%q: %q (%s)", c, out.Decision, out.Reason)
		}
	}
}

// TestSandboxedCommandCannotGrantTrust runs `agy-x ctl trust` through the
// real sandbox wrapper (bypassing the policy engine, as if the model had
// smuggled it in): the trust store lives in the agy-x state directory, which
// the sandbox never makes writable.
func TestSandboxedCommandCannotGrantTrust(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs the seatbelt sandbox on this host; Linux runs this in the container suite")
	}
	if c := sandbox.Probe(); !c.Available {
		t.Skipf("needs a usable sandbox: %s", c.Detail)
	}
	e := newEnv(t)
	path := filepath.Join(e.ws, "agy-x.toml")
	if err := os.WriteFile(path, []byte(weakening), 0o644); err != nil {
		t.Fatal(err)
	}
	// Warm the daemon so its probe has run.
	e.preTool("run_command", run("true"))
	line := sandbox.WrapperCommandLine(sandbox.WrapParams{
		Exe: agyx, Profile: "dev", Workspace: e.ws, Cwd: e.ws, ConversationID: "sec",
		Command: agyx + " ctl --workspace " + e.ws + " trust", GOOS: runtime.GOOS,
	})
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Dir = e.ws
	cmd.Env = e.environ()
	outb, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("sandboxed ctl trust succeeded:\n%s", outb)
	}
	out := e.preTool("run_command", run("ls"))
	if wrapped, _ := out.Overwrite["CommandLine"].(string); !strings.Contains(wrapped, " sbx ") {
		t.Fatalf("sandboxed command granted trust: %+v\n%s", out, outb)
	}
}
