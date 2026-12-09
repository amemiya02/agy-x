package daemon

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/store"
)

func (h *harness) toolAs(client, name string, args map[string]any) protocol.ToolCallResult {
	h.t.Helper()
	raw, _ := json.Marshal(args)
	var res protocol.ToolCallResult
	if err := h.call(protocol.MethodToolCall, protocol.ToolCallParams{Name: name, Arguments: raw, Client: client}, &res); err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	return res
}

func TestAgyxToolCallResolution(t *testing.T) {
	cases := []struct {
		tc   protocol.ToolCall
		want string
		args string
		ours bool
	}{
		{protocol.ToolCall{Name: "mcp_tool", Args: map[string]any{"ServerName": "agy-x", "ToolName": "x_worktree_create", "Arguments": `{"name":"a"}`}}, "x_worktree_create", `{"name":"a"}`, true},
		{protocol.ToolCall{Name: "call_mcp_tool", Args: map[string]any{"server_name": "agy-x_core", "tool_name": "x_gate_run", "arguments": map[string]any{"all": true}}}, "x_gate_run", `{"all":true}`, true},
		{protocol.ToolCall{Name: "agy-x_core_x_worktree_list", Args: map[string]any{}}, "x_worktree_list", `{}`, true},
		{protocol.ToolCall{Name: "mcp__agy-x__x_worktree_diff", Args: map[string]any{"name": "w"}}, "x_worktree_diff", `{"name":"w"}`, true},
		{protocol.ToolCall{Name: "agy-x/x_review_scope", Args: nil}, "x_review_scope", `null`, true},
		{protocol.ToolCall{Name: "mcp_tool", Args: map[string]any{"ServerName": "agy-x_core", "ToolName": "app_config_write", "Arguments": `{}`}}, "app_config_write", `{}`, true},
		// Another server's tool that happens to share a name is not agy-x's.
		{protocol.ToolCall{Name: "mcp_tool", Args: map[string]any{"ServerName": "other", "ToolName": "app_state", "Arguments": `{}`}}, "app_state", `{}`, false},
		{protocol.ToolCall{Name: "mcp__other__app_state", Args: map[string]any{}}, "app_state", `{}`, false},
		{protocol.ToolCall{Name: "view_file", Args: map[string]any{"AbsolutePath": "/x"}}, "", "", false},
		{protocol.ToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "x_gate_run"}}, "", "", false},
	}
	for i, c := range cases {
		name, args, ours, ok := agyxToolCall(&c.tc)
		if c.want == "" {
			if ok {
				t.Errorf("case %d: resolved %q for a non-agy-x call", i, name)
			}
			continue
		}
		if !ok || name != c.want || ours != c.ours {
			t.Errorf("case %d: got %q ok=%v ours=%v, want %q ours=%v", i, name, ok, ours, c.want, c.ours)
			continue
		}
		if argsKey(args) != argsKey(json.RawMessage(c.args)) {
			t.Errorf("case %d: args %v do not hash like %s", i, args, c.args)
		}
	}
}

// An agent that names an agy-x app-only tool is refused in PreToolUse, and
// the refused call is not announced for attribution.
func TestAppOnlyToolDeniedToAgent(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	conv := "agent-conv"
	h.hook(protocol.EventSessionStart, protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws})
	for _, tc := range []protocol.ToolCall{
		{Name: "mcp_tool", Args: map[string]any{"ServerName": "agy-x_core", "ToolName": "app_config_write", "Arguments": `{"edits":[]}`}},
		{Name: "mcp__agy-x__app_rewind", Args: map[string]any{}},
		{Name: "agy-x_core_app_profile_set", Args: map[string]any{"profile": "dev"}},
	} {
		o := h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws, ToolCall: &tc})
		if o.Decision != protocol.DecisionDeny || !strings.Contains(o.Reason, "app-only") {
			t.Errorf("%s: %+v", tc.Name, o)
		}
	}
	// A model-visible agy-x tool is not refused.
	o := h.preTool(protocol.HookInput{ConversationID: conv, WorkspacePaths: []string{ws}, Cwd: ws,
		ToolCall: &protocol.ToolCall{Name: "mcp_tool", Args: map[string]any{"ServerName": "agy-x_core", "ToolName": "x_review_scope", "Arguments": `{}`}}})
	if o.Decision == protocol.DecisionDeny {
		t.Errorf("x_review_scope denied: %+v", o)
	}
}

