package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amemiya02/agy-x/internal/client"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/tools"
)

var external = regexp.MustCompile(`(?i)<script[^>]+src=|<link[^>]+href=["']https?:|@import\s+url\(|https?://fonts\.`)

type fakeDaemon struct {
	mu    sync.Mutex
	calls []protocol.ToolCallParams
	err   error
}

func (f *fakeDaemon) Call(ctx context.Context, method string, params, out any) error {
	if method != protocol.MethodToolCall {
		return fmt.Errorf("unexpected method %s", method)
	}
	p := params.(protocol.ToolCallParams)
	f.mu.Lock()
	f.calls = append(f.calls, p)
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	res := out.(*protocol.ToolCallResult)
	*res = protocol.ToolCallResult{
		Content:           []protocol.TextContent{{Type: "text", Text: "ok " + p.Name}},
		StructuredContent: map[string]any{"name": p.Name, "args": json.RawMessage(p.Arguments)},
	}
	return nil
}

func (f *fakeDaemon) last() protocol.ToolCallParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func connect(t *testing.T, fd *fakeDaemon, version string, roots ...string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(Options{Client: fd})
	st, ct := mcp.NewInMemoryTransports()
	go s.Run(ctx, st)
	caps := &mcp.ClientCapabilities{}
	caps.AddExtension(ExtMCPApps, map[string]any{"mimeTypes": []string{tools.MIMEApp}})
	caps.RootsV2 = &mcp.RootCapabilities{ListChanged: true}
	c := mcp.NewClient(&mcp.Implementation{Name: "test-host", Version: "1"}, &mcp.ClientOptions{Capabilities: caps})
	for _, r := range roots {
		c.AddRoots(&mcp.Root{URI: r})
	}
	cs, err := c.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestCatalogRegistered(t *testing.T) {
	cs := connect(t, &fakeDaemon{}, "")
	ctx := context.Background()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		got[tl.Name] = tl
	}
	for _, want := range tools.Catalog() {
		tl, ok := got[want.Name]
		if !ok {
			t.Errorf("tool %s not listed", want.Name)
			continue
		}
		meta := tl.Meta
		ui, _ := meta["ui"].(map[string]any)
		if want.View != "" && (ui == nil || ui["resourceUri"] != want.View) {
			t.Errorf("%s: _meta.ui.resourceUri = %v, want %s", want.Name, ui, want.View)
		}
		if want.AppOnly() {
			vis, _ := ui["visibility"].([]any)
			if len(vis) != 1 || vis[0] != "app" {
				t.Errorf("%s: app-only visibility missing: %v", want.Name, ui)
			}
		}
		if len(want.Entrypoints) > 0 {
			ag, _ := meta[tools.AntigravityUIKey].(map[string]any)
			if ag == nil || ag["entrypoints"] == nil {
				t.Errorf("%s: antigravity entrypoints missing", want.Name)
			}
		}
		if tl.Annotations == nil || tl.Annotations.ReadOnlyHint != want.ReadOnly {
			t.Errorf("%s: annotations %+v", want.Name, tl.Annotations)
		}
	}
	if len(got) != len(tools.Catalog()) {
		t.Errorf("listed %d tools, catalog has %d", len(got), len(tools.Catalog()))
	}
	init := cs.InitializeResult()
	if init.Capabilities.Extensions[ExtMCPApps] == nil {
		t.Errorf("MCP Apps extension not advertised: %+v", init.Capabilities.Extensions)
	}
	if !strings.Contains(init.Instructions, "x_patch_apply") {
		t.Errorf("instructions missing")
	}
}

func TestViewsServed(t *testing.T) {
	cs := connect(t, &fakeDaemon{}, "")
	ctx := context.Background()
	list, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Resources) != len(tools.Views) {
		t.Fatalf("resources %d, want %d", len(list.Resources), len(tools.Views))
	}
	for uri := range tools.Views {
		rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("%s: %v", uri, err)
		}
		c := rr.Contents[0]
		if c.MIMEType != tools.MIMEApp {
			t.Errorf("%s mime %q", uri, c.MIMEType)
		}
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.Text)), "<!doctype html") {
			t.Errorf("%s: not an HTML document", uri)
		}
		if external.MatchString(c.Text) {
			t.Errorf("%s references external assets", uri)
		}
	}
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "ui://agy-x/../../etc/passwd"}); err == nil {
		t.Errorf("unknown resource served")
	}
}

// TestLegacyRoots covers pre-2026-07-28 sessions, where the client's roots
// are fetched after initialized and forwarded as workspace hints.
func TestLegacyRoots(t *testing.T) {
	fd := &fakeDaemon{}
	cs := connect(t, fd, "2025-06-18", "file:///work/repo")
	ctx := context.Background()
	// Roots are fetched asynchronously after initialized.
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "x_checkpoint_list", Arguments: map[string]any{"limit": 3}})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("unexpected error result: %+v", res)
		}
		if txt := res.Content[0].(*mcp.TextContent).Text; txt != "ok x_checkpoint_list" {
			t.Fatalf("content %q", txt)
		}
		p := fd.last()
		if p.Client != "model" || string(p.Arguments) != `{"limit":3}` {
			t.Fatalf("params %+v", p)
		}
		if len(p.Roots) == 1 && p.Roots[0] == "/work/repo" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("roots never forwarded: %v", p.Roots)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCallForwarding(t *testing.T) {
	fd := &fakeDaemon{}
	cs := connect(t, fd, "")
	ctx := context.Background()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "x_checkpoint_list", Arguments: map[string]any{"limit": 3}})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	if p := fd.last(); p.Client != "model" || string(p.Arguments) != `{"limit":3}` || len(p.Roots) != 0 {
		t.Fatalf("params %+v", p)
	}
	if sc, _ := res.StructuredContent.(map[string]any); sc["name"] != "x_checkpoint_list" {
		t.Fatalf("structured content not forwarded: %#v", res.StructuredContent)
	}
	// App-only tools are tagged as app calls.
	var appTool string
	for _, tl := range tools.Catalog() {
		if tl.AppOnly() {
			appTool = tl.Name
			break
		}
	}
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: appTool}); err != nil {
		t.Fatal(err)
	}
	if p := fd.last(); p.Client != "app" || string(p.Arguments) != "{}" {
		t.Fatalf("app call params %+v", p)
	}
}

func TestDaemonUnavailable(t *testing.T) {
	fd := &fakeDaemon{err: fmt.Errorf("%w: dial: refused", client.ErrUnavailable)}
	cs := connect(t, fd, "")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "x_profile"})
	if err != nil {
		t.Fatal(err)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	if !res.IsError || !strings.Contains(txt, "agy-x doctor") {
		t.Fatalf("want actionable error result, got %+v %q", res, txt)
	}
	fd.mu.Lock()
	fd.err = &protocol.Error{Code: protocol.CodeInvalidParams, Message: "bad profile"}
	fd.mu.Unlock()
	res, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "x_profile"})
	if txt := res.Content[0].(*mcp.TextContent).Text; !res.IsError || txt != "agy-x: bad profile" {
		t.Fatalf("rpc error mapping: %q", txt)
	}
}

func TestRootPath(t *testing.T) {
	cases := map[string]string{
		"file:///home/u/repo":      "/home/u/repo",
		"file:///C:/Users/u/repo":  "C:/Users/u/repo",
		"file:///tmp/a%20b":        "/tmp/a b",
		"https://example.com/repo": "",
	}
	for in, want := range cases {
		if got := rootPath(in); got != want {
			t.Errorf("rootPath(%q) = %q, want %q", in, got, want)
		}
	}
}
