package codeintel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxMessageBytes bounds one LSP message body (a whole-workspace rename or
// diagnostics burst of a large project stays far below this).
const maxMessageBytes = 128 << 20

// maxQueuedBytes bounds the client→server write queue; a server that stops
// reading its stdin is treated as hung long before this is reached.
const maxQueuedBytes = 256 << 20

// JSON-RPC / LSP error codes used by this package.
const (
	codeParseError       = -32700
	codeInvalidRequest   = -32600
	codeMethodNotFound   = -32601
	codeInvalidParams    = -32602
	codeInternalError    = -32603
	codeRequestCancelled = -32800
	codeContentModified  = -32801
	codeServerCancelled  = -32802
)

// ErrConnClosed is returned for calls on a connection whose peer went away.
var ErrConnClosed = errors.New("codeintel: language server connection closed")

// ResponseError is a JSON-RPC error returned by a language server.
type ResponseError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("language server error %d: %s", e.Code, e.Message)
}

// readFrame reads one Content-Length framed message body. Header names are
// case-insensitive; Content-Type and unknown headers are ignored. A missing
// or invalid Content-Length, an over-long header line or a body larger than
// max is a protocol error.
func readFrame(r *bufio.Reader, max int) ([]byte, error) {
	length := -1
	headers := 0
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				return nil, fmt.Errorf("codeintel: LSP header line too long")
			}
			if err == io.EOF && len(line) == 0 && headers == 0 && length < 0 {
				return nil, io.EOF
			}
			if err == io.EOF {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		s := strings.TrimRight(string(line), "\r\n")
		if s == "" {
			if headers == 0 {
				// Tolerate stray blank lines between messages.
				continue
			}
			break
		}
		headers++
		if headers > 32 {
			return nil, fmt.Errorf("codeintel: too many LSP header lines")
		}
		name, value, ok := strings.Cut(s, ":")
		if !ok {
			return nil, fmt.Errorf("codeintel: malformed LSP header %q", s)
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("codeintel: invalid Content-Length %q", value)
			}
			length = n
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("codeintel: LSP message without Content-Length")
	}
	if length > max {
		return nil, fmt.Errorf("codeintel: LSP message of %d bytes exceeds the %d byte limit", length, max)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return body, nil
}

// encodeFrame returns body with its Content-Length header.
func encodeFrame(body []byte) []byte {
	var b bytes.Buffer
	b.Grow(len(body) + 32)
	b.WriteString("Content-Length: ")
	b.WriteString(strconv.Itoa(len(body)))
	b.WriteString("\r\n\r\n")
	b.Write(body)
	return b.Bytes()
}

// wireMessage is any JSON-RPC 2.0 message.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *ResponseError  `json:"error,omitempty"`
}

func (m *wireMessage) hasID() bool { return len(m.ID) > 0 && string(m.ID) != "null" }

// requestHandler answers a server→client request. The returned value is
// marshalled as the result; a *ResponseError is sent as the error.
type requestHandler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// notificationHandler receives server→client notifications in arrival order.
type notificationHandler func(method string, params json.RawMessage)

// conn is a JSON-RPC 2.0 connection over a Content-Length framed stream.
// Writes go through a single writer goroutine (FIFO, so notification order
// is preserved); a write that blocks longer than writeTimeout invokes
// onStuck, which is expected to kill the peer.
type conn struct {
	r       *bufio.Reader
	w       io.Writer
	closeIO func() error
	log     *slog.Logger

	onRequest      requestHandler
	onNotification notificationHandler
	onStuck        func()
	writeTimeout   time.Duration

	nextID atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan *wireMessage
	queue    [][]byte
	queued   int
	closed   bool
	closeErr error
	wake     chan struct{}
	done     chan struct{}
	inflight sync.WaitGroup // server→client request handlers
	ctx      context.Context
	cancel   context.CancelFunc
}

func newConn(r io.Reader, w io.Writer, closeIO func() error, log *slog.Logger) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &conn{
		r:            bufio.NewReaderSize(r, 64<<10),
		w:            w,
		closeIO:      closeIO,
		log:          log,
		writeTimeout: 30 * time.Second,
		pending:      map[int64]chan *wireMessage{},
		wake:         make(chan struct{}, 1),
		done:         make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
	}
}

// start launches the reader and writer goroutines. Handlers must be set
// before start.
func (c *conn) start() {
	go c.readLoop()
	go c.writeLoop()
}

// Done is closed once the connection has failed or been closed.
func (c *conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection closed.
func (c *conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeErr
}

func (c *conn) close(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if err == nil {
		err = ErrConnClosed
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = map[int64]chan *wireMessage{}
	c.queue = nil
	c.queued = 0
	close(c.done)
	c.mu.Unlock()
	c.cancel()
	for _, ch := range pending {
		close(ch)
	}
	if c.closeIO != nil {
		_ = c.closeIO()
	}
}

// Close closes the connection and its underlying stream.
func (c *conn) Close() error {
	c.close(ErrConnClosed)
	return nil
}

func (c *conn) enqueue(msg *wireMessage) error {
	msg.JSONRPC = "2.0"
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("codeintel: encode %s: %w", msg.Method, err)
	}
	frame := encodeFrame(body)
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrConnClosed, err)
	}
	if c.queued+len(frame) > maxQueuedBytes {
		c.mu.Unlock()
		c.close(fmt.Errorf("codeintel: language server is not reading its input (%d bytes queued)", c.queued))
		if c.onStuck != nil {
			c.onStuck()
		}
		return ErrConnClosed
	}
	c.queue = append(c.queue, frame)
	c.queued += len(frame)
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