func TestAttributionClaim(t *testing.T) {
	var a attribution
	now := time.Now()
	a.note("conv-a", "x_worktree_create", map[string]any{"name": "one"}, now)
	a.note("conv-b", "x_worktree_create", map[string]any{"name": "two"}, now)
	if c, ok := a.claim("x_worktree_create", json.RawMessage(`{"name":"two"}`), now); !ok || c != "conv-b" {
		t.Fatalf("exact match: %q %v", c, ok)
	}
	// One live announcement left: taken even when the host reformatted args.
	if c, ok := a.claim("x_worktree_create", json.RawMessage(`{"name":"ONE"}`), now); !ok || c != "conv-a" {
		t.Fatalf("single fallback: %q %v", c, ok)
	}
	if _, ok := a.claim("x_worktree_create", nil, now); ok {
		t.Fatal("claimed with nothing announced")
	}
	// Two candidates and no exact match: ambiguous, no guess.
	a.note("conv-a", "x_gate_run", map[string]any{"all": true}, now)
	a.note("conv-b", "x_gate_run", map[string]any{"all": false}, now)
	if c, ok := a.claim("x_gate_run", json.RawMessage(`{}`), now); ok {
		t.Fatalf("ambiguous claim resolved to %q", c)
	}
	// Announcements expire.
	a.note("conv-c", "x_worktree_list", nil, now.Add(-3*attribTTL))
	if _, ok := a.claim("x_worktree_list", json.RawMessage(`{}`), now); ok {
		t.Fatal("expired announcement claimed")
	}
	// Bounded per tool.
	for i := range attribPerTool * 2 {
		a.note(fmt.Sprintf("c%d", i), "x_review_scope", map[string]any{"i": i}, now)
	}
	if n := len(a.pending["x_review_scope"]); n > attribPerTool {
		t.Fatalf("%d pending announcements kept", n)
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestReviewScope(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	os.WriteFile(filepath.Join(ws, "b.txt"), []byte("keep\ndrop\n"), 0o644)
	gitIn(t, ws, "add", "b.txt")
	gitIn(t, ws, "commit", "-q", "-m", "b")
	// Modified, deleted, untracked (with a space in the name), ignored.
	os.WriteFile(filepath.Join(ws, "a.txt"), []byte("one\ntwo\nthree\n"), 0o644)
	os.Remove(filepath.Join(ws, "b.txt"))
	os.WriteFile(filepath.Join(ws, "new file.go"), []byte("package x\n\nfunc F() {}\n"), 0o644)
	os.WriteFile(filepath.Join(ws, ".env.local"), []byte("SECRET=1\n"), 0o644)

	res := h.tool("x_review_scope", map[string]any{"workspace": ws})
	if res.IsError {
		t.Fatal(resultText(res))
	}
	data := structured(t, res)
	files := map[string]map[string]any{}
	for _, f := range data["files"].([]any) {
		m := f.(map[string]any)
		files[m["path"].(string)] = m
	}
	if files["a.txt"]["status"] != "M" || files["b.txt"]["status"] != "D" || files["new file.go"]["status"] != "U" {
		t.Fatalf("files: %v", files)
	}
	if _, ok := files[".env.local"]; ok {
		t.Fatal("ignored file in review scope")
	}
	if anchors := fmt.Sprint(files["a.txt"]["anchors"]); !strings.Contains(anchors, "a.txt:1-3") {
		t.Fatalf("a.txt anchors %s", anchors)
	}
	if anchors := fmt.Sprint(files["new file.go"]["anchors"]); !strings.Contains(anchors, "new file.go:1-3") {
		t.Fatalf("untracked anchors %s", anchors)
	}
	text := resultText(res)
	for _, want := range []string{"+three", "-drop", "+func F() {}", "uncommitted changes against HEAD"} {
		if !strings.Contains(text, want) {
			t.Fatalf("review text lacks %q:\n%s", want, text)
		}
	}

	// Branch review against a base, limited to one path.
	gitIn(t, ws, "checkout", "-q", "-b", "feature")
	gitIn(t, ws, "add", "-A")
	gitIn(t, ws, "commit", "-q", "-m", "feature")
	res = h.tool("x_review_scope", map[string]any{"workspace": ws, "base": "main", "path": "a.txt"})
	data = structured(t, res)
	if fl := data["files"].([]any); len(fl) != 1 || fl[0].(map[string]any)["path"] != "a.txt" {
		t.Fatalf("path-limited branch review: %v", data["files"])
	}
	if res := h.tool("x_review_scope", map[string]any{"workspace": ws, "path": "../outside"}); !res.IsError {
		t.Fatal("path outside the workspace accepted")
	}
	if res := h.tool("x_review_scope", map[string]any{"workspace": ws, "base": "--output=/tmp/x"}); !res.IsError {
		t.Fatal("option-shaped base accepted")
	}

	// Paging: a large untracked file spans pages; a changed diff invalidates the cursor.
	var big strings.Builder
	for i := range 6000 {
		fmt.Fprintf(&big, "line %05d of a large generated file\n", i)
	}
	os.WriteFile(filepath.Join(ws, "big.txt"), []byte(big.String()), 0o644)
	res = h.tool("x_review_scope", map[string]any{"workspace": ws})
	data = structured(t, res)
	next, _ := data["nextCursor"].(string)
	if next == "" || len(resultText(res)) > 32<<10 {
		t.Fatalf("first page: next %q, %d bytes", next, len(resultText(res)))
	}
	seen := len(data["patch"].(string))
	total := int(data["total"].(float64))
	for pages := 1; next != ""; pages++ {
		if pages > 20 {
			t.Fatal("paging does not terminate")
		}
		res = h.tool("x_review_scope", map[string]any{"workspace": ws, "cursor": next})
		if res.IsError {
			t.Fatal(resultText(res))
		}
		data = structured(t, res)
		seen += len(data["patch"].(string))
		next, _ = data["nextCursor"].(string)
		if next != "" {
			os.WriteFile(filepath.Join(ws, "zz.txt"), []byte("late\n"), 0o644)
			if r := h.tool("x_review_scope", map[string]any{"workspace": ws, "cursor": next}); !r.IsError || !strings.Contains(resultText(r), "changed") {
				t.Fatalf("stale cursor accepted: %s", resultText(r))
			}
			os.Remove(filepath.Join(ws, "zz.txt"))
		}
	}
	if seen != total {
		t.Fatalf("pages cover %d of %d bytes", seen, total)
	}
}

func TestConfigEditorTools(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	ws := newRepo(t)
	path := filepath.Join(ws, "agy-x.toml")

	res := h.toolAs("app", "app_config_read", map[string]any{"workspace": ws})
	if res.IsError {
		t.Fatal(resultText(res))
	}
	st := structured(t, res)
	if st["path"] != path || st["exists"] != false || st["layer"] != "workspace" {
		t.Fatalf("read default target: %v", st)
	}
	for _, bad := range []string{filepath.Join(ws, "a.txt"), "/etc/passwd", filepath.Join(ws, "sub", "agy-x.toml")} {
		if r := h.toolAs("app", "app_config_read", map[string]any{"workspace": ws, "path": bad}); !r.IsError {
			t.Fatalf("read of %s allowed", bad)
		}
	}
	// A symlink named like the config does not smuggle another file in.
	other := filepath.Join(t.TempDir(), "agy-x.toml")
	os.WriteFile(other, []byte("version = 1\n"), 0o644)
	linkDir := filepath.Join(ws, "linked")
	if err := os.Symlink(filepath.Dir(other), linkDir); err == nil {
		if r := h.toolAs("app", "app_config_read", map[string]any{"workspace": ws, "path": filepath.Join(linkDir, "agy-x.toml")}); !r.IsError {
			t.Fatal("symlinked config outside the allowed set was readable")
		}
	}

	edits := []config.Edit{{Op: "set", Path: []string{"gate", "max_attempts"}, Value: json.RawMessage(`5`)}}
	res = h.toolAs("app", "app_config_validate", map[string]any{"workspace": ws, "path": path, "edits": edits})
	if v := structured(t, res); res.IsError || v["valid"] != true || !strings.Contains(v["content"].(string), "max_attempts = 5") {
		t.Fatalf("validate: %s %v", resultText(res), v)
	}
	bad := []config.Edit{{Op: "set", Path: []string{"profile"}, Value: json.RawMessage(`"no-such-profile"`)}}
	if v := structured(t, h.toolAs("app", "app_config_validate", map[string]any{"workspace": ws, "path": path, "edits": bad})); v["valid"] == true {
		t.Fatalf("invalid profile validated: %v", v)
	}

	// Only the editor (app) or ctl may write.
	if r := h.toolAs("model", "app_config_write", map[string]any{"workspace": ws, "path": path, "edits": edits}); !r.IsError {
		t.Fatal("model client wrote config")
	}
	if r := h.toolAs("app", "app_config_write", map[string]any{"workspace": ws, "path": path, "edits": bad}); !r.IsError {
		t.Fatal("config with errors saved")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("refused save still created the file")
	}
	res = h.toolAs("app", "app_config_write", map[string]any{"workspace": ws, "path": path, "edits": edits})
	if res.IsError {
		t.Fatal(resultText(res))
	}
	st = structured(t, res)
	if st["trusted"] != true {
		t.Fatalf("editor save not trusted: %v", st)
	}
	b, _ := os.ReadFile(path)
	if !config.IsTrusted(path, b) {
		t.Fatal("trust store does not trust the saved content")
	}
	l, err := config.Load(ws)
	if err != nil || l.Config.Gate.MaxAttempts != 5 {
		t.Fatalf("saved config not applied: %v %+v", err, l)
	}
	// The saved file starts from the new-file header, exactly as validated.
	if !strings.HasPrefix(string(b), config.NewFileHeader) {
		t.Fatalf("saved content: %q", b)
	}
	// An existing file is edited only against the hash the editor read.
	if r := h.toolAs("app", "app_config_write", map[string]any{"workspace": ws, "path": path, "edits": edits}); !r.IsError || !strings.Contains(resultText(r), "base_hash is required") {
		t.Fatalf("edit of an existing file without base_hash: %s", resultText(r))
	}
	// Optimistic concurrency.
	stale := structured(t, h.toolAs("app", "app_config_read", map[string]any{"workspace": ws}))["hash"]
	edits2 := []config.Edit{{Op: "set", Path: []string{"gate", "max_attempts"}, Value: json.RawMessage(`4`)}}
	res = h.toolAs("app", "app_config_write", map[string]any{"workspace": ws, "path": path, "base_hash": stale, "edits": edits2})
	if res.IsError {
		t.Fatalf("edit with the current base_hash: %s", resultText(res))
	}
	b, _ = os.ReadFile(path)
	if !config.IsTrusted(path, b) || !strings.Contains(string(b), "max_attempts = 4") {
		t.Fatalf("second save: %q", b)
	}
	stale = structured(t, h.toolAs("app", "app_config_read", map[string]any{"workspace": ws}))["hash"]
	os.WriteFile(path, append(b, []byte("# edited elsewhere\n")...), 0o644)
	r := h.toolAs("app", "app_config_write", map[string]any{"workspace": ws, "path": path, "base_hash": stale, "edits": edits})
	if !r.IsError || !strings.Contains(resultText(r), "changed on disk") {
		t.Fatalf("stale base hash accepted: %s", resultText(r))
	}

	uri := "file://" + filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		uri = "file:///" + filepath.ToSlash(path)
	}
	res = h.tool("x_config_view", map[string]any{"workspace": ws, "uri": uri})
	if res.IsError || !strings.Contains(resultText(res), "not trusted") {
		t.Fatalf("x_config_view on the externally edited file: %s", resultText(res))
	}
	if r := h.tool("x_config_view", map[string]any{"workspace": ws, "path": filepath.Join(ws, "pyproject.toml")}); !r.IsError {
		t.Fatal("x_config_view opened a non-agy-x file")
	}
}

func TestLogsPage(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	write := func(path string, from, n int) {
		var b strings.Builder
		for i := from; i < from+n; i++ {
			level := "INFO"
			if i%10 == 0 {
				level = "ERROR"
			}
			fmt.Fprintf(&b, `{"time":"2026-01-01T00:00:%02dZ","level":%q,"msg":"entry %d","n":%d}`+"\n", i%60, level, i, i)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(h.layout.DaemonLog+".1", 0, 300)
	write(h.layout.DaemonLog, 300, 250)
	var got []int
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 50 {
			t.Fatal("log paging does not terminate")
		}
		res := h.toolAs("app", "app_logs_page", map[string]any{"cursor": cursor, "limit": 100})
		if res.IsError {
			t.Fatal(resultText(res))
		}
		data := structured(t, res)
		for _, e := range data["entries"].([]any) {
			attrs := e.(map[string]any)["attrs"].(map[string]any)
			got = append(got, int(attrs["n"].(float64)))
		}
		cursor, _ = data["nextCursor"].(string)
		if cursor == "" {
			break
		}
	}
	if len(got) != 550 {
		t.Fatalf("paged %d entries, want 550", len(got))
	}
	for i, n := range got {
		if n != 549-i {
			t.Fatalf("entry %d is %d, want %d (newest first, no gaps)", i, n, 549-i)
		}
	}
	data := structured(t, h.toolAs("app", "app_logs_page", map[string]any{"level": "error", "limit": 500}))
	if n := len(data["entries"].([]any)); n != 55 {
		t.Fatalf("error filter: %d entries, want 55", n)
	}
}

func TestReadLinesBackwardChunkBoundaries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	var b strings.Builder
	var want []string
	for i := range 3000 {
		l := fmt.Sprintf("line-%d-%s", i, strings.Repeat("x", i%97))
		want = append(want, l)
		b.WriteString(l + "\n")
	}
	os.WriteFile(path, []byte(b.String()), 0o600)
	all := func(string) bool { return true }
	var got []string
	end := int64(-1)
	for {
		lines, start, err := readLinesBackward(path, end, 137, all)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, lines...)
		if start == 0 {
			break
		}
		end = start
	}
	if len(got) != len(want) {
		t.Fatalf("%d lines, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[len(want)-1-i] {
			t.Fatalf("line %d = %q, want %q", i, got[i], want[len(want)-1-i])
		}
	}
}

