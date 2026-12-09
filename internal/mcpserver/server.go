// Package mcpserver is the agy-x MCP server: a thin stdio front end that
// registers the tool catalog and the embedded MCP App views, and forwards
// every tools/call to the long-lived daemon over IPC. It holds no state of its
// own beyond the client's roots, so the host can start and stop it freely.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/tools"
	"github.com/amemiya02/agy-x/internal/uiassets"
)

// Extension identifiers advertised in the server capabilities.
const (
	ExtMCPApps     = "io.modelcontextprotocol/ui"
	ExtAntigravity = tools.AntigravityUIKey
)

// Instructions is sent to the host at initialize.
const Instructions = `agy-x adds a sandbox-aware policy engine, an atomic multi-file patcher with a Shadow Git time machine, isolated worktrees, context X-Ray, long-term project memory, LSP code intelligence and a diff-scoped quality gate.
Prefer x_patch_apply for multi-file edits (verified before anything is written, checkpointed, undoable with x_rewind).
Prefer x_code_outline / x_find_definition / x_find_references over reading whole files.
Use x_worktree_* for parallel or risky work; merges are verified and conflict-checked first.`

// longTools may legitimately run for minutes (they execute project checks).
var longTools = map[string]bool{
	"x_gate_run":        true,
	"x_worktree_verify": true,
	"x_worktree_merge":  true,
	"x_worktree_create": true,
	"x_semantic_rename": true,
	"x_get_diagnostics": true,
	"x_context_compact": true,
}

const (
	defaultToolTimeout = 2 * time.Minute
	longToolTimeout    = 20 * time.Minute
)

// Caller abstracts the daemon client (tests substitute a fake).
type Caller interface {
	Call(ctx context.Context, method string, params, out any) error
}

// Options configures a Server.
type Options struct {
	Client Caller
	Logger *slog.Logger
}

// Server is the MCP front end.
type Server struct {
	srv *mcp.Server
	cl  Caller
	log *slog.Logger

	mu    sync.RWMutex
	roots []string
}

// New builds the server with every catalog tool and UI resource registered.
func New(o Options) *Server {
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{cl: o.Client, log: log}
	caps := &mcp.ServerCapabilities{
		Tools:     &mcp.ToolCapabilities{ListChanged: false},
		Resources: &mcp.ResourceCapabilities{ListChanged: false},
	}
	caps.AddExtension(ExtMCPApps, map[string]any{"mimeTypes": []string{tools.MIMEApp}})
	caps.AddExtension(ExtAntigravity, map[string]any{"entrypoints": true})
	s.srv = mcp.NewServer(&mcp.Implementation{
		Name:    "agy-x",
		Title:   "agy-x",
		Version: buildinfo.Version,
	}, &mcp.ServerOptions{
		Instructions:            Instructions,
		Logger:                  log,
		Capabilities:            caps,
		InitializedHandler:      s.onInitialized,
		RootsListChangedHandler: s.onRootsChanged,
		KeepAlive:               0,
	})
	for _, t := range tools.Catalog() {
		s.srv.AddTool(mcpTool(t), s.handler(t))
	}
	for uri := range tools.Views {
		s.srv.AddResource(viewResource(uri), s.readView)
	}
	return s
}

// MCP returns the underlying go-sdk server (tests connect in-memory).
func (s *Server) MCP() *mcp.Server { return s.srv }

// Run serves on the transport until the client disconnects or ctx ends.
func (s *Server) Run(ctx context.Context, t mcp.Transport) error { return s.srv.Run(ctx, t) }

func mcpTool(t tools.Tool) *mcp.Tool {
	ann := &mcp.ToolAnnotations{
		Title:          t.Title,
		ReadOnlyHint:   t.ReadOnly,
		IdempotentHint: t.Idempotent,
	}
	destructive := t.Destructive
	ann.DestructiveHint = &destructive
	openWorld := false
	ann.OpenWorldHint = &openWorld
	mt := &mcp.Tool{
		Name:        t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: t.Input,
		Annotations: ann,
	}
	if meta := t.Meta(); len(meta) > 0 {
		mt.Meta = mcp.Meta(meta)
	}
	return mt
}

func viewName(uri string) string { return strings.TrimPrefix(uri, "ui://agy-x/") }

func viewMeta(uri string) map[string]any {
	ui := map[string]any{
		// Bundles are fully self-contained: no network origins at all.
		"csp":           map[string]any{"connectDomains": []string{}, "resourceDomains": []string{}},
		"prefersBorder": uri == tools.ViewInline,
	}
	return map[string]any{"ui": ui}
}

func viewResource(uri string) *mcp.Resource {
	name := viewName(uri)
	titles := map[string]string{
		"inline":        "agy-x result card",
		"sidepanel":     "agy-x side panel",
		"dashboard":     "agy-x dashboard",
		"config-viewer": "agy-x policy editor",
	}
	return &mcp.Resource{
		URI:         uri,
		Name:        "agy-x-" + name,
		Title:       titles[name],
		Description: "agy-x MCP App view (" + name + ")",
		MIMEType:    tools.MIMEApp,
		Meta:        mcp.Meta(viewMeta(uri)),
	}
}

