// Package protocol defines every wire contract agy-x speaks: JSON-RPC 2.0 for
// the local control plane, and the Antigravity lifecycle-hook I/O payloads.
package protocol

import (
	"encoding/json"
	"fmt"
)

// Version is the JSON-RPC version tag.
const Version = "2.0"

// Standard and agy-x specific JSON-RPC error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603

	CodeUnavailable   = -32001 // subsystem not ready / shutting down
	CodeTimeout       = -32002
	CodePolicyDenied  = -32003
	CodeConflict      = -32004 // optimistic-concurrency or merge conflict
	CodeNotFound      = -32005
	CodeVersionSkew   = -32006
	CodeUnauthorized  = -32007
	CodeLimitExceeded = -32008
)

// Request is a JSON-RPC request or notification (ID == nil).
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the request expects no response.
func (r *Request) IsNotification() bool { return len(r.ID) == 0 || string(r.ID) == "null" }

// Response is a JSON-RPC response.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC error object. It implements error.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// Errorf builds an *Error.
func Errorf(code int, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// NewRequest marshals params into a request.
func NewRequest(id int64, method string, params any) (*Request, error) {
	req := &Request{JSONRPC: Version, Method: method}
	if id != 0 {
		req.ID = json.RawMessage(fmt.Sprintf("%d", id))
	}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("protocol: marshal params for %s: %w", method, err)
		}
		req.Params = b
	}
	return req, nil
}

// NewResult builds a success response.
func NewResult(id json.RawMessage, result any) *Response {
	resp := &Response{JSONRPC: Version, ID: id}
	b, err := json.Marshal(result)
	if err != nil {
		resp.Error = Errorf(CodeInternal, "marshal result: %v", err)
		return resp
	}
	resp.Result = b
	return resp
}

// NewError builds an error response.
func NewError(id json.RawMessage, err error) *Response {
	resp := &Response{JSONRPC: Version, ID: id}
	if e, ok := err.(*Error); ok {
		resp.Error = e
	} else {
		resp.Error = &Error{Code: CodeInternal, Message: err.Error()}
	}
	if len(resp.ID) == 0 {
		resp.ID = json.RawMessage("null")
	}
	return resp
}