func TestCtlGCRetention(t *testing.T) {
	h := startDaemon(t, Options{IdleExit: -1})
	db, err := sql.Open("sqlite", "file:"+h.layout.DB+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := time.Now().Add(-400 * 24 * time.Hour).UnixMilli()
	recent := store.Now()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO conversations(id, workspace_root, started_at, last_seen_at) VALUES('idle','/w',?,?),('live','/w',?,?)`, old, old, recent, recent)
	for _, c := range []string{"idle", "live"} {
		exec(`INSERT INTO transcript_steps(conversation_id, step_index, type) VALUES(?,1,'x')`, c)
		exec(`INSERT INTO injections(conversation_id, kind, fingerprint, created_at) VALUES(?,'k','f',?)`, c, recent)
	}
	exec(`INSERT INTO hook_events(event, created_at) VALUES('PreToolUse',?),('PreToolUse',?)`, old, recent)
	exec(`INSERT INTO policy_audit(tool_name, decision, created_at) VALUES('x','allow',?),('x','allow',?)`, old, recent)
	exec(`INSERT INTO escalations(conversation_id, command_hash, command, kind, state, created_at, updated_at) VALUES('c','h','cmd','k','consumed',?,?),('c','h2','cmd','k','requested',?,?)`, old, old, old, old)
	for i := range gateKeepPerConv + 5 {
		exec(`INSERT INTO gate_runs(conversation_id, attempt, status, created_at) VALUES('live',?,'pass',?)`, i, recent)
	}

	var rep struct {
		Rows   map[string]int64 `json:"rows"`
		Errors []string         `json:"errors"`
	}
	if err := h.call(protocol.MethodCtlGC, map[string]string{}, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("gc errors: %v", rep.Errors)
	}
	want := map[string]int64{"hook_events": 1, "policy_audit": 1, "escalations": 1, "transcript_steps": 1, "injections": 1, "gate_runs": 5}
	for k, v := range want {
		if rep.Rows[k] != v {
			t.Errorf("%s: removed %d, want %d (report %v)", k, rep.Rows[k], v, rep.Rows)
		}
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM transcript_steps WHERE conversation_id='live'`).Scan(&n)
	if n != 1 {
		t.Fatal("live conversation's transcript removed")
	}
	db.QueryRow(`SELECT COUNT(*) FROM escalations WHERE state='requested'`).Scan(&n)
	if n != 1 {
		t.Fatal("pending escalation removed")
	}
}

