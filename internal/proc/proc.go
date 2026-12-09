// Package proc manages child processes: detached daemon spawn, process
// groups (POSIX) / Job Objects (Windows) and whole-tree termination.
package proc

import (
	"errors"
	"os/exec"
	"sync"
	"time"
)

// ErrNotStarted is returned when a Group is used before Start succeeded.
var ErrNotStarted = errors.New("proc: process not started")

// Group is a started command plus every descendant it creates. Kill and
// Terminate act on the whole tree (process group on POSIX, Job Object on
// Windows) so no grandchild survives a timeout or daemon shutdown.
type Group struct {
	cmd      *exec.Cmd
	sys      groupSys
	waitOnce sync.Once
	waitErr  error
	done     chan struct{}

	recordMu   sync.Mutex
	recordPath string // the child-registry record, if any
}

// Start starts cmd in a fresh process group / job object.
func Start(cmd *exec.Cmd) (*Group, error) {
	g := &Group{cmd: cmd, done: make(chan struct{})}
	if err := g.start(); err != nil {
		return nil, err
	}
	g.record()
	return g, nil
}

// Pid returns the leader's process id.
func (g *Group) Pid() int {
	if g == nil || g.cmd.Process == nil {
		return 0
	}
	return g.cmd.Process.Pid
}

// Wait waits for the leader to exit (idempotent, safe for concurrent use).
func (g *Group) Wait() error {
	g.waitOnce.Do(func() {
		g.waitErr = g.cmd.Wait()
		close(g.done)
	})
	<-g.done
	return g.waitErr
}

// Done is closed after Wait has observed the leader's exit.
func (g *Group) Done() <-chan struct{} { return g.done }

// Kill force-kills the whole tree.
func (g *Group) Kill() error {
	if g == nil || g.cmd.Process == nil {
		return ErrNotStarted
	}
	err := g.kill()
	if err == nil {
		g.forget()
	}
	return err
}

// Terminate asks the tree to stop (SIGTERM / CTRL_BREAK) and force-kills it
// after grace if the leader has not exited. It does not reap the leader; call
// Wait (typically already running in another goroutine).
func (g *Group) Terminate(grace time.Duration) error {
	if g == nil || g.cmd.Process == nil {
		return ErrNotStarted
	}
	select {
	case <-g.done:
		return nil
	default:
	}
	if err := g.interrupt(); err != nil {
		return g.kill()
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-g.done:
		// Leader is gone; sweep any stragglers that ignored the signal.
		_ = g.kill()
		return nil
	case <-t.C:
		return g.kill()
	}
}

// Close releases OS resources (job handle). It kills the tree on Windows
// because the job is created with KILL_ON_JOB_CLOSE.
func (g *Group) Close() error {
	if g == nil {
		return nil
	}
	err := g.close()
	g.forget()
	return err
}

// StartDetached starts a command made by newCmd so that it outlives its
// parent: new session, no controlling terminal, own process group (daemon
// auto-spawn). newCmd may be called more than once: an exec.Cmd cannot be
// started again after a failed Start.
func StartDetached(newCmd func() *exec.Cmd) (*exec.Cmd, error) { return startDetached(newCmd) }

// Alive reports whether a process with pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return alive(pid)
}
