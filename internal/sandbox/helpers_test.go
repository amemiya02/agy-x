package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
)

// Environment variable that turns the test binary into a helper program.
const helperEnv = "AGYX_SBX_TEST_HELPER"

func TestMain(m *testing.M) {
	// Re-exec entry points: the Linux Landlock helper and the nested-sandbox
	// scenario both run this test binary as `<bin> sbx ...`.
	if len(os.Args) > 1 && os.Args[1] == "sbx" {
		os.Exit(Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(runHelper(mode, os.Args))
	}
	os.Exit(m.Run())
}

// runHelper implements small probes executed inside the sandbox by the test
// binary itself, so tests do not depend on external interpreters.
func runHelper(mode string, args []string) int {
	arg := os.Getenv("AGYX_SBX_TEST_ARG")
	switch mode {
	case "dial-unix":
		c, err := net.DialTimeout("unix", arg, 2*time.Second)
		if err != nil {
			fmt.Println("dial-error:", err)
			return 3
		}
		c.Close()
		fmt.Println("dial-ok")
		return 0
	case "dial-tcp":
		c, err := net.DialTimeout("tcp", arg, 2*time.Second)
		if err != nil {
			fmt.Println("dial-error:", err)
			return 3
		}
		c.Close()
		fmt.Println("dial-ok")
		return 0
	case "lookup":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := net.DefaultResolver.LookupHost(ctx, arg)
		if err != nil {
			fmt.Println("lookup-error:", err)
			return 3
		}
		fmt.Println("lookup-ok")
		return 0
	case "listen-unix":
		l, err := net.Listen("unix", arg)
		if err != nil {
			fmt.Println("listen-error:", err)
			return 3
		}
		defer l.Close()
		go func() {
			if c, err := l.Accept(); err == nil {
				c.Close()
			}
		}()
		c, err := net.DialTimeout("unix", arg, 2*time.Second)
		if err != nil {
			fmt.Println("dial-error:", err)
			return 3
		}
		c.Close()
		fmt.Println("unix-roundtrip-ok")
		return 0
	case "nested-main":
		// Runs Main as `agy-x sbx` would, from inside an outer sandbox.
		return Main(strings.Split(arg, "\x1f"), os.Stdin, os.Stdout, os.Stderr)
	case "nested-probe":
		c := probePlatform()
		fmt.Printf("nested=%v available=%v\n", c.Nested, c.Available)
		return 0
	}
	fmt.Fprintln(os.Stderr, "unknown helper", mode)
	return 2
}

// testConfig returns built-in defaults with machine-wide writable locations
// removed so that temp directories are "outside" unless a test adds them.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Sandbox.ExtraWritable = nil
	cfg.Sandbox.WritableRoots = nil
	cfg.Sandbox.DenyRead = nil
	cfg.Sandbox.CommandTimeout = config.D(0)
	return cfg
}

// isolateDataDir points agy-x's data dir at a private temp dir.
func isolateDataDir(t *testing.T) string {
	t.Helper()
	d := canonicalLoose(t.TempDir())
	t.Setenv("AGYX_DATA_DIR", d)
	t.Setenv("AGYX_CONFIG", filepath.Join(d, "no-global-config.toml"))
	return d
}

// tempDir returns a canonical (symlink-resolved) temp directory.
func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

type runOutput struct {
	code   int
	stdout string
	stderr string
}

// runSandboxed runs argv under spec via Command + proc.Start.
func runSandboxed(t *testing.T, spec Spec, env []string, argv ...string) runOutput {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	spec.Env = env
	cmd, cleanup, err := Command(ctx, spec, argv)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	defer cleanup()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	g, err := proc.Start(cmd)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer g.Close()
	werr := g.Wait()
	code := 0
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		code = exitStatus(ee.ProcessState)
	} else if werr != nil {
		t.Fatalf("wait: %v", werr)
	}
	return runOutput{code: code, stdout: out.String(), stderr: errb.String()}
}

func sh(t *testing.T, spec Spec, script string, args ...string) runOutput {
	t.Helper()
	return runSandboxed(t, spec, nil, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
}

// helperEnvFor returns the environment that makes the test binary run mode.
func helperEnvFor(mode, arg string) []string {
	return append(os.Environ(), helperEnv+"="+mode, "AGYX_SBX_TEST_ARG="+arg)
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func itoa(i int) string { return strconv.Itoa(i) }

func contains(s []string, v string) bool {
	for _, e := range s {
		if e == v {
			return true
		}
	}
	return false
}
