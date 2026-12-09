// Package ipc implements the local control-plane transport: newline-delimited
// JSON-RPC 2.0 over a Unix domain socket (macOS/Linux) or a named pipe
// (Windows), both restricted to the current user.
package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amemiya02/agy-x/internal/protocol"
)

// MaxMessageBytes bounds a single JSON-RPC line.
const MaxMessageBytes = 8 << 20

// ErrClosed is returned by calls on a closed client.
var ErrClosed = errors.New("ipc: client closed")

// Handler serves one JSON-RPC method call.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// codec frames JSON values as single lines.
type codec struct {
	r  *bufio.Reader
	w  *bufio.Writer
	mu sync.Mutex // serializes writes
}

func newCodec(c net.Conn) *codec {
	return &codec{r: bufio.NewReaderSize(c, 64<<10), w: bufio.NewWriterSize(c, 64<<10)}
}

func (c *codec) read() ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := c.r.ReadLine()
		if err != nil {
			return nil, err
		}
		buf = append(buf, chunk...)
		if len(buf) > MaxMessageBytes {
			return nil, fmt.Errorf("ipc: message exceeds %d bytes", MaxMessageBytes)
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

func (c *codec) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.w.Write(b); err != nil {
		return err
	}
	if err := c.w.WriteByte('\n'); err != nil {
		return err
	}
	return c.w.Flush()
}

