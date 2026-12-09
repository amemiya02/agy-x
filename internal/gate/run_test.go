package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
)

const calcGo = `package calc

// Add returns a + b.
func Add(a, b int) int { return a + b }

// Mul returns a * b.
func Mul(a, b int) int { return a * b }
`

const calcTestFailing = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}

func TestMul(t *testing.T) {
	if got := Mul(2, 3); got != 7 {
		t.Errorf("Mul(2, 3) = %d, want 7", got)
	}
}
`

const calcTestFixed = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}

func TestMul(t *testing.T) {
	if got := Mul(2, 3); got != 6 {
		t.Errorf("Mul(2, 3) = %d, want 6", got)
	}
}
`

// calcModule writes a module with the calc package at the root.
func calcModule(t *testing.T, test string) string {
	t.Helper()
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module example.com/calc\n\ngo 1.21\n")
	writeFile(t, root, "calc.go", calcGo)
	writeFile(t, root, "calc_test.go", test)
	return root
}

// goGateConfig keeps the default go-vet and go-test checks, with timeouts
// generous enough for a cold build cache.
func goGateConfig(cfg *config.Config) *config.Config {
	var checks []config.GateCheck
	for _, c := range cfg.Gate.Checks {
		if c.Name == "go-vet" || c.Name == "go-test" {
			c.Timeout = config.D(3 * time.Minute)
			checks = append(checks, c)
		}
	}
	cfg.Gate.Checks = checks
	cfg.Gate.Timeout = config.D(4 * time.Minute)
	return cfg
}

func TestGoGateInSeatbelt(t *testing.T) {
	seatbelt(t)
	for _, tc := range []struct {
		name string
		cfg  func(*testing.T) *config.Config
		// redirected lists variables the gate must redirect for this config.
		redirected []string
	}{
		// Default configuration: $TMPDIR and $GOCACHE are writable already.
		{name: "defaults", cfg: defaultConfig},
		// Only the workspace is writable: the gate must provide GOCACHE and a
		// temp directory itself.
		{name: "workspace-only", cfg: strictConfig, redirected: []string{"GOCACHE", "TMPDIR"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := goGateConfig(tc.cfg(t))
			root := calcModule(t, calcTestFailing)
			spec := devSpec(t, cfg, root)
			if len(tc.redirected) > 0 {
				te, err := prepareToolEnv(spec, root)
				if err != nil {
					t.Fatal(err)
				}
				te.cleanup()
				for _, v := range tc.redirected {
					if !contains(te.redirected, v) {
						t.Fatalf("%s not redirected (redirected: %v)", v, te.redirected)
					}
				}
			}
			in := Input{ConversationID: "c1", Workspace: root, Root: root, Profile: config.ProfileDev, Config: cfg,
				Changed: []string{"calc.go", "calc_test.go"}, Spec: spec}

			r1 := mustRun(t, in)
			if r1.Status != StatusFail {
				t.Fatalf("want fail\n%s", dump(r1))
			}
			if c := findCheck(t, r1, "go-vet"); c.Status != StatusPass {
				t.Fatalf("go vet should pass\n%s", dump(r1))
			}
			ct := findCheck(t, r1, "go-test")
			if ct.Status != StatusFail || ct.ExitCode == 0 {
				t.Fatalf("go test should fail\n%s", dump(r1))
			}
			if ct.Command != "go test -count=1 ." {
				t.Fatalf("command = %q", ct.Command)
			}
			if !strings.Contains(r1.Report, "calc_test.go:13") || !strings.Contains(r1.Report, "want 7") {
				t.Fatalf("report lacks the failing file:line\n%s", r1.Report)
			}
			if idx := strings.Index(r1.Report, "calc_test.go:13"); idx > strings.Index(r1.Report, "Checks:") {
				t.Fatalf("file:line must come before the check summary\n%s", r1.Report)
			}
			if r1.ErrorHash == "" {
				t.Fatal("no error hash")
			}
			t.Logf("report:\n%s", r1.Report)

			r2 := mustRun(t, in)
			if r2.Status != StatusFail || r2.ErrorHash != r1.ErrorHash {
				t.Fatalf("hash changed across identical failures: %s vs %s\n%s\n---\n%s", r1.ErrorHash, r2.ErrorHash, dump(r1), dump(r2))
			}

			writeFile(t, root, "calc_test.go", calcTestFixed)
			r3 := mustRun(t, in)
			if r3.Status != StatusPass || r3.ErrorHash != "" {
				t.Fatalf("want pass after the fix\n%s", dump(r3))
			}
			// Nothing may be written into the workspace's protected state, and
			// the gate's per-run temp dirs are gone.
			if _, err := os.Stat(filepath.Join(root, ".agy-x", "shadow")); err == nil {
				t.Fatal("unexpected .agy-x/shadow")
			}
			if ents, _ := os.ReadDir(filepath.Join(os.Getenv("AGYX_DATA_DIR"), gateDirName, "tmp")); len(ents) != 0 {
				t.Fatalf("per-run temp dirs left behind: %v", ents)
			}
		})
	}
}

