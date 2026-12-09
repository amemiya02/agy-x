//go:build windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// ErrAddrInUse means another live daemon already serves the endpoint.
var ErrAddrInUse = errors.New("ipc: endpoint already served by a live daemon")

// Listen creates the named pipe with a DACL granting access only to the
// current user (and nobody else, not even Administrators).
func Listen(endpoint string) (net.Listener, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	cfg := &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + sid + ")",
		InputBufferSize:    64 << 10,
		OutputBufferSize:   64 << 10,
	}
	l, err := winio.ListenPipe(endpoint, cfg)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, ErrAddrInUse
		}
		return nil, fmt.Errorf("ipc: listen pipe %s: %w", endpoint, err)
	}
	return l, nil
}

// Dial connects to the named pipe.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, endpoint)
}

// IsUnavailable reports whether err means "no daemon is listening".
func IsUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED)
}

// verifyPeer: the pipe DACL grants only the user's SID, and the sandbox runs
// commands under a write-restricted token whose restricting SIDs are not in
// that DACL, so a sandboxed process cannot open the pipe for writing.
func verifyPeer(net.Conn) (Peer, error) { return Peer{}, nil }

func currentUserSID() (string, error) {
	tok := windows.GetCurrentProcessToken()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("ipc: token user: %w", err)
	}
	return u.User.Sid.String(), nil
}
