package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/buildinfo"
	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/proc"
	"github.com/amemiya02/agy-x/internal/store"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/tools"
	"github.com/amemiya02/agy-x/internal/transcript"
)

// MCP tool-schema cost. Every enabled MCP server's tool definitions are sent
// with each model request, so their size is fixed context overhead. agy-x's
// own cost is computed from its catalog; other servers are measured by
// starting them briefly and calling tools/list — only when the user enabled
// it ([transcript] probe_mcp), only for servers from the user-level host
// configuration (never from a repository), and with results cached.

// EnvHostConfigDir overrides the host's user configuration directory
// (default ~/.gemini/config).
const EnvHostConfigDir = "AGYX_HOST_CONFIG_DIR"

const (
	probeTimeout   = 15 * time.Second
	probeBudget    = 45 * time.Second
	probeCacheTTL  = 7 * 24 * time.Hour
	probeMaxLine   = 16 << 20
	probeMaxPages  = 50
	probeParallel  = 4
	probeProtoVers = "2025-06-18"
)

type mcpServerSpec struct {
	Key     string            `json:"key"` // source#name
	Name    string            `json:"name"`
	Source  string            `json:"source"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	URL     string            `json:"url,omitempty"`
	Env     map[string]string `json:"-"`
	plugin  string
	usesDat bool
}

func (s mcpServerSpec) hash() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%q|%s|%s", s.Command, s.Args, s.Cwd, s.URL)
	for _, k := range sortedKeys(s.Env) {
		fmt.Fprintf(&b, "|%s=%s", k, s.Env[k])
	}
	return textutil.ShortHash(b.String())
}

func hostConfigDir() string {
	if v := os.Getenv(EnvHostConfigDir); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "config")
}

type mcpConfigFile struct {
	MCPServers map[string]struct {
		Command   string            `json:"command"`
		Args      []string          `json:"args"`
		Env       map[string]string `json:"env"`
		Cwd       string            `json:"cwd"`
		URL       string            `json:"url"`
		ServerURL string            `json:"serverUrl"`
		HTTPURL   string            `json:"httpUrl"`
		Disabled  bool              `json:"disabled"`
	} `json:"mcpServers"`
}

// hostMCPServers lists stdio/remote servers from the user-level host config
// and globally installed plugins (agy-x itself excluded).
func hostMCPServers() []mcpServerSpec {
	dir := hostConfigDir()
	if dir == "" {
		return nil
	}
	var out []mcpServerSpec
	read := func(path, source, plugin string) {
		b, err := os.ReadFile(path)
		if err != nil || len(strings.TrimSpace(string(b))) == 0 {
			return
		}
		var f mcpConfigFile
		if json.Unmarshal(b, &f) != nil {
			return
		}
		for _, name := range sortedKeys(f.MCPServers) {
			c := f.MCPServers[name]
			if c.Disabled {
				continue
			}
			s := mcpServerSpec{Name: name, Source: source, Command: c.Command, Args: c.Args, Cwd: c.Cwd, Env: c.Env, plugin: plugin}
			s.URL = firstNonEmptyStr(c.URL, c.ServerURL, c.HTTPURL)
			s.Key = source + "#" + name
			s.expand()
			if s.isAgyX() {
				continue
			}
			out = append(out, s)
		}
	}
	read(filepath.Join(dir, "mcp_config.json"), "user", "")
	plugins, _ := os.ReadDir(filepath.Join(dir, "plugins"))
	for _, e := range plugins {
		if !e.IsDir() || e.Name() == "agy-x" {
			continue
		}
		pd := filepath.Join(dir, "plugins", e.Name())
		read(filepath.Join(pd, "mcp_config.json"), "plugin:"+e.Name(), pd)
	}
	return out
}

func (s *mcpServerSpec) expand() {
	repl := func(v string) string {
		if strings.Contains(v, "${PLUGIN_DATA}") {
			s.usesDat = true
		}
		if s.plugin != "" {
			v = strings.ReplaceAll(v, "${PLUGIN_ROOT}", s.plugin)
		}
		return v
	}
	s.Command = repl(s.Command)
	for i := range s.Args {
		s.Args[i] = repl(s.Args[i])
	}
	s.Cwd = repl(s.Cwd)
	for k, v := range s.Env {
		s.Env[k] = repl(v)
	}
	if s.Cwd == "" && s.plugin != "" {
		s.Cwd = s.plugin
	}
}

func (s mcpServerSpec) isAgyX() bool {
	base := strings.TrimSuffix(filepath.Base(s.Command), ".exe")
	if base != "agy-x" {
		return false
	}
	for _, a := range s.Args {
		if a == "mcp-server" {
			return true
		}
	}
	return false
}

// selfSchemaCost measures agy-x's model-visible tool definitions as sent.
func selfSchemaCost() transcript.MCPSchemaCost {
	n, size := 0, 0
	for _, t := range tools.Catalog() {
		if t.AppOnly() {
			continue
		}
		b, _ := json.Marshal(map[string]any{
			"name": t.Name, "title": t.Title, "description": t.Description, "inputSchema": t.Input, "_meta": t.Meta(),
			"annotations": map[string]any{"readOnlyHint": t.ReadOnly, "destructiveHint": t.Destructive, "idempotentHint": t.Idempotent, "openWorldHint": false},
		})
		size += len(b)
		n++
	}
	return transcript.MCPSchemaCost{Server: "agy-x", Tools: n, Bytes: size}
}

type probeRow struct {
	Tools int    `json:"tools"`
	Bytes int    `json:"bytes"`
	Error string `json:"error,omitempty"`
	At    int64  `json:"at"`
	Hash  string `json:"-"`
}

func (d *Daemon) probeCache(ctx context.Context) map[string]probeRow {
	out := map[string]probeRow{}
	rows, err := d.store.DB().QueryContext(ctx, `SELECT server, config_hash, tools, schema_bytes, detail_json, probed_at FROM mcp_probe_cache`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key, hash, detail string
		var r probeRow
		if rows.Scan(&key, &hash, &r.Tools, &r.Bytes, &detail, &r.At) != nil {
			continue
		}
		var det struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(detail), &det)
		r.Error, r.Hash = det.Error, hash
		out[key] = r
	}
	return out
}

// mcpSchemaCosts returns measured schema costs plus a note on what was not
// measured. force re-probes (when probing is enabled).
func (d *Daemon) mcpSchemaCosts(ctx context.Context, cfg *config.Config, force bool) ([]transcript.MCPSchemaCost, string) {
	costs := []transcript.MCPSchemaCost{selfSchemaCost()}
	specs := hostMCPServers()
	if len(specs) == 0 {
		return costs, ""
	}
	cache := d.probeCache(ctx)
	now := time.Now()
	var todo []mcpServerSpec
	var remote, failed []string
	for _, s := range specs {
		if s.URL != "" && s.Command == "" {
			remote = append(remote, s.Name)
			continue
		}
		c, ok := cache[s.Key]
		fresh := ok && c.Hash == s.hash() && now.Sub(time.UnixMilli(c.At)) < probeCacheTTL
		if fresh && !force {
			if c.Error == "" {
				costs = append(costs, transcript.MCPSchemaCost{Server: s.Name, Tools: c.Tools, Bytes: c.Bytes})
			} else {
				failed = append(failed, s.Name)
			}
			continue
		}
		todo = append(todo, s)
	}
	var notes []string
	if len(todo) > 0 {
		if !cfg.Transcript.ProbeMCP {
			notes = append(notes, fmt.Sprintf("%d other MCP server(s) not measured: set [transcript] probe_mcp = true in agy-x.toml to let agy-x start each configured server briefly and measure its tool schemas.", len(todo)))
		} else {
			measured, errs := d.probeServers(ctx, todo)
			costs = append(costs, measured...)
			failed = append(failed, errs...)
		}
	}
	if len(remote) > 0 {
		notes = append(notes, "remote MCP servers not measured: "+strings.Join(remote, ", "))
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		notes = append(notes, "MCP servers that could not be measured: "+strings.Join(failed, ", "))
	}
	return costs, strings.Join(notes, "\n")
}

func (d *Daemon) probeServers(ctx context.Context, specs []mcpServerSpec) ([]transcript.MCPSchemaCost, []string) {
	p := &d.sub.phase2
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	dataRoot, err := os.MkdirTemp("", "agy-x-probe-")
	if err != nil {
		return nil, names(specs)
	}
	defer os.RemoveAll(dataRoot)
	var mu sync.Mutex
	var costs []transcript.MCPSchemaCost
	var failed []string
	sem := make(chan struct{}, probeParallel)
	var wg sync.WaitGroup
	for i, s := range specs {
		wg.Add(1)
		go func(i int, s mcpServerSpec) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				mu.Lock()
				failed = append(failed, s.Name)
				mu.Unlock()
				return
			}
			defer func() { <-sem }()
			data := filepath.Join(dataRoot, fmt.Sprintf("s%d", i))
			_ = os.MkdirAll(data, 0o700)
			pctx, pcancel := context.WithTimeout(ctx, probeTimeout)
			n, size, err := probeMCPServer(pctx, s, data)
			pcancel()
			row := probeRow{Tools: n, Bytes: size, At: store.Now()}
			if err != nil {
				row.Error = textutil.FirstLine(err.Error(), 300)
				d.log.Info("mcp schema probe failed", "server", s.Key, "err", err)
			}
			d.saveProbe(s, row)
			mu.Lock()
			if err != nil {
				failed = append(failed, s.Name)
			} else {
				costs = append(costs, transcript.MCPSchemaCost{Server: s.Name, Tools: n, Bytes: size})
			}
			mu.Unlock()
		}(i, s)
	}
	wg.Wait()
	sort.Slice(costs, func(i, j int) bool { return costs[i].Bytes > costs[j].Bytes })
	return costs, failed
}

func (d *Daemon) saveProbe(s mcpServerSpec, r probeRow) {
	detail, _ := json.Marshal(map[string]any{"error": r.Error, "source": s.Source, "command": s.Command})
	hash := s.hash()
	d.store.WriteAsync(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO mcp_probe_cache(server, config_hash, tools, schema_bytes, detail_json, probed_at) VALUES(?,?,?,?,?,?)
ON CONFLICT(server) DO UPDATE SET config_hash=excluded.config_hash, tools=excluded.tools, schema_bytes=excluded.schema_bytes, detail_json=excluded.detail_json, probed_at=excluded.probed_at`,
			s.Key, hash, r.Tools, r.Bytes, string(detail), r.At)
		return err
	})
}

