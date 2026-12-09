package codeintel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func frameReader(s string) *bufio.Reader { return bufio.NewReaderSize(strings.NewReader(s), 4096) }

func TestReadFrame(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr string // substring of the error after the expected frames
	}{
		{name: "single", in: "Content-Length: 2\r\n\r\n{}", want: []string{"{}"}},
		{name: "two frames", in: "Content-Length: 3\r\n\r\n[1]Content-Length: 3\r\n\r\n[2]", want: []string{"[1]", "[2]"}},
		{name: "case-insensitive and content-type", in: "content-type: application/vscode-jsonrpc; charset=utf-8\r\nCONTENT-LENGTH:   4 \r\n\r\nnull", want: []string{"null"}},
		{name: "bare LF headers", in: "Content-Length: 1\n\n1", want: []string{"1"}},
		{name: "stray blank lines between messages", in: "Content-Length: 1\r\n\r\n1\r\n\r\nContent-Length: 1\r\n\r\n2", want: []string{"1", "2"}},
		{name: "empty body", in: "Content-Length: 0\r\n\r\n", want: []string{""}},
		{name: "body with CRLF and multibyte", in: "Content-Length: 9\r\n\r\n\"a\r\n😀\"", want: []string{"\"a\r\n😀\""}},
		{name: "missing length", in: "Content-Type: x\r\n\r\n{}", wantErr: "without Content-Length"},
		{name: "negative length", in: "Content-Length: -1\r\n\r\n", wantErr: "invalid Content-Length"},
		{name: "garbage length", in: "Content-Length: 1x\r\n\r\n", wantErr: "invalid Content-Length"},
		{name: "malformed header", in: "Content-Length 3\r\n\r\nabc", wantErr: "malformed"},
		{name: "oversize", in: "Content-Length: 1025\r\n\r\n", wantErr: "exceeds"},
		{name: "truncated body", in: "Content-Length: 10\r\n\r\nabc", wantErr: io.ErrUnexpectedEOF.Error()},
		{name: "truncated headers", in: "Content-Length: 10\r\n", wantErr: io.ErrUnexpectedEOF.Error()},
		{name: "too many headers", in: strings.Repeat("X-A: b\r\n", 40) + "\r\n", wantErr: "too many"},
		{name: "header line too long", in: "X-Long: " + strings.Repeat("a", 5000) + "\r\n\r\n", wantErr: "too long"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := frameReader(tc.in)
			for i, w := range tc.want {
				got, err := readFrame(r, 1024)
				if err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
				if string(got) != w {
					t.Fatalf("frame %d = %q, want %q", i, got, w)
				}
			}
			_, err := readFrame(r, 1024)
			if tc.wantErr == "" {
				if err != io.EOF {
					t.Fatalf("after frames: err = %v, want io.EOF", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestEncodeFrameRoundTrip(t *testing.T) {
	bodies := []string{"", "{}", `{"jsonrpc":"2.0","method":"x","params":{"s":"é😀\r\n"}}`, strings.Repeat("x", 100000)}
	var all []byte
	for _, b := range bodies {
		all = append(all, encodeFrame([]byte(b))...)
	}
	r := bufio.NewReader(strings.NewReader(string(all)))
	for i, b := range bodies {
		got, err := readFrame(r, maxMessageBytes)
		if err != nil || string(got) != b {
			t.Fatalf("body %d: got %q, %v", i, got[:min(len(got), 40)], err)
		}
	}
	if _, err := readFrame(r, maxMessageBytes); err != io.EOF {
		t.Fatalf("trailing read: %v", err)
	}
	if got := string(encodeFrame([]byte("abc"))); got != "Content-Length: 3\r\n\r\nabc" {
		t.Fatalf("encodeFrame = %q", got)
	}
}

// peer is the far end of a conn under test: it reads the client's frames and
// writes raw frames back.
type peer struct {
	t   *testing.T
	in  *bufio.Reader
	out io.WriteCloser
	mu  sync.Mutex
}

func newConnPair(t *testing.T) (*conn, *peer) {
	t.Helper()
	cr, pw := io.Pipe() // peer → client
	pr, cw := io.Pipe() // client → peer
	c := newConn(cr, cw, func() error {
		cw.Close()
		cr.Close()
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &peer{t: t, in: bufio.NewReader(pr), out: pw}
	t.Cleanup(func() {
		c.Close()
		pw.Close()
		pr.Close()
	})
	return c, p
}

func (p *peer) read() *wireMessage {
	p.t.Helper()
	body, err := readFrame(p.in, maxMessageBytes)
	if err != nil {
		p.t.Errorf("peer read: %v", err)
		return nil
	}
	var m wireMessage
	if err := json.Unmarshal(body, &m); err != nil {
		p.t.Errorf("peer decode %q: %v", body, err)
		return nil
	}
	return &m
}

func (p *peer) write(v any) {
	p.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.out.Write(encodeFrame(b)); err != nil {
		p.t.Errorf("peer write: %v", err)
	}
}

func TestConnCallResponse(t *testing.T) {
	c, p := newConnPair(t)
	c.start()
	type res struct {
		N int `json:"n"`
	}
	done := make(chan error, 1)
	var got res
	go func() { done <- c.Call(context.Background(), "sum", map[string]int{"a": 1}, &got) }()
	m := p.read()
	if m.Method != "sum" || !m.hasID() || m.JSONRPC != "2.0" || string(m.Params) != `{"a":1}` {
		t.Fatalf("request = %+v", m)
	}
	p.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": map[string]int{"n": 7}})
	if err := <-done; err != nil || got.N != 7 {
		t.Fatalf("Call = %v, %+v", err, got)
	}

	// Error responses surface as *ResponseError; ContentModified is retryable.
	go func() { done <- c.Call(context.Background(), "boom", nil, nil) }()
	m = p.read()
	if m.Params != nil {
		t.Fatalf("nil params encoded as %s", m.Params)
	}
	p.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "error": map[string]any{"code": codeContentModified, "message": "changed"}})
	err := <-done
	var re *ResponseError
	if !errors.As(err, &re) || re.Code != codeContentModified || !isRetryable(err) {
		t.Fatalf("error = %v", err)
	}
	if isRetryable(&ResponseError{Code: codeInternalError}) || isRetryable(errors.New("x")) {
		t.Fatal("non-retryable error reported retryable")
	}

	// Responses for unknown or foreign ids are ignored.
	p.write(map[string]any{"jsonrpc": "2.0", "id": 99999, "result": 1})
	p.write(map[string]any{"jsonrpc": "2.0", "id": "x", "result": 1})
	go func() { done <- c.Call(context.Background(), "after", nil, nil) }()
	m = p.read()
	p.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": nil})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := c.pendingCount(); n != 0 {
		t.Fatalf("pending = %d", n)
	}
}

func TestConnCancelSendsCancelRequest(t *testing.T) {
	c, p := newConnPair(t)
	c.start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "slow", nil, nil) }()
	req := p.read()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Call after cancel = %v", err)
	}
	m := p.read()
	if m.Method != "$/cancelRequest" || m.hasID() {
		t.Fatalf("expected $/cancelRequest notification, got %+v", m)
	}
	var params struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(m.Params, &params); err != nil || string(params.ID) != string(req.ID) {
		t.Fatalf("cancel params %s for request id %s", m.Params, req.ID)
	}
	if n := c.pendingCount(); n != 0 {
		t.Fatalf("pending after cancel = %d", n)
	}
	// A late response to the cancelled request is dropped harmlessly.
	p.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "error": map[string]any{"code": codeRequestCancelled, "message": "cancelled"}})

	// A deadline that has already passed still cancels cleanly.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel2()
	if err := c.Call(ctx2, "slow2", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline Call = %v", err)
	}
	if m := p.read(); m.Method != "slow2" {
		t.Fatalf("got %+v", m)
	}
	if m := p.read(); m.Method != "$/cancelRequest" {
		t.Fatalf("got %+v", m)
	}
}