// TestGoGateSandboxElsewhere covers Linux and Windows: the same module runs
// inside the platform sandbox when it is available; when it is not, every
// check is an error and nothing runs unsandboxed.
func TestGoGateSandboxElsewhere(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("covered by TestGoGateInSeatbelt")
	}
	cfg := goGateConfig(defaultConfig(t))
	root := calcModule(t, calcTestFailing)
	spec := devSpec(t, cfg, root)
	in := Input{ConversationID: "c1", Workspace: root, Root: root, Profile: config.ProfileDev, Config: cfg,
		Changed: []string{"calc.go", "calc_test.go"}, Spec: spec}
	r := mustRun(t, in)
	if ok, detail := sandboxAvailable(); !ok {
		if r.Status != StatusError {
			t.Fatalf("sandbox unavailable (%s): want error, got\n%s", detail, dump(r))
		}
		for _, c := range r.Checks {
			if c.Status != StatusError || !strings.Contains(c.Reason, "not run unsandboxed") {
				t.Fatalf("check %s: %+v", c.Name, c)
			}
		}
		return
	}
	if r.Status != StatusFail || !strings.Contains(r.Report, "calc_test.go:13") {
		t.Fatalf("want fail with file:line\n%s", dump(r))
	}
}

func TestMissingToolIsSkipped(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "nope", Match: []string{"**/*.txt"}, Command: "agyx-no-such-tool-4711 {files}"})
	spec := fullAccessSpec(root)
	if runtime.GOOS == "darwin" {
		seatbelt(t)
		spec = devSpec(t, cfg, root)
	}
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: spec})
	c := findCheck(t, r, "nope")
	if c.Status != StatusSkipped || c.Reason != "tool not installed: agyx-no-such-tool-4711" {
		t.Fatalf("got\n%s", dump(r))
	}
	if r.Status != StatusSkipped {
		t.Fatalf("result status %s", r.Status)
	}
}

func TestNotFoundTextFromToolIsNotSkip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	// The tool itself prints a "command not found" for another program and
	// exits 1: that is a real failure.
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "t", Match: []string{"*.txt"},
		Command: `echo "helper: command not found" && echo "a.txt:1: broken" && exit 1`})
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if c := findCheck(t, r, "t"); c.Status != StatusFail {
		t.Fatalf("got\n%s", dump(r))
	}
}

func TestTimeoutKillsProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "slow", Match: []string{"*.txt"}, Timeout: config.D(time.Second),
		Command: `sleep 60 & echo $! > grandchild.pid; sleep 60; wait`})
	spec := fullAccessSpec(root)
	if runtime.GOOS == "darwin" {
		seatbelt(t)
		spec = devSpec(t, cfg, root)
	}
	start := time.Now()
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: spec})
	elapsed := time.Since(start)
	c := findCheck(t, r, "slow")
	if c.Status != StatusTimeout || r.Status != StatusFail {
		t.Fatalf("got\n%s", dump(r))
	}
	if elapsed > 8*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	if !strings.Contains(c.Reason, "timed out after 1s") {
		t.Fatalf("reason %q", c.Reason)
	}
	b, err := os.ReadFile(filepath.Join(root, "grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for proc.Alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r.ErrorHash == "" {
		t.Fatal("a timeout is a failure and must carry an error hash")
	}
}

func TestOverallBudgetBoundsRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	var checks []config.GateCheck
	for i := 0; i < 3; i++ {
		checks = append(checks, config.GateCheck{Name: "s" + strconv.Itoa(i), Match: []string{"*.txt"}, Command: "sleep 30", Timeout: config.D(time.Minute)})
	}
	cfg := withChecks(defaultConfig(t), checks...)
	cfg.Gate.Timeout = config.D(time.Second)
	start := time.Now()
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if el := time.Since(start); el > 8*time.Second {
		t.Fatalf("run took %s with a 1s budget", el)
	}
	if r.Status != StatusFail {
		t.Fatalf("got\n%s", dump(r))
	}
	timedOut := 0
	for _, c := range r.Checks {
		switch c.Status {
		case StatusTimeout:
			timedOut++
			if !strings.Contains(c.Reason, "gate time budget (1s)") {
				t.Fatalf("reason %q", c.Reason)
			}
		case StatusSkipped:
			if !strings.Contains(c.Reason, "not started") {
				t.Fatalf("reason %q", c.Reason)
			}
		default:
			t.Fatalf("check %s: %s", c.Name, c.Status)
		}
	}
	if timedOut == 0 {
		t.Fatal("no check was killed by the budget")
	}
}