func TestDiffHeaderPath(t *testing.T) {
	for head, want := range map[string]string{
		"a/x.go b/x.go": "x.go",
		"a/dir/with space.txt b/dir/with space.txt": "dir/with space.txt",
		"a/a b/c b/a b/c":             "a b/c",
		`"a/tab\there" "b/tab\there"`: "tab\there",
	} {
		if got, ok := diffHeaderPath(head); !ok || got != want {
			t.Errorf("diffHeaderPath(%q) = %q, %v; want %q", head, got, ok, want)
		}
	}
	for _, bad := range []string{"", "a/x b/y", "x.go x.go", `"unterminated`} {
		if got, ok := diffHeaderPath(bad); ok {
			t.Errorf("diffHeaderPath(%q) = %q, want failure", bad, got)
		}
	}
}

// A type change is one stat entry but two patch sections; anchors must not
// shift onto the next file.
func TestAddAnchorsTypeChange(t *testing.T) {
	files := []reviewFile{{Path: "link", Status: "T"}, {Path: "next.go", Status: "M"}, {Path: "new.txt", Status: "U"}}
	patch := "diff --git a/link b/link\ndeleted file mode 100644\n--- a/link\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-a\n-b\n-c\n" +
		"diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+target\n" +
		"diff --git a/next.go b/next.go\n--- a/next.go\n+++ b/next.go\n@@ -10,2 +10,4 @@\n x\n+y\n+z\n x\n"
	addAnchors(files, patch)
	if got := strings.Join(files[0].Anchors, ","); got != "link:1 (deleted),link:1-1" {
		t.Errorf("type change anchors = %q", got)
	}
	if got := strings.Join(files[1].Anchors, ","); got != "next.go:10-13" {
		t.Errorf("next file anchors = %q", got)
	}
	if len(files[2].Anchors) != 0 {
		t.Errorf("untracked file got patch anchors: %v", files[2].Anchors)
	}
}

