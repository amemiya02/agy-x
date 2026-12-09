//go:build darwin

package ipc

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// verifyPeer rejects connections from a different uid (defense in depth on top
// of the 0700 run dir and 0600 socket).
//
// Seatbelt profiles deny the daemon's socket directory, so a sandboxed
// command cannot connect at all; peers are never reported as confined.
func verifyPeer(conn net.Conn) (Peer, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return Peer{}, nil
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var cred *unix.Xucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return Peer{}, err
	}
	if cerr != nil {
		return Peer{}, fmt.Errorf("peercred: %w", cerr)
	}
	if int(cred.Uid) != os.Getuid() {
		return Peer{}, fmt.Errorf("peer uid %d != %d", cred.Uid, os.Getuid())
	}
	return Peer{}, nil
}