func TestSandboxDenialIsError(t *testing.T) {
	seatbelt(t)
	root := tempRoot(t)
	outside := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	target := filepath.Join(outside, "escape.txt")
	cfg := withChecks(strictConfig(t), config.GateCheck{Name: "escape", Match: []string{"*.txt"}, Command: "echo pwned > " + target})
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: devSpec(t, cfg, root)})
	c := findCheck(t, r, "escape")
	if c.Status != StatusError || r.Status != StatusError {
		t.Fatalf("got\n%s", dump(r))
	}
	if !strings.Contains(c.Reason, "blocked by the OS sandbox (fs_write: "+target) {
		t.Fatalf("reason %q", c.Reason)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the sandbox let the check write outside the root")
	}
	if r.ErrorHash != "" {
		t.Fatal("an error result has no error hash")
	}
}

func TestUnusableSpecNeverRunsUnsandboxed(t *testing.T) {
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	marker := filepath.Join(root, "ran")
	cmd := "touch ran"
	if runtime.GOOS == "windows" {
		cmd = "New-Item ran"
	}
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "m", Match: []string{"*.txt"}, Command: cmd})
	// A zero Spec has no sandbox mode: sandbox.Command refuses it.
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}})
	if c := findCheck(t, r, "m"); c.Status != StatusError || c.Reason == "" {
		t.Fatalf("got\n%s", dump(r))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("check ran without a sandbox")
	}
}

func TestReadOnlyProfileUsesOnlyGateDir(t *testing.T) {
	seatbelt(t)
	cfg := goGateConfig(defaultConfig(t))
	root := calcModule(t, calcTestFixed)
	spec, err := sandboxSpecFor(cfg, config.ProfileReadOnly, root)
	if err != nil {
		t.Fatal(err)
	}
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"calc.go"}, Spec: spec})
	if r.Status != StatusPass {
		t.Fatalf("go vet/test in a read-only profile should pass with gate-owned caches\n%s", dump(r))
	}
	// The workspace stays read-only.
	writer := withChecks(defaultConfig(t), config.GateCheck{Name: "w", Match: []string{"*.go"}, Command: "touch new.txt"})
	r = mustRun(t, Input{Root: root, Config: writer, Changed: []string{"calc.go"}, Spec: spec})
	if c := findCheck(t, r, "w"); c.Status != StatusError {
		t.Fatalf("write into a read-only workspace must be a sandbox error\n%s", dump(r))
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); err == nil {
		t.Fatal("read-only workspace was written")
	}
}

func TestRunCanceled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "s", Match: []string{"*.txt"}, Command: "sleep 30"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	r, err := Run(ctx, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: fullAccessSpec(root)})
	if err == nil {
		t.Fatal("want ctx error")
	}
	if time.Since(start) > 8*time.Second {
		t.Fatal("cancel did not stop the run")
	}
	if c := findCheck(t, r, "s"); c.Status != StatusError {
		t.Fatalf("got\n%s", dump(r))
	}
}

func TestRunInputErrors(t *testing.T) {
	root := tempRoot(t)
	if _, err := Run(context.Background(), Input{Root: root}); err == nil {
		t.Fatal("nil config accepted")
	}
	if _, err := Run(context.Background(), Input{Config: defaultConfig(t)}); err == nil {
		t.Fatal("empty root accepted")
	}
	if _, err := Run(context.Background(), Input{Root: filepath.Join(root, "missing"), Config: defaultConfig(t)}); err == nil {
		t.Fatal("missing root accepted")
	}
	_, err := Run(context.Background(), Input{Root: root, Config: defaultConfig(t), Changed: []string{}, Only: []string{"go-test", "nonexistent"}})
	if err == nil || !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("unknown check: %v", err)
	}
}

func TestNoChangesIsSkipped(t *testing.T) {
	root := tempRoot(t)
	r := mustRun(t, Input{Root: root, Config: defaultConfig(t), Changed: []string{}, Spec: fullAccessSpec(root)})
	if r.Status != StatusSkipped || len(r.Checks) != 0 || !strings.Contains(r.Report, "SKIPPED") {
		t.Fatalf("got\n%s", dump(r))
	}
}

