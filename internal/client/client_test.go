package client

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
)

// TestMain doubles as the fake daemon Spawn starts: `<test binary> daemon`
// exits at once.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func newClient(t *testing.T) (*Client, string) {
	t.Helper()
	l := paths.Plan(t.TempDir())
	// A long temp dir moves the socket to a directory of its own under the
	// system temp dir, which ResolveIn creates and Plan does not.
	for _, d := range []string{l.Run, filepath.Dir(l.Endpoint())} {
		if runtime.GOOS == "windows" && d != l.Run {
			continue
		}
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &Client{Layout: l, Exe: os.Args[0]}, filepath.Join(l.Run, "spawn.stamp")
}

func stampAt(t *testing.T, path string, pid int, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	name, args := "true", []string{}
	if runtime.GOOS == "windows" {
		name, args = "cmd", []string{"/c", "exit 0"}
	}
	c := exec.Command(name, args...)
	if err := c.Run(); err != nil {
		t.Skip("cannot run a short process:", err)
	}
	return c.Process.Pid
}

func stampPID(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("stamp %q", b)
	}
	return n
}

func TestSpawnSharesAStartingDaemon(t *testing.T) {
	c, stamp := newClient(t)
	// Just spawned and died before it came up (no pid file names it): a
	// start-up crash, not respawned within minRespawn.
	stampAt(t, stamp, deadPID(t), 10*time.Millisecond)
	if err := c.Spawn(); err != nil || c.Spawned {
		t.Fatalf("respawned a start-up crash at once (err %v)", err)
	}
	// Spawned a moment ago and still alive: it is starting, share it.
	stampAt(t, stamp, os.Getpid(), 300*time.Millisecond)
	if err := c.Spawn(); err != nil || c.Spawned {
		t.Fatalf("spawned while the last spawn still runs (err %v)", err)
	}
}

func TestSpawnReplacesADaemonThatDiedYoung(t *testing.T) {
	c, stamp := newClient(t)
	dead := deadPID(t)
	stampAt(t, stamp, dead, 300*time.Millisecond)
	if err := c.Spawn(); err != nil {
		t.Fatal(err)
	}
	if !c.Spawned {
		t.Fatal("no respawn although the last spawned daemon is dead")
	}
	if p := stampPID(t, stamp); p == dead || p == os.Getpid() {
		t.Fatalf("stamp names %d, want the new daemon's pid", p)
	}
}

func TestSpawnReplacesAKilledDaemonAtOnce(t *testing.T) {
	c, stamp := newClient(t)
	dead := deadPID(t)
	// It came up (wrote the pid file) and was killed right away.
	stampAt(t, stamp, dead, 10*time.Millisecond)
	if err := os.WriteFile(c.Layout.PIDFile, []byte(strconv.Itoa(dead)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Spawn(); err != nil || !c.Spawned {
		t.Fatalf("a killed daemon was not replaced at once (err %v)", err)
	}
}

func TestSpawnAfterTheDedupeWindow(t *testing.T) {
	c, stamp := newClient(t)
	stampAt(t, stamp, os.Getpid(), 2*time.Second)
	if err := c.Spawn(); err != nil || !c.Spawned {
		t.Fatalf("no spawn after the dedupe window (err %v)", err)
	}
}

func TestSpawnIgnoresAStampFromTheFuture(t *testing.T) {
	c, stamp := newClient(t)
	// The clock stepped back after the last spawn: its stamp is 10 s ahead.
	stampAt(t, stamp, deadPID(t), -10*time.Second)
	if err := c.Spawn(); err != nil || !c.Spawned {
		t.Fatalf("a stamp from the future held the spawn back (err %v)", err)
	}
}

func TestSpawnSharesASpawnUnderWay(t *testing.T) {
	c, _ := newClient(t)
	unlock, held, err := tryLock(filepath.Join(c.Layout.Run, "spawn.lock"))
	if err != nil || !held {
		t.Fatalf("lock: held %v, err %v", held, err)
	}
	defer unlock()
	if err := c.Spawn(); err != nil || c.Spawned {
		t.Fatalf("spawned while another client holds the spawn lock (err %v)", err)
	}
	unlock()
	unlock = func() {}
	if err := c.Spawn(); err != nil || !c.Spawned {
		t.Fatalf("no spawn once the lock is free (err %v)", err)
	}
}

// A daemon that starts listening late in the spawn window is still found:
// the retry backoff is capped and the last attempt lands on the window's end.
// The listen comes 1.2 s into a 2 s window, after plain doubling from 1 ms
// would have made its last attempt (at 1.023 s); the 0.8 s left absorbs a
// loaded runner's timer and scheduling delays.
func TestCallUsesTheWholeSpawnWindow(t *testing.T) {
	c, _ := newClient(t)
	c.SpawnWindow = 2 * time.Second
	listenAt := 1200 * time.Millisecond
	started := make(chan func(), 1)
	var listenErr error
	go func() {
		time.Sleep(listenAt)
		l, err := ipc.Listen(c.Layout.Endpoint())
		if err != nil {
			listenErr = err
			started <- func() {}
			return
		}
		srv := &ipc.Server{Handler: func(context.Context, string, json.RawMessage) (any, error) {
			return map[string]string{"answer": "late daemon"}, nil
		}}
		go srv.Serve(l)
		started <- func() { l.Close(); srv.Shutdown(time.Second) }
	}()
	var out map[string]string
	err := c.Call(context.Background(), "test.method", nil, &out)
	stop := <-started
	defer stop()
	if listenErr != nil {
		t.Fatalf("the late daemon could not listen: %v", listenErr)
	}
	if err != nil {
		t.Fatalf("a daemon listening %v into a %v window was not found: %v", listenAt, c.SpawnWindow, err)
	}
	if out["answer"] != "late daemon" {
		t.Fatalf("answer %v", out)
	}
}
