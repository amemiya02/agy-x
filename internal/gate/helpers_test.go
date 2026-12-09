package gate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/sandbox"
	"github.com/amemiya02/agy-x/internal/store"
)

func TestMain(m *testing.M) {
	// Keep agy-x state (and the gate directory) out of the user's data dir.
	// The directory is shared by all tests so redirected caches stay warm.
	dir, err := os.MkdirTemp("", "agyx-gate-test-data-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Setenv(paths.EnvDataDir, dir)
	if os.Getenv(helperEnv) == "nested-run" {
		os.Exit(nestedRunHelper())
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// newStore opens a fresh store in a temp dir.
func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// writeFile writes content to root/rel, creating parent directories.
func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tempRoot returns a canonical temp directory.
func tempRoot(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// defaultConfig is the built-in configuration, as the daemon loads it.
func defaultConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Defaults()
	if cfg == nil || len(cfg.Gate.Checks) == 0 {
		t.Fatal("defaults have no gate checks")
	}
	return cfg
}

// strictConfig is the built-in configuration without any extra writable
// path: only the workspace is writable, so toolchain caches and the temp dir
// are read-only inside the sandbox unless the gate redirects them.
func strictConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := defaultConfig(t)
	cfg.Sandbox.ExtraWritable = nil
	cfg.Sandbox.WritableRoots = nil
	return cfg
}

// withChecks replaces the configured checks.
func withChecks(cfg *config.Config, checks ...config.GateCheck) *config.Config {
	cfg.Gate.Checks = checks
	return cfg
}

// devSpec derives the dev-profile sandbox spec for root from cfg.
func devSpec(t *testing.T, cfg *config.Config, root string) sandbox.Spec {
	t.Helper()
	spec, err := sandbox.SpecFor(cfg, config.ProfileDev, root, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// fullAccessSpec runs commands without the OS sandbox (explicitly).
func fullAccessSpec(root string) sandbox.Spec {
	return sandbox.Spec{Mode: config.SandboxFullAccess, Workspace: root, Cwd: root}
}

// seatbelt skips the test unless the real macOS sandbox can be used here.
func seatbelt(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("needs the macOS Seatbelt sandbox")
	}
	if c := sandbox.Probe(); !c.Available {
		t.Skipf("Seatbelt unavailable here: %s", c.Detail)
	}
}

// sandboxAvailable reports whether the platform sandbox can run commands.
func sandboxAvailable() (bool, string) {
	c := sandbox.Probe()
	return c.Available, c.Detail
}

// findCheck returns the named check result.
func findCheck(t *testing.T, r Result, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", name, r.Checks)
	return CheckResult{}
}

func mustRun(t *testing.T, in Input) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	r, err := Run(ctx, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

func dump(r Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "status=%s hash=%s files=%v\n", r.Status, r.ErrorHash, r.Files)
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "  %s: %s exit=%d reason=%q cmd=%q\n    output=%q\n", c.Name, c.Status, c.ExitCode, c.Reason, c.Command, c.Output)
	}
	b.WriteString("report:\n" + r.Report)
	return b.String()
}

// sandboxSpecFor derives the spec of profile for root from cfg.
func sandboxSpecFor(cfg *config.Config, profile, root string) (sandbox.Spec, error) {
	return sandbox.SpecFor(cfg, profile, root, "", "")
}

// sandboxShell is the argv the gate uses for a command line.
func sandboxShell(cmdline string) []string {
	return sandbox.ShellArgv(cmdline, "powershell")
}

func isWindows() bool { return runtime.GOOS == "windows" }

// readFile returns root/rel's content.
func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// helperEnv turns the test binary into a helper program.
const helperEnv = "AGYX_GATE_TEST_HELPER"

// nestedRunHelper runs one gate check under the dev profile and prints the
// check's status and reason. TestNestedSandboxIsError runs it inside an outer
// Seatbelt sandbox, where agy-x's own sandbox cannot be applied.
func nestedRunHelper() int {
	root, err := os.MkdirTemp("", "agyx-gate-nested-")
	if err != nil {
		fmt.Println("error:", err)
		return 2
	}
	defer os.RemoveAll(root)
	if root, err = filepath.EvalSymlinks(root); err != nil {
		fmt.Println("error:", err)
		return 2
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0o644); err != nil {
		fmt.Println("error:", err)
		return 2
	}
	cfg := config.Defaults()
	cfg.Gate.Checks = []config.GateCheck{{Name: "echo", Match: []string{"*.txt"}, Command: "echo ran > ran.txt"}}
	spec, err := sandbox.SpecFor(cfg, config.ProfileDev, root, "", "")
	if err != nil {
		fmt.Println("error:", err)
		return 2
	}
	r, err := Run(context.Background(), Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: spec})
	if err != nil {
		fmt.Println("error:", err)
		return 2
	}
	_, ranErr := os.Stat(filepath.Join(root, "ran.txt"))
	fmt.Printf("status=%s ran=%v reason=%s\n", r.Checks[0].Status, ranErr == nil, r.Checks[0].Reason)
	return 0
}