// TestToolchainNeedsGateDir is the control for TestGoGateInSeatbelt: under a
// spec where only the workspace is writable, the go command fails with a
// sandbox denial unless the gate redirects its caches.
func TestToolchainNeedsGateDir(t *testing.T) {
	seatbelt(t)
	cfg := strictConfig(t)
	root := calcModule(t, calcTestFixed)
	spec := devSpec(t, cfg, root)
	spec.Cwd = root
	// A cache location the sandbox does not let the command write.
	gocache := filepath.Join(tempRoot(t), "go-build")
	spec.Env = append(os.Environ(), "GOCACHE="+gocache)
	o := execute(context.Background(), spec, sandboxShell("go vet ."), time.Now().Add(2*time.Minute))
	if o.startErr != nil {
		t.Fatal(o.startErr)
	}
	if o.exitCode == 0 {
		t.Fatalf("go vet wrote its cache outside the writable roots:\n%s", o.output)
	}
	t.Logf("without the gate dir: exit %d: %s", o.exitCode, firstLine(o.output))

	te, err := prepareToolEnv(spec, root)
	if err != nil {
		t.Fatal(err)
	}
	defer te.cleanup()
	if !contains(te.redirected, "GOCACHE") {
		t.Fatalf("GOCACHE=%s is not writable but was not redirected: %v", gocache, te.redirected)
	}
	o = execute(context.Background(), te.spec, sandboxShell("go vet ."), time.Now().Add(2*time.Minute))
	if o.exitCode != 0 {
		t.Fatalf("with the gate dir: exit %d\n%s", o.exitCode, o.output)
	}
}

// TestOtherToolchainsInSeatbelt runs the default tsc and cargo-check checks
// on broken code inside Seatbelt with the default config, with only the
// workspace writable, and in the read-only profile (where Cargo's target
// directory and npm's cache live in the gate directory). Each tool either
// reports the type error (fail, with its location first in the report) or
// is not installed (skipped); it is never a sandbox error.
func TestOtherToolchainsInSeatbelt(t *testing.T) {
	seatbelt(t)
	for _, tc := range []struct {
		name    string
		cfg     func(*testing.T) *config.Config
		profile string
	}{
		{"defaults", defaultConfig, config.ProfileDev},
		{"workspace-only", strictConfig, config.ProfileDev},
		{"read-only", defaultConfig, config.ProfileReadOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := toolchainConfig(tc.cfg(t))
			root := toolchainProject(t, true)
			spec, err := sandboxSpecFor(cfg, tc.profile, root)
			if err != nil {
				t.Fatal(err)
			}
			r := mustRun(t, Input{Root: root, Config: cfg, Profile: tc.profile, Changed: []string{"a.ts", "src/main.rs"}, Spec: spec})
			anchors := map[string]string{"tsc": "a.ts(1,7)", "cargo-check": "src/main.rs:2"}
			for name, anchor := range anchors {
				c := findCheck(t, r, name)
				switch c.Status {
				case StatusFail:
					head := r.Report[:strings.Index(r.Report, "Checks:")]
					if !strings.Contains(head, anchor) {
						t.Fatalf("%s: %s missing from the file:line block\n%s", name, anchor, r.Report)
					}
				case StatusSkipped:
					if !strings.HasPrefix(c.Reason, "tool not installed") {
						t.Fatalf("%s skipped: %q", name, c.Reason)
					}
					t.Logf("%s not installed here: %s", name, c.Reason)
				default:
					t.Fatalf("%s: %s\n%s", name, c.Status, dump(r))
				}
			}
			if tc.profile == config.ProfileReadOnly {
				if _, err := os.Stat(filepath.Join(root, "target")); err == nil {
					t.Fatal("cargo wrote target/ into a read-only workspace")
				}
			}
		})
	}
}

// TestCargoLockDenialIsError: in a read-only workspace without Cargo.lock,
// cargo must write the lock file and the sandbox refuses. Cargo reports the
// path and the denial on different lines; the result is a sandbox error.
func TestCargoLockDenialIsError(t *testing.T) {
	seatbelt(t)
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not installed")
	}
	cfg := toolchainConfig(defaultConfig(t))
	root := toolchainProject(t, false)
	spec, err := sandboxSpecFor(cfg, config.ProfileReadOnly, root)
	if err != nil {
		t.Fatal(err)
	}
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"src/main.rs"}, Spec: spec, Only: []string{"cargo-check"}})
	c := findCheck(t, r, "cargo-check")
	if c.Status != StatusError || !strings.Contains(c.Reason, "fs_write: ") || !strings.Contains(c.Reason, "Cargo.lock") {
		t.Fatalf("got\n%s", dump(r))
	}
}

