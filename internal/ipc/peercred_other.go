//go:build !linux && !darwin && !windows

package ipc

import "net"

// verifyPeer relies on the 0700 run directory on platforms without a portable
// peer-credential API.
func verifyPeer(net.Conn) (Peer, error) { return Peer{}, nil }