func (c *conn) writeLoop() {
	for {
		c.mu.Lock()
		for len(c.queue) == 0 && !c.closed {
			c.mu.Unlock()
			select {
			case <-c.wake:
			case <-c.done:
			}
			c.mu.Lock()
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		frame := c.queue[0]
		c.queue[0] = nil
		c.queue = c.queue[1:]
		c.queued -= len(frame)
		c.mu.Unlock()

		var stuck *time.Timer
		if c.writeTimeout > 0 {
			stuck = time.AfterFunc(c.writeTimeout, func() {
				c.close(fmt.Errorf("codeintel: write to language server blocked for %s", c.writeTimeout))
				if c.onStuck != nil {
					c.onStuck()
				}
			})
		}
		_, err := c.w.Write(frame)
		if stuck != nil {
			stuck.Stop()
		}
		if err != nil {
			c.close(fmt.Errorf("codeintel: write to language server: %w", err))
			return
		}
	}
}

func (c *conn) readLoop() {
	for {
		body, err := readFrame(c.r, maxMessageBytes)
		if err != nil {
			if err == io.EOF {
				c.close(fmt.Errorf("%w: end of stream", ErrConnClosed))
			} else {
				c.close(fmt.Errorf("%w: %v", ErrConnClosed, err))
			}
			c.inflight.Wait()
			return
		}
		var msg wireMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			c.log.Debug("codeintel: dropping undecodable LSP message", "err", err, "bytes", len(body))
			continue
		}
		switch {
		case msg.Method != "" && msg.hasID():
			c.inflight.Add(1)
			go c.handleRequest(&msg)
		case msg.Method != "":
			if c.onNotification != nil {
				c.onNotification(msg.Method, msg.Params)
			}
		case msg.hasID():
			c.handleResponse(&msg)
		}
	}
}

func (c *conn) handleRequest(msg *wireMessage) {
	defer c.inflight.Done()
	var (
		result any
		err    error
	)
	if c.onRequest == nil {
		err = &ResponseError{Code: codeMethodNotFound, Message: "method not found: " + msg.Method}
	} else {
		result, err = c.onRequest(c.ctx, msg.Method, msg.Params)
	}
	resp := &wireMessage{ID: msg.ID}
	if err != nil {
		var re *ResponseError
		if !errors.As(err, &re) {
			re = &ResponseError{Code: codeInternalError, Message: err.Error()}
		}
		resp.Error = re
	} else {
		raw, mErr := json.Marshal(result)
		if mErr != nil {
			resp.Error = &ResponseError{Code: codeInternalError, Message: mErr.Error()}
		} else {
			resp.Result = raw
		}
	}
	if err := c.enqueue(resp); err != nil {
		c.log.Debug("codeintel: cannot answer server request", "method", msg.Method, "err", err)
	}
}

func (c *conn) handleResponse(msg *wireMessage) {
	id, err := strconv.ParseInt(string(msg.ID), 10, 64)
	if err != nil {
		c.log.Debug("codeintel: response with foreign id", "id", string(msg.ID))
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ok {
		ch <- msg
	}
}

// Notify sends a notification.
func (c *conn) Notify(method string, params any) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	return c.enqueue(&wireMessage{Method: method, Params: raw})
}

// Call sends a request and waits for its response. When ctx ends first the
// request is cancelled on the server with $/cancelRequest and ctx.Err() is
// returned. result may be nil to discard the result.
func (c *conn) Call(ctx context.Context, method string, params, result any) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	id := c.nextID.Add(1)
	ch := make(chan *wireMessage, 1)
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrConnClosed, err)
	}
	c.pending[id] = ch
	c.mu.Unlock()
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	if err := c.enqueue(&wireMessage{ID: idRaw, Method: method, Params: raw}); err != nil {
		c.forget(id)
		return err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return fmt.Errorf("%w: %v", ErrConnClosed, c.Err())
		}
		if resp.Error != nil {
			return resp.Error
		}
		if result == nil || len(resp.Result) == 0 || string(resp.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("codeintel: decode %s result: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		if c.forget(id) {
			_ = c.Notify("$/cancelRequest", map[string]any{"id": id})
		}
		return ctx.Err()
	}
}

// forget drops a pending call; it reports whether the call was still pending.
func (c *conn) forget(id int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.pending[id]; !ok {
		return false
	}
	delete(c.pending, id)
	return true
}

// pendingCount reports the number of calls awaiting a response (tests).
func (c *conn) pendingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	if raw, ok := params.(json.RawMessage); ok {
		return raw, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("codeintel: encode params: %w", err)
	}
	return raw, nil
}

// isRetryable reports LSP errors after which the same request may succeed
// (the document changed or the server was busy).
func isRetryable(err error) bool {
	var re *ResponseError
	if errors.As(err, &re) {
		return re.Code == codeContentModified || re.Code == codeServerCancelled
	}
	return false
}
