package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amemiya02/agy-x/internal/protocol"
)

func testEndpoint(t *testing.T) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\agy-x-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	}
	dir, err := os.MkdirTemp("/tmp", "agyx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func startServer(t *testing.T, h Handler) (string, *Server) {
	ep := testEndpoint(t)
	l, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Handler: h}
	go s.Serve(l)
	t.Cleanup(func() { l.Close(); s.Shutdown(time.Second) })
	return ep, s
}

func echo(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "echo":
		var v any
		_ = json.Unmarshal(params, &v)
		return v, nil
	case "slow":
		select {
		case <-time.After(200 * time.Millisecond):
			return "late", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case "boom":
		return nil, protocol.Errorf(protocol.CodePolicyDenied, "nope")
	case "panic":
		panic("handler panic")
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, "no %s", method)
}

func TestCallOnceRoundTrip(t *testing.T) {
	ep, _ := startServer(t, echo)
	var out map[string]int
	if err := CallOnce(context.Background(), ep, "echo", map[string]int{"a": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if out["a"] != 1 {
		t.Fatalf("got %v", out)
	}
	err := CallOnce(context.Background(), ep, "boom", nil, nil)
	var rpcErr *protocol.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.CodePolicyDenied {
		t.Fatalf("expected policy error, got %v", err)
	}
	if err := CallOnce(context.Background(), ep, "panic", nil, nil); err == nil {
		t.Fatal("panic must surface as error")
	}
}

func TestCallOnceDeadline(t *testing.T) {
	ep, _ := startServer(t, echo)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := CallOnce(ctx, ep, "slow", nil, nil)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if time.Since(start) > 150*time.Millisecond {
		t.Fatalf("deadline not enforced: %v", time.Since(start))
	}
}

func TestMultiplexedClientConcurrent(t *testing.T) {
	ep, _ := startServer(t, echo)
	c, err := DialClient(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out int
			if err := c.Call(context.Background(), "echo", i, &out); err != nil || out != i {
				errs <- fmt.Errorf("call %d: out=%d err=%v", i, out, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func TestListenRejectsLiveAndReplacesStale(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket semantics")
	}
	ep, _ := startServer(t, echo)
	if _, err := Listen(ep); !errors.Is(err, ErrAddrInUse) {
		t.Fatalf("expected ErrAddrInUse, got %v", err)
	}
	// Stale socket: create, close without unlink.
	ep2 := testEndpoint(t)
	l, err := Listen(ep2)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := l.(interface{ SetUnlinkOnClose(bool) }); ok {
		ul.SetUnlinkOnClose(false)
	}
	l.Close()
	l2, err := Listen(ep2)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	l2.Close()
	fi, err := os.Stat(ep)
	if err == nil && fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket perms %v", fi.Mode().Perm())
	}
}

func TestUnavailable(t *testing.T) {
	ep := testEndpoint(t)
	err := CallOnce(context.Background(), ep, "echo", nil, nil)
	if err == nil || !IsUnavailable(err) {
		t.Fatalf("expected unavailable, got %v", err)
	}
}

func BenchmarkCallOnce(b *testing.B) {
	dir, _ := os.MkdirTemp("/tmp", "agyxb")
	defer os.RemoveAll(dir)
	ep := filepath.Join(dir, "s.sock")
	if runtime.GOOS == "windows" {
		ep = `\\.\pipe\agy-x-bench`
	}
	l, err := Listen(ep)
	if err != nil {
		b.Fatal(err)
	}
	s := &Server{Handler: echo}
	go s.Serve(l)
	defer func() { l.Close(); s.Shutdown(time.Second) }()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := CallOnce(context.Background(), ep, "echo", 1, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAuthorizeVetsEveryRequest(t *testing.T) {
	ep := testEndpoint(t)
	l, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	var mu sync.Mutex
	s := &Server{Handler: echo, Authorize: func(p Peer, method string, params json.RawMessage) error {
		mu.Lock()
		seen = append(seen, method)
		mu.Unlock()
		if method == "boom" || strings.Contains(string(params), "forbidden") {
			return protocol.Errorf(protocol.CodeUnauthorized, "refused %s", method)
		}
		return nil
	}}
	go s.Serve(l)
	t.Cleanup(func() { l.Close(); s.Shutdown(time.Second) })
	var out any
	if err := CallOnce(context.Background(), ep, "echo", "ok", &out); err != nil || out != "ok" {
		t.Fatalf("allowed call: %v %v", out, err)
	}
	err = CallOnce(context.Background(), ep, "echo", "forbidden", &out)
	var rpcErr *protocol.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.CodeUnauthorized {
		t.Fatalf("want unauthorized, got %v", err)
	}
	// The handler never ran for the refused request: "boom" would have
	// returned CodePolicyDenied.
	err = CallOnce(context.Background(), ep, "boom", nil, nil)
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.CodeUnauthorized {
		t.Fatalf("handler ran despite refusal: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("authorize calls: %v", seen)
	}
}
