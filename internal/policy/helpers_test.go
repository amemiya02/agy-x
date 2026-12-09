package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

// testEnv is a workspace in a temporary directory plus an engine.
type testEnv struct {
	t   *testing.T
	e   *Engine
	cfg *config.Config
	ws  string
}

// newEnv builds an engine from the default configuration. Extra writable
// roots are cleared so that temporary directories outside the workspace
// count as outside the writable roots.
func newEnv(t *testing.T, mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	cfg := config.Defaults()
	cfg.Sandbox.ExtraWritable = nil
	for _, m := range mutate {
		m(cfg)
	}
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ws := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	return &testEnv{t: t, e: e, cfg: cfg, ws: ws}
}

func (env *testEnv) req(tool string, args map[string]any, profile string) Request {
	return Request{Tool: tool, Args: args, Workspace: env.ws, Cwd: env.ws, Profile: profile, SandboxAvailable: true}
}

func (env *testEnv) cmd(line, profile string) Result {
	env.t.Helper()
	return env.e.Evaluate(env.req("run_command", map[string]any{"CommandLine": line, "Cwd": env.ws}, profile))
}

func (env *testEnv) write(path, profile string) Result {
	env.t.Helper()
	return env.e.Evaluate(env.req("write_file", map[string]any{"TargetFile": path, "CodeContent": "x"}, profile))
}

func (env *testEnv) file(rel, content string) string {
	env.t.Helper()
	p := filepath.Join(env.ws, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		env.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		env.t.Fatal(err)
	}
	return p
}

func traceString(r Result) string {
	var b strings.Builder
	for _, s := range r.Trace {
		b.WriteString(s.Stage + "|" + s.RuleID + "|" + s.Decision + "|" + s.Note + "\n")
	}
	return b.String()
}

func expect(t *testing.T, name string, r Result, decision, rule string) {
	t.Helper()
	if r.Decision != decision || (rule != "" && r.RuleID != rule) {
		t.Errorf("%s: got %s/%s, want %s/%s\nreason: %s\ntrace:\n%s", name, r.Decision, r.RuleID, decision, rule, r.Reason, traceString(r))
	}
}
