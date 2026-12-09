package codeintel

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
)

// testConfig returns an enabled pool configuration with the given servers.
func testConfig(servers map[string]config.LSPServer) config.CodeIntelConfig {
	return config.CodeIntelConfig{Enabled: true, Servers: servers}
}

// testExe returns the absolute path of the running test binary (it doubles
// as the fake language server, see fakelsp_test.go).
func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		t.Fatal(err)
	}
	return exe
}

// exeSuffix is the extension a link to testExe needs to be runnable: Windows
// starts only files with a PATHEXT extension.
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// fakeHarness is a workspace plus a fake language server configuration whose
// traffic is logged to a file.
type fakeHarness struct {
	t     *testing.T
	ws    string
	log   string
	state string
	dir   string
}

func newFakeHarness(t *testing.T) *fakeHarness {
	t.Helper()
	dir := canonTempDir(t)
	ws := filepath.Join(dir, "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeHarness{t: t, ws: ws, dir: dir, log: filepath.Join(dir, "lsp.log"), state: filepath.Join(dir, "starts")}
}

// server returns a configuration for the fake server handling exts.
func (h *fakeHarness) server(exts []string, opts ...string) config.LSPServer {
	args := []string{testExe(h.t), fakeLSPFlag, "log=" + h.log, "state=" + h.state}
	args = append(args, opts...)
	return config.LSPServer{Command: args, Extensions: exts, LanguageID: "fake", RootMarkers: []string{"fake.mod"}}
}

// pool builds a pool whose "fake" server handles .fk files, with lifecycle
// timings shortened for tests.
func (h *fakeHarness) pool(opts ...string) *Pool {
	h.t.Helper()
	p := NewPool(testConfig(map[string]config.LSPServer{"fake": h.server([]string{".fk"}, opts...)}), nil)
	shortenTimings(p)
	h.t.Cleanup(func() { p.Close() })
	return p
}

func shortenTimings(p *Pool) {
	p.t.initTimeout = 10 * time.Second
	p.t.shutdownTimeout = 2 * time.Second
	p.t.exitWait = time.Second
	p.t.killGrace = 200 * time.Millisecond
	p.t.backoffBase = 20 * time.Millisecond
	p.t.backoffMax = 100 * time.Millisecond
	p.t.quiescentWait = 5 * time.Second
}

func (h *fakeHarness) write(name, content string) string {
	h.t.Helper()
	p := filepath.Join(h.ws, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// logEntry is one line of the fake server's log.
type logEntry struct {
	Dir    string          `json:"dir"`
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
	Params map[string]any  `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
	Env    []string        `json:"env"`
	PID    int             `json:"pid"`
	Start  int             `json:"start"`
}

var logMu sync.Mutex

func (h *fakeHarness) entries() []logEntry {
	h.t.Helper()
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.Open(h.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	var out []logEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e logEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// messages returns the logged client→server messages with method.
func (h *fakeHarness) messages(method string) []logEntry {
	var out []logEntry
	for _, e := range h.entries() {
		if e.Dir == "in" && e.Method == method {
			out = append(out, e)
		}
	}
	return out
}

// waitFor polls cond until it holds or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serverPIDs returns the pids of every fake server process started so far.
func (h *fakeHarness) serverPIDs() []int {
	var out []int
	for _, e := range h.entries() {
		if e.Dir == "env" {
			out = append(out, e.PID)
		}
	}
	return out
}

// assertNoLeaks fails when any process started by the harness (servers and
// their recorded children) is still alive.
func (h *fakeHarness) assertNoLeaks(extra ...int) {
	h.t.Helper()
	pids := append(h.serverPIDs(), extra...)
	waitFor(h.t, 10*time.Second, "server processes to exit", func() bool {
		for _, pid := range pids {
			if proc.Alive(pid) {
				return false
			}
		}
		return true
	})
}

func stateOf(p *Pool) string {
	var parts []string
	for _, s := range p.Status() {
		parts = append(parts, s.State)
	}
	return strings.Join(parts, ",")
}
