// Package client talks to the agy-x daemon, auto-spawning it on demand.
//
// Callers on latency-critical paths (PreToolUse) pass a context deadline;
// Call never blocks past it. When the daemon is unavailable Call spawns it
// (detached, single-instance enforced by the daemon's lock) and retries with
// exponential backoff inside the spawn window (default 50 ms).
package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/ipc"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/protocol"
)

// DefaultSpawnWindow bounds how long Call keeps retrying after spawning.
const DefaultSpawnWindow = 50 * time.Millisecond

// ErrUnavailable means the daemon could not be reached within the budget.
var ErrUnavailable = errors.New("client: daemon unavailable")

// Client is a cheap value; create one per process.
type Client struct {
	Layout      *paths.Layout
	Exe         string        // agy-x executable used for spawning ("" = os.Executable)
	SpawnWindow time.Duration // 0 = DefaultSpawnWindow
	NoSpawn     bool
	// Spawned reports whether this client started a daemon (diagnostics).
	Spawned bool
}

// New resolves the layout for the current environment.
func New() (*Client, error) {
	l, err := paths.Resolve()
	if err != nil {
		return nil, err
	}
	return &Client{Layout: l}, nil
}

// NewPlanned resolves the layout without creating directories (for
// latency-sensitive callers like hooks; Spawn creates them when needed).
// On Unix with a long data dir that falls back to a shared temp dir, any
// existing fallback socket dir is still verified before dialing.
func NewPlanned() (*Client, error) {
	l, err := paths.Planned()
	if err != nil {
		return nil, err
	}
	if err := l.VerifyEndpointDir(); err != nil {
		return nil, err
	}
	return &Client{Layout: l}, nil
}

