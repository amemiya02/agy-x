//go:build !windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
)

// ErrAddrInUse means another live daemon already serves the endpoint.
var ErrAddrInUse = errors.New("ipc: endpoint already served by a live daemon")

// Listen binds the unix socket at endpoint with 0600 permissions, removing a
// stale socket file left by a crashed daemon.
func Listen(endpoint string) (net.Listener, error) {
	if fi, err := os.Lstat(endpoint); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("ipc: %s exists and is not a socket", endpoint)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		c, derr := Dial(ctx, endpoint)
		cancel()
		if derr == nil {
			c.Close()
			return nil, ErrAddrInUse
		}
		if err := os.Remove(endpoint); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("ipc: remove stale socket: %w", err)
		}
	}
	old := syscall.Umask(0o177)
	l, err := net.Listen("unix", endpoint)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("ipc: listen %s: %w", endpoint, err)
	}
	if err := os.Chmod(endpoint, 0o600); err != nil {
		l.Close()
		return nil, fmt.Errorf("ipc: chmod socket: %w", err)
	}
	return l, nil
}

// Dial connects to the unix socket at endpoint.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", endpoint)
}

// IsUnavailable reports whether err means "no daemon is listening".
func IsUnavailable(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist)
}