// Peer describes the process on the other end of a connection.
type Peer struct {
	PID int `json:"pid,omitempty"`
	// Confined is true when the peer runs under stronger OS confinement than
	// the daemon itself: on Linux, no_new_privs or a seccomp filter the daemon
	// does not have, which is how a command inside the agy-x sandbox looks
	// (Landlock requires no_new_privs and bubblewrap sets it). macOS Seatbelt
	// and the Windows write-restricted token cannot reach the endpoint at all.
	Confined bool   `json:"confined,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Server dispatches JSON-RPC requests to a Handler.
type Server struct {
	Handler Handler
	Logger  *slog.Logger
	// OnActivity is called on every request (idle reaper bookkeeping).
	OnActivity func(method string)
	// Authorize, when set, vets every request against its connection's peer
	// before dispatch; a non-nil error is returned to the caller as is.
	Authorize func(p Peer, method string, params json.RawMessage) error

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc
}

// Serve accepts connections until the listener is closed.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	if s.conns == nil {
		s.conns = make(map[net.Conn]struct{})
	}
	if s.ctx == nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	s.mu.Unlock()
	var tempDelay time.Duration
	for {
		conn, err := l.Accept()
		if err != nil {
			if s.closed.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else if tempDelay *= 2; tempDelay > time.Second {
					tempDelay = time.Second
				}
				time.Sleep(tempDelay)
				continue
			}
			return err
		}
		tempDelay = 0
		peer, err := verifyPeer(conn)
		if err != nil {
			s.log().Warn("ipc: rejected peer", "err", err)
			conn.Close()
			continue
		}
		// Register under mu, re-checking closed: Shutdown snapshots conns
		// under mu after setting closed, so every connection is either in
		// its snapshot (and counted before its Wait) or refused here.
		s.mu.Lock()
		if s.closed.Load() {
			s.mu.Unlock()
			conn.Close()
			return nil
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serveConn(conn, peer)
	}
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) serveConn(conn net.Conn, peer Peer) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()
	c := newCodec(conn)
	var inflight sync.WaitGroup
	defer inflight.Wait()
	for {
		line, err := c.read()
		if err != nil {
			if !errors.Is(err, io.EOF) && !s.closed.Load() && !errors.Is(err, net.ErrClosed) {
				s.log().Debug("ipc: read", "err", err)
			}
			return
		}
		var req protocol.Request
		if err := json.Unmarshal(line, &req); err != nil || req.Method == "" {
			_ = c.write(protocol.NewError(nil, protocol.Errorf(protocol.CodeParseError, "invalid request")))
			continue
		}
		if s.OnActivity != nil {
			s.OnActivity(req.Method)
		}
		inflight.Add(1)
		go func(req protocol.Request) {
			defer inflight.Done()
			var result any
			var err error
			if s.Authorize != nil {
				err = s.Authorize(peer, req.Method, req.Params)
			}
			if err == nil {
				result, err = s.dispatch(req)
			}
			if req.IsNotification() {
				return
			}
			var resp *protocol.Response
			if err != nil {
				resp = protocol.NewError(req.ID, err)
			} else {
				resp = protocol.NewResult(req.ID, result)
			}
			if werr := c.write(resp); werr != nil {
				s.log().Debug("ipc: write", "err", werr)
			}
		}(req)
	}
}

func (s *Server) dispatch(req protocol.Request) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log().Error("ipc: handler panic", "method", req.Method, "panic", r)
			err = protocol.Errorf(protocol.CodeInternal, "internal error in %s", req.Method)
		}
	}()
	return s.Handler(s.ctx, req.Method, req.Params)
}

// Shutdown stops accepting, cancels handler contexts after grace and waits.
func (s *Server) Shutdown(grace time.Duration) {
	s.closed.Store(true)
	done := make(chan struct{})
	go func() {
		s.mu.Lock()
		for c := range s.conns {
			// Unblock readers; in-flight handlers still finish writing.
			_ = c.SetReadDeadline(time.Now())
		}
		s.mu.Unlock()
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		s.cancelHandlers()
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		<-done
	}
	s.cancelHandlers()
}

// cancelHandlers cancels the context handed to handlers (set by Serve).
func (s *Server) cancelHandlers() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Client is a multiplexing JSON-RPC client over one connection.
type Client struct {
	conn    net.Conn
	codec   *codec
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[string]chan *protocol.Response
	closed  bool
	done    chan struct{}
	err     error
}

// NewClient wraps an established connection and starts the reader.
func NewClient(conn net.Conn) *Client {
	c := &Client{conn: conn, codec: newCodec(conn), pending: make(map[string]chan *protocol.Response), done: make(chan struct{})}
	go c.readLoop()
	return c
}

// DialClient dials endpoint and returns a client.
func DialClient(ctx context.Context, endpoint string) (*Client, error) {
	conn, err := Dial(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	return NewClient(conn), nil
}

func (c *Client) readLoop() {
	defer close(c.done)
	for {
		line, err := c.codec.read()
		if err != nil {
			c.fail(err)
			return
		}
		var resp protocol.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[string(resp.ID)]
		delete(c.pending, string(resp.ID))
		c.mu.Unlock()
		if ok {
			ch <- &resp
		}
	}
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
	}
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
}

// Call performs a request and decodes the result into out (if non-nil).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	req, err := protocol.NewRequest(id, method, params)
	if err != nil {
		return err
	}
	ch := make(chan *protocol.Response, 1)
	key := string(req.ID)
	c.mu.Lock()
	if c.closed {
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return fmt.Errorf("%w: %v", ErrClosed, err)
	}
	c.pending[key] = ch
	c.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(dl)
	}
	if err := c.codec.write(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return fmt.Errorf("ipc: write %s: %w", method, err)
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return ErrClosed
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("ipc: decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Notify sends a notification (no response).
func (c *Client) Notify(method string, params any) error {
	req, err := protocol.NewRequest(0, method, params)
	if err != nil {
		return err
	}
	return c.codec.write(req)
}

// Done is closed when the connection's reader exits.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close closes the connection.
func (c *Client) Close() error {
	err := c.conn.Close()
	<-c.done
	return err
}

// CallOnce dials, performs one call and closes: the hook fast path.
func CallOnce(ctx context.Context, endpoint, method string, params, out any) error {
	conn, err := Dial(ctx, endpoint)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req, err := protocol.NewRequest(1, method, params)
	if err != nil {
		return err
	}
	cd := newCodec(conn)
	if err := cd.write(req); err != nil {
		return fmt.Errorf("ipc: write: %w", err)
	}
	line, err := cd.read()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return context.DeadlineExceeded
		}
		return fmt.Errorf("ipc: read: %w", err)
	}
	var resp protocol.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("ipc: decode response: %w", err)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}