// Call performs one RPC, spawning the daemon if needed.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	if err := c.Layout.VerifyEndpointDir(); err != nil {
		return err
	}
	err := ipc.CallOnce(ctx, c.Layout.Endpoint(), method, params, out)
	if err == nil || !ipc.IsUnavailable(err) {
		return err
	}
	if c.NoSpawn {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if serr := c.Spawn(); serr != nil {
		return fmt.Errorf("%w: spawn: %v", ErrUnavailable, serr)
	}
	window := c.SpawnWindow
	if window <= 0 {
		window = DefaultSpawnWindow
	}
	end := time.Now().Add(window)
	if dl, ok := ctx.Deadline(); ok && dl.Add(-finalCallMargin).Before(end) {
		// Leave the last attempt time to complete before the deadline.
		end = dl.Add(-finalCallMargin)
	}
	delay := time.Millisecond
	for {
		// The whole window is used: the last wait is cut to land on its
		// end, and one more attempt is made there.
		wait := time.Until(end)
		if wait <= 0 {
			return fmt.Errorf("%w: not listening within %v", ErrUnavailable, window)
		}
		if delay > wait {
			delay = wait
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		err = ipc.CallOnce(ctx, c.Layout.Endpoint(), method, params, out)
		if err == nil || !ipc.IsUnavailable(err) {
			return err
		}
		delay = min(delay*2, maxRetryDelay)
	}
}

// Retrying after a spawn: back off from 1 ms to at most maxRetryDelay, so a
// daemon that comes up late in the window is found soon after; the final
// attempt leaves finalCallMargin before the caller's deadline.
const (
	maxRetryDelay   = 8 * time.Millisecond
	finalCallMargin = 2 * time.Millisecond
)

// Spawn throttling. Clients decide one at a time, under <run>/spawn.lock (a
// client that finds it taken shares the spawn under way), from the stamp the
// last spawn left: the pid of the spawning client while it starts the
// daemon, then the daemon's. A stamp younger than spawnDedupe means:
//   - its process lives: a daemon is starting, so share it (the daemon
//     lock dedupes the rest);
//   - its process died after it came up (the pid file names it: killed,
//     crashed while serving): respawn at once;
//   - its process died before it came up (a start-up crash, a lock loser):
//     at most one respawn per minRespawn, so a crash loop cannot become a
//     fork storm.
//
// An older stamp, or one from the future (the clock stepped back), is
// ignored.
const (
	spawnDedupe = time.Second
	minRespawn  = 100 * time.Millisecond
)

// Spawn starts a detached daemon unless the stamp says not to (see above).
func (c *Client) Spawn() error {
	if _, err := paths.ResolveIn(c.Layout.Data); err != nil {
		return err
	}
	stamp := filepath.Join(c.Layout.Run, "spawn.stamp")
	unlock, held, err := tryLock(filepath.Join(c.Layout.Run, "spawn.lock"))
	switch {
	case err == nil && !held:
		return nil // another client is deciding or spawning right now
	case err == nil:
		defer unlock()
	}
	// A lock that cannot be opened (an unwritable run dir) leaves the
	// stamp alone in charge; the spawn itself will report the problem.
	if fi, err := os.Stat(stamp); err == nil {
		if age := time.Since(fi.ModTime()); age >= 0 && age < spawnDedupe && !c.respawnNow(stamp, age) {
			return nil
		}
	}
	// Claim the stamp with this process's pid while the daemon starts, then
	// name the daemon itself.
	writeStamp(stamp, os.Getpid())
	exe := c.Exe
	if exe == "" {
		var err error
		if exe, err = paths.Executable(); err != nil {
			return err
		}
	}
	cmd, err := proc.StartDetached(func() *exec.Cmd {
		cmd := exec.Command(exe, "daemon")
		cmd.Env = append(os.Environ(), paths.EnvDataDir+"="+c.Layout.Data)
		cmd.Dir = c.Layout.Data
		return cmd
	})
	if err != nil {
		_ = os.Remove(stamp)
		return err
	}
	writeStamp(stamp, cmd.Process.Pid)
	c.Spawned = true
	go func() { _ = cmd.Wait() }()
	return nil
}

// respawnNow decides for a stamp younger than spawnDedupe.
func (c *Client) respawnNow(stamp string, age time.Duration) bool {
	pid := readPID(stamp)
	if pid <= 0 {
		return age >= minRespawn
	}
	if proc.Alive(pid) {
		return false
	}
	if readPID(c.Layout.PIDFile) == pid {
		return true
	}
	return age >= minRespawn
}

func readPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0
	}
	return pid
}

func writeStamp(path string, pid int) {
	_ = os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600)
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}

// Ping returns the daemon identity without spawning.
func (c *Client) Ping(ctx context.Context) (*protocol.PingResult, error) {
	if err := c.Layout.VerifyEndpointDir(); err != nil {
		return nil, err
	}
	var r protocol.PingResult
	if err := ipc.CallOnce(ctx, c.Layout.Endpoint(), protocol.MethodPing, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// EnsureCurrent makes sure a daemon of this binary's version is running:
// a daemon with a different version or protocol (plugin upgraded) is asked
// to shut down and a fresh one is spawned. Not for hot paths.
func (c *Client) EnsureCurrent(ctx context.Context) error {
	p, err := c.Ping(ctx)
	if err == nil && p.Version == buildinfo.Version && p.ProtocolVersion == buildinfo.ProtocolVersion {
		return nil
	}
	if err == nil {
		_ = ipc.CallOnce(ctx, c.Layout.Endpoint(), protocol.MethodShutdown, map[string]string{"reason": "version skew"}, nil)
		// Wait for the old daemon to release the endpoint.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, perr := c.Ping(ctx); perr != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	} else if !ipc.IsUnavailable(err) {
		return err
	}
	_ = os.Remove(filepath.Join(c.Layout.Run, "spawn.stamp"))
	if err := c.Spawn(); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if p, err := c.Ping(ctx); err == nil {
			if p.Version != buildinfo.Version {
				return fmt.Errorf("client: daemon version %s still running (want %s)", p.Version, buildinfo.Version)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: daemon did not start within 5s (see %s)", ErrUnavailable, c.Layout.DaemonLog)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