// readSameRegular refuses a path that no longer names the file Lstat saw,
// and a file that grew past the limit.
func TestReadSameRegular(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(a, []byte("aaaa"), 0o644)
	os.WriteFile(b, []byte("bbbb"), 0o644)
	fa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readSameRegular(a, fa, 16); err != nil || string(got) != "aaaa" {
		t.Fatalf("read: %q %v", got, err)
	}
	// The path now names another file (as after a swap).
	if err := os.Rename(b, a); err != nil {
		t.Fatal(err)
	}
	if got, err := readSameRegular(a, fa, 16); err == nil {
		t.Fatalf("read a swapped file: %q", got)
	}
	fa, _ = os.Lstat(a)
	if _, err := readSameRegular(a, fa, 2); err == nil {
		t.Fatal("read past the limit")
	}
}

// Only turn writes that changed their path count: a write the user
// rejected leaves the file as it was and is not gated.
func TestTurnWritesKeepOnlyChangedPaths(t *testing.T) {
	root := t.TempDir()
	edited, rejected, created, never := filepath.Join(root, "edited.txt"), filepath.Join(root, "rejected.txt"), filepath.Join(root, "sub", "created.txt"), filepath.Join(root, "never.txt")
	os.WriteFile(edited, []byte("before\n"), 0o644)
	os.WriteFile(rejected, []byte("untouched\n"), 0o644)
	var p phase3
	p.noteTurnWrites("c", []string{edited, rejected, created, never, filepath.Join(filepath.Dir(root), "outside.txt")})
	os.WriteFile(edited, []byte("after, longer\n"), 0o644)
	os.MkdirAll(filepath.Dir(created), 0o755)
	os.WriteFile(created, []byte("new\n"), 0o644)
	// A second write to edited.txt keeps the first stamp.
	p.noteTurnWrites("c", []string{edited})
	got := p.turnWrites("c", root)
	sort.Strings(got)
	if want := []string{"edited.txt", "sub/created.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("turnWrites = %v, want %v", got, want)
	}
	p.resetTurnWrites("c")
	if got := p.turnWrites("c", root); len(got) != 0 {
		t.Fatalf("after reset: %v", got)
	}
}