func TestConnServerRequestsAndNotifications(t *testing.T) {
	c, p := newConnPair(t)
	var (
		mu    sync.Mutex
		notes []string
	)
	c.onNotification = func(method string, params json.RawMessage) {
		mu.Lock()
		notes = append(notes, method+" "+string(params))
		mu.Unlock()
	}
	c.onRequest = func(_ context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "echo":
			return json.RawMessage(params), nil
		case "fail":
			return nil, errors.New("plain failure")
		}
		return nil, &ResponseError{Code: codeMethodNotFound, Message: "no " + method}
	}
	c.start()
	p.write(map[string]any{"jsonrpc": "2.0", "method": "note/a", "params": []int{1}})
	p.write(map[string]any{"jsonrpc": "2.0", "method": "note/b"})
	p.write(map[string]any{"jsonrpc": "2.0", "id": "s1", "method": "echo", "params": map[string]any{"x": "y"}})
	resp := p.read()
	if string(resp.ID) != `"s1"` || string(resp.Result) != `{"x":"y"}` || resp.Error != nil {
		t.Fatalf("echo response = %+v", resp)
	}
	p.write(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "fail"})
	resp = p.read()
	if string(resp.ID) != "5" || resp.Error == nil || resp.Error.Code != codeInternalError || resp.Error.Message != "plain failure" {
		t.Fatalf("fail response = %+v (%+v)", resp, resp.Error)
	}
	p.write(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "nope"})
	resp = p.read()
	if resp.Error == nil || resp.Error.Code != codeMethodNotFound {
		t.Fatalf("unknown method response = %+v", resp)
	}
	// Undecodable messages are skipped, the stream continues.
	p.mu.Lock()
	p.out.Write(encodeFrame([]byte("{not json")))
	p.mu.Unlock()
	p.write(map[string]any{"jsonrpc": "2.0", "method": "note/c"})
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(notes)
		mu.Unlock()
		if n == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"note/a [1]", "note/b ", "note/c "}
	if strings.Join(notes, "|") != strings.Join(want, "|") {
		t.Fatalf("notifications = %q, want %q", notes, want)
	}
}

func TestConnClosedByPeer(t *testing.T) {
	c, p := newConnPair(t)
	c.start()
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "x", nil, nil) }()
	p.read()
	p.out.Close()
	err := <-done
	if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Call on closed stream = %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("conn not done")
	}
	if err := c.Call(context.Background(), "y", nil, nil); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Call after close = %v", err)
	}
	if err := c.Notify("z", nil); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Notify after close = %v", err)
	}
	if c.Close() != nil {
		t.Fatal("second Close failed")
	}
}

func TestConnStuckWriterKillsPeer(t *testing.T) {
	cr, _ := io.Pipe()
	_, cw := io.Pipe() // nobody reads: every write blocks
	stuck := make(chan struct{})
	c := newConn(cr, cw, func() error { cw.Close(); cr.Close(); return nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.writeTimeout = 50 * time.Millisecond
	var once sync.Once
	c.onStuck = func() { once.Do(func() { close(stuck) }) }
	c.start()
	defer c.Close()
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "x", nil, nil) }()
	select {
	case <-stuck:
	case <-time.After(5 * time.Second):
		t.Fatal("onStuck not called")
	}
	if err := <-done; !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Call = %v", err)
	}
}
