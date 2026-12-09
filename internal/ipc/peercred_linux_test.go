//go:build linux

package ipc

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/amemiya02/agy-x/internal/protocol"
)

func TestParseAndCompareConfinement(t *testing.T) {
	plain := parseConfinement([]byte("Name:\tx\nNoNewPrivs:\t0\nSeccomp:\t0\n"))
	nnp := parseConfinement([]byte("NoNewPrivs:\t1\nSeccomp:\t0\n"))
	filt := parseConfinement([]byte("NoNewPrivs:\t0\nSeccomp:\t2\n"))
	if !plain.ok || plain.noNewPrivs || plain.seccomp != 0 || !nnp.noNewPrivs || filt.seccomp != 2 {
		t.Fatalf("parse: %+v %+v %+v", plain, nnp, filt)
	}
	cases := []struct {
		self, peer confinement
		want       bool
	}{
		{plain, plain, false},
		{plain, nnp, true},
		{plain, filt, true},
		{nnp, nnp, false},            // host itself runs with no_new_privs
		{filt, filt, false},          // host itself filtered
		{plain, confinement{}, true}, // unreadable peer
		{confinement{}, nnp, false},  // unknown self: never lock everyone out
	}
	for i, c := range cases {
		if got, _ := compareConfinement(c.self, c.peer); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

// TestNoNewPrivsPeerIsConfined connects from a child process that set
// no_new_privs (what Landlock and bubblewrap do) and checks the server sees
// it as confined while a plain child is not.
func TestNoNewPrivsPeerIsConfined(t *testing.T) {
	if os.Getenv("AGYX_IPC_CHILD") != "" {
		return
	}
	if c := readConfinement("self"); c.noNewPrivs {
		t.Skip("test process already has no_new_privs")
	}
	ep := testEndpoint(t)
	l, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	peers := make(chan Peer, 4)
	s := &Server{Handler: echo, Authorize: func(p Peer, method string, _ json.RawMessage) error {
		peers <- p
		if p.Confined {
			return protocol.Errorf(protocol.CodeUnauthorized, "confined")
		}
		return nil
	}}
	go s.Serve(l)
	t.Cleanup(func() { l.Close(); s.Shutdown(time.Second) })
	for _, nnp := range []bool{false, true} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestIPCChildHelper$")
		cmd.Env = append(os.Environ(), "AGYX_IPC_CHILD="+ep)
		if nnp {
			cmd.Env = append(cmd.Env, "AGYX_IPC_CHILD_NNP=1")
		}
		out, err := cmd.CombinedOutput()
		p := <-peers
		if p.Confined != nnp || p.PID == 0 {
			t.Fatalf("nnp=%v: peer %+v (child: %v %s)", nnp, p, err, out)
		}
	}
}

func TestIPCChildHelper(t *testing.T) {
	ep := os.Getenv("AGYX_IPC_CHILD")
	if ep == "" {
		t.Skip("helper")
	}
	if os.Getenv("AGYX_IPC_CHILD_NNP") == "1" {
		// no_new_privs belongs to the thread that sets it, and the server
		// reads the main thread's status. Sandboxes set it and then exec,
		// which gives every thread of the new image the flag; so does this.
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "AGYX_IPC_CHILD_NNP=") {
				env = append(env, kv)
			}
		}
		t.Fatal(syscall.Exec(os.Args[0], os.Args, append(env, "AGYX_IPC_CHILD_NNP=set")))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = CallOnce(ctx, ep, "echo", "x", nil)
}
