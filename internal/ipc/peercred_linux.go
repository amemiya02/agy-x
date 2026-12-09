//go:build linux

package ipc

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// verifyPeer rejects connections from a different uid and reports whether
// the peer is more confined than the daemon.
func verifyPeer(conn net.Conn) (Peer, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return Peer{}, nil
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return Peer{}, err
	}
	if cerr != nil {
		return Peer{}, fmt.Errorf("peercred: %w", cerr)
	}
	if int(cred.Uid) != os.Getuid() {
		return Peer{}, fmt.Errorf("peer uid %d != %d", cred.Uid, os.Getuid())
	}
	p := Peer{PID: int(cred.Pid)}
	p.Confined, p.Detail = confinedRelativeToSelf(int(cred.Pid))
	return p, nil
}

type confinement struct {
	noNewPrivs bool
	seccomp    int
	ok         bool
}

var (
	selfOnce sync.Once
	self     confinement
)

func readConfinement(pid string) confinement {
	b, err := os.ReadFile("/proc/" + pid + "/status")
	if err != nil {
		return confinement{}
	}
	return parseConfinement(b)
}

func parseConfinement(status []byte) confinement {
	var c confinement
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		k, v, ok := bytes.Cut(sc.Bytes(), []byte(":"))
		if !ok {
			continue
		}
		v = bytes.TrimSpace(v)
		switch string(k) {
		case "NoNewPrivs":
			c.noNewPrivs = string(v) == "1"
			c.ok = true
		case "Seccomp":
			c.seccomp, _ = strconv.Atoi(string(v))
		}
	}
	return c
}

// confinedRelativeToSelf compares the peer's no_new_privs and seccomp state
// with the daemon's. Both are inherited and can never be cleared, so a peer
// that has either while the daemon does not was started inside a sandbox.
// An unreadable peer (exited, or /proc hidden) is treated as confined.
func confinedRelativeToSelf(pid int) (bool, string) {
	selfOnce.Do(func() { self = readConfinement("self") })
	return compareConfinement(self, readConfinement(strconv.Itoa(pid)))
}

func compareConfinement(self, peer confinement) (bool, string) {
	if !self.ok {
		return false, "daemon confinement unknown"
	}
	if !peer.ok {
		return true, "peer status unreadable"
	}
	if peer.noNewPrivs && !self.noNewPrivs {
		return true, "peer has no_new_privs"
	}
	if peer.seccomp > 0 && self.seccomp == 0 {
		return true, "peer has a seccomp filter"
	}
	return false, ""
}