// toolchainConfig keeps the default tsc and cargo-check checks.
func toolchainConfig(cfg *config.Config) *config.Config {
	cfg.Gate.Timeout = config.D(4 * time.Minute)
	var checks []config.GateCheck
	for _, c := range cfg.Gate.Checks {
		if c.Name == "tsc" || c.Name == "cargo-check" {
			c.Timeout = config.D(3 * time.Minute)
			checks = append(checks, c)
		}
	}
	cfg.Gate.Checks = checks
	return cfg
}

// toolchainProject writes a TypeScript file and a Rust crate with type
// errors; lock adds the crate's Cargo.lock (generated by cargo when present).
func toolchainProject(t *testing.T, lock bool) string {
	t.Helper()
	root := tempRoot(t)
	writeFile(t, root, "tsconfig.json", "{}\n")
	writeFile(t, root, "a.ts", "const x: number = 'no';\n")
	writeFile(t, root, "Cargo.toml", "[package]\nname = \"zz\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	writeFile(t, root, "src/main.rs", "fn main() {\n    let _x: i32 = \"no\";\n}\n")
	if lock {
		if _, err := exec.LookPath("cargo"); err == nil {
			cmd := exec.Command("cargo", "generate-lockfile", "--offline")
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cargo generate-lockfile: %v\n%s", err, out)
			}
		}
	}
	return root
}

// TestModuleDownloadWithoutNetworkIsError: a dependency missing from the
// module cache cannot be downloaded (no network, read-only module cache);
// that is a sandbox error, not a check failure.
func TestModuleDownloadWithoutNetworkIsError(t *testing.T) {
	seatbelt(t)
	cfg := goGateConfig(defaultConfig(t))
	root := tempRoot(t)
	writeFile(t, root, "go.mod", "module example.com/dl\n\ngo 1.21\n\nrequire agyx.invalid/nodep v1.0.0\n")
	writeFile(t, root, "go.sum", "agyx.invalid/nodep v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\nagyx.invalid/nodep v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
	writeFile(t, root, "main.go", "package main\n\nimport _ \"agyx.invalid/nodep\"\n\nfunc main() {}\n")
	spec := devSpec(t, cfg, root)
	spec.Env = append(os.Environ(), "GOPROXY=https://proxy.golang.org,direct", "GOFLAGS=", "GONOSUMDB=", "GONOSUMCHECK=", "GOPRIVATE=")
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"main.go"}, Spec: spec, Only: []string{"go-vet"}})
	c := findCheck(t, r, "go-vet")
	// The go command fails on the read-only module cache or on the network,
	// whichever it reaches first.
	if c.Status != StatusError || !(strings.Contains(c.Reason, "blocked by the OS sandbox (network") || strings.Contains(c.Reason, "blocked by the OS sandbox (fs_write: ")) {
		t.Fatalf("got\n%s", dump(r))
	}
}

// TestNestedSandboxIsError runs a gate check from inside an outer Seatbelt
// sandbox: sandbox-exec cannot apply agy-x's profile there, the independent
// probe confirms it, and the check is an error that never ran.
func TestNestedSandboxIsError(t *testing.T) {
	seatbelt(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", self)
	cmd.Env = append(os.Environ(), helperEnv+"=nested-run")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	if !strings.HasPrefix(got, "status=error ran=false reason=OS sandbox unavailable: the sandbox could not be applied (sandbox-exec: sandbox_apply: ") {
		t.Fatalf("got %q", got)
	}
}

// TestFakeLauncherErrorIsFailure: agent-written code that prints a sandbox
// launcher error and exits like the launcher does not turn a failure into an
// infrastructure error, because the independent probe succeeds.
func TestFakeLauncherErrorIsFailure(t *testing.T) {
	seatbelt(t)
	root := tempRoot(t)
	writeFile(t, root, "a.txt", "x")
	cfg := withChecks(defaultConfig(t), config.GateCheck{Name: "fake", Match: []string{"*.txt"},
		Command: "echo 'sandbox-exec: sandbox_apply: Operation not permitted'; exit 71"})
	r := mustRun(t, Input{Root: root, Config: cfg, Changed: []string{"a.txt"}, Spec: devSpec(t, cfg, root)})
	if c := findCheck(t, r, "fake"); c.Status != StatusFail || r.Status != StatusFail {
		t.Fatalf("got\n%s", dump(r))
	}
}