func (s *Server) readView(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	if _, ok := tools.Views[uri]; !ok {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	html, err := uiassets.HTML(viewName(uri))
	if err != nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI:      uri,
		MIMEType: tools.MIMEApp,
		Text:     string(html),
		Meta:     mcp.Meta(viewMeta(uri)),
	}}}, nil
}

func (s *Server) onInitialized(ctx context.Context, req *mcp.InitializedRequest) {
	ss := req.Session
	if ss == nil {
		return
	}
	p := ss.InitializeParams()
	if p == nil || p.Capabilities == nil {
		return
	}
	s.log.Debug("client initialized", "client", p.ClientInfo, "roots", p.Capabilities.RootsV2 != nil, "protocol", p.ProtocolVersion)
	// Roots exist only on pre-2026-07-28 sessions (SEP-2577 deprecates them);
	// newer clients pass the workspace as a tool argument and the daemon
	// otherwise falls back to the workspace its hooks last saw.
	if p.Capabilities.RootsV2 != nil {
		// Server→client requests must not run on the notification path.
		go s.refreshRoots(ss)
	}
}

func (s *Server) onRootsChanged(_ context.Context, req *mcp.RootsListChangedRequest) {
	if req.Session != nil {
		go s.refreshRoots(req.Session)
	}
}

func (s *Server) refreshRoots(ss *mcp.ServerSession) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := ss.ListRoots(ctx, &mcp.ListRootsParams{})
	if err != nil {
		s.log.Debug("roots/list failed", "err", err)
		return
	}
	var roots []string
	for _, r := range res.Roots {
		if p := rootPath(r.URI); p != "" {
			roots = append(roots, p)
		}
	}
	s.mu.Lock()
	s.roots = roots
	s.mu.Unlock()
}

// rootPath converts a file:// root URI to a local path.
func rootPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path
	// file:///C:/x → C:/x on Windows.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return p
}

// Roots returns the client's current roots.
func (s *Server) Roots() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.roots...)
}

func (s *Server) handler(t tools.Tool) mcp.ToolHandler {
	caller := "model"
	if t.AppOnly() {
		caller = "app"
	}
	timeout := defaultToolTimeout
	if longTools[t.Name] {
		timeout = longToolTimeout
	}
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := json.RawMessage(req.Params.Arguments)
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage("{}")
		}
		if !json.Valid(args) {
			return errorResult("agy-x: tool arguments are not valid JSON"), nil
		}
		params := protocol.ToolCallParams{Name: t.Name, Arguments: args, Client: caller, Roots: s.Roots()}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var res protocol.ToolCallResult
		if err := s.cl.Call(cctx, protocol.MethodToolCall, params, &res); err != nil {
			return errorResult(callError(t.Name, err)), nil
		}
		return convert(res), nil
	}
}

func callError(name string, err error) string {
	switch {
	case errors.Is(err, client.ErrUnavailable):
		return fmt.Sprintf("agy-x: the agy-x daemon is not running and could not be started, so %s is unavailable (%v). Run `agy-x doctor` to diagnose.", name, err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("agy-x: %s timed out.", name)
	case errors.Is(err, context.Canceled):
		return fmt.Sprintf("agy-x: %s was cancelled.", name)
	}
	var rpcErr *protocol.Error
	if errors.As(err, &rpcErr) {
		return "agy-x: " + rpcErr.Message
	}
	return fmt.Sprintf("agy-x: %s failed: %v", name, err)
}

func errorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: true}
}

func convert(r protocol.ToolCallResult) *mcp.CallToolResult {
	out := &mcp.CallToolResult{IsError: r.IsError, StructuredContent: r.StructuredContent}
	for _, c := range r.Content {
		out.Content = append(out.Content, &mcp.TextContent{Text: c.Text})
	}
	if len(out.Content) == 0 {
		out.Content = []mcp.Content{&mcp.TextContent{Text: ""}}
	}
	if len(r.Meta) > 0 {
		out.Meta = mcp.Meta(r.Meta)
	}
	return out
}

// Main runs the stdio MCP server (`agy-x mcp-server`).
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	for _, a := range args {
		switch a {
		case "-h", "--help":
			fmt.Fprintln(stdout, "usage: agy-x mcp-server\n\nServes the agy-x MCP tools and MCP App views on stdio (started by Antigravity from mcp_config.json).")
			return 0
		default:
			fmt.Fprintf(stderr, "agy-x mcp-server: unknown argument %q\n", a)
			return 2
		}
	}
	level := slog.LevelWarn
	if os.Getenv("AGYX_MCP_DEBUG") != "" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	cl, err := client.New()
	if err != nil {
		fmt.Fprintf(stderr, "agy-x mcp-server: %v\n", err)
		return 1
	}
	// A daemon left over from an older install is replaced in the background
	// so initialize is never delayed.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := cl.EnsureCurrent(ctx); err != nil {
			log.Warn("daemon not ready", "err", err)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := New(Options{Client: cl, Logger: log})
	var t mcp.Transport = &mcp.StdioTransport{}
	if stdin != os.Stdin || stdout != os.Stdout {
		t = &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopWriteCloser{stdout}}
	}
	if err := s.Run(ctx, t); err != nil && !errors.Is(err, context.Canceled) && !isEOF(err) {
		fmt.Fprintf(stderr, "agy-x mcp-server: %v\n", err)
		return 1
	}
	return 0
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func isEOF(err error) bool {
	return errors.Is(err, io.EOF) || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "closed")
}