func names(specs []mcpServerSpec) []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.Name
	}
	return out
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// probeMCPServer starts one stdio MCP server in its own process group,
// performs initialize + tools/list (all pages) and kills the tree.
func probeMCPServer(ctx context.Context, s mcpServerSpec, dataDir string) (int, int, error) {
	if s.Command == "" {
		return 0, 0, errors.New("no command")
	}
	cmd := exec.Command(s.Command, s.Args...)
	if s.Cwd != "" {
		cmd.Dir = s.Cwd
	}
	cmd.Env = os.Environ()
	if s.plugin != "" {
		cmd.Env = append(cmd.Env, "PLUGIN_ROOT="+s.plugin, "PLUGIN_DATA="+dataDir)
	}
	for _, k := range sortedKeys(s.Env) {
		cmd.Env = append(cmd.Env, k+"="+strings.ReplaceAll(s.Env[k], "${PLUGIN_DATA}", dataDir))
	}
	for i, a := range cmd.Args {
		cmd.Args[i] = strings.ReplaceAll(a, "${PLUGIN_DATA}", dataDir)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	cmd.Stderr = io.Discard
	g, err := proc.Start(cmd)
	if err != nil {
		return 0, 0, err
	}
	go func() { _ = g.Wait() }()
	defer func() {
		_ = stdin.Close()
		_ = g.Terminate(500 * time.Millisecond)
		_ = g.Close()
	}()

	msgs := make(chan rpcMsg, 16)
	go func() {
		defer close(msgs)
		r := bufio.NewReaderSize(stdout, 64<<10)
		for {
			line, err := readLimitedLine(r, probeMaxLine)
			if len(line) > 0 {
				var m rpcMsg
				if json.Unmarshal(line, &m) == nil {
					select {
					case msgs <- m:
					case <-ctx.Done():
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var wmu sync.Mutex
	send := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		wmu.Lock()
		defer wmu.Unlock()
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	call := func(id int, method string, params any) (json.RawMessage, error) {
		if err := send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return nil, err
		}
		want := fmt.Sprint(id)
		for {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("%s: %w", method, ctx.Err())
			case m, ok := <-msgs:
				if !ok {
					return nil, fmt.Errorf("%s: server exited", method)
				}
				if m.Method != "" && len(m.ID) > 0 {
					// Server→client request: answer so the server never stalls.
					switch m.Method {
					case "ping":
						_ = send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
					case "roots/list":
						_ = send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"roots": []any{}}})
					default:
						_ = send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
					}
					continue
				}
				if string(m.ID) != want {
					continue
				}
				if m.Error != nil {
					return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
				}
				return m.Result, nil
			}
		}
	}
	if _, err := call(1, "initialize", map[string]any{
		"protocolVersion": probeProtoVers,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "agy-x-schema-probe", "version": buildinfo.Version},
	}); err != nil {
		return 0, 0, err
	}
	if err := send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return 0, 0, err
	}
	count, size := 0, 0
	cursor := ""
	for page := 0; page < probeMaxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := call(2+page, "tools/list", params)
		if err != nil {
			return count, size, err
		}
		var lr struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &lr); err != nil {
			return count, size, fmt.Errorf("tools/list: %w", err)
		}
		for _, t := range lr.Tools {
			count++
			size += len(t)
		}
		if lr.NextCursor == "" {
			break
		}
		cursor = lr.NextCursor
	}
	return count, size, nil
}

// readLimitedLine reads one newline-terminated line, discarding the excess
// of a line longer than max.
func readLimitedLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) <= max {
			buf = append(buf, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

func firstNonEmptyStr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
