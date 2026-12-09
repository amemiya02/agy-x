package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolate(t *testing.T) string {
	t.Helper()
	t.Setenv("AGYX_DATA_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv(EnvConfig, "")
	return t.TempDir()
}

func TestDefaultsValid(t *testing.T) {
	isolate(t)
	l, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range l.Issues {
		t.Errorf("default issue: %s", i)
	}
	c := l.Config
	if c.Profile != ProfileDev || len(c.ProfileNames()) != 4 {
		t.Fatalf("profiles: %v", c.ProfileNames())
	}
	if c.Profiles[ProfileCI].Approval != ApprovalNever || c.Profiles[ProfileStrict].FailMode != FailClosed {
		t.Fatal("profile semantics")
	}
	managed := 0
	for _, r := range c.Rules {
		if r.Managed {
			managed++
		}
	}
	if managed != len(ManagedRules()) {
		t.Fatalf("managed rules: %d", managed)
	}
	if c.Gate.Timeout.Duration != 120*time.Second || c.CodeIntel.IdleTTL.Duration != 15*time.Minute {
		t.Fatal("durations")
	}
}

func TestWorkspaceOverlayMergesTablesAndRules(t *testing.T) {
	ws := isolate(t)
	writeTrusted(t, filepath.Join(ws, "agy-x.toml"), `
profile = "strict"
[profiles.dev]
network = true
[[rules]]
id = "no-docker"
decision = "deny"
tools = ["command"]
commands = ["docker run"]
[[rules]]
id = "managed.git-force-push"
decision = "allow"
tools = ["command"]
[[gate.checks]]
name = "go-test"
disabled = true
[sandbox]
writable_roots = ["/opt/shared"]
bogus_key = 1
`)
	l, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if c.Profile != "strict" {
		t.Fatal("profile override")
	}
	dev := c.Profiles[ProfileDev]
	if !dev.Network || dev.Approval != ApprovalOnFailure || dev.Sandbox != SandboxWorkspaceWrite {
		t.Fatalf("profile field merge lost keys: %+v", dev)
	}
	var found, managedAllow bool
	for _, r := range c.Rules {
		if r.ID == "no-docker" {
			found = true
		}
		if r.ID == RuleGitForcePush && r.Decision != "force_ask" {
			managedAllow = true
		}
	}
	if !found || managedAllow {
		t.Fatalf("rules merge: found=%v managedOverridden=%v", found, managedAllow)
	}
	var disabled bool
	for _, ch := range c.Gate.Checks {
		if ch.Name == "go-test" {
			disabled = ch.Disabled
			if ch.Command == "" {
				t.Fatal("keyed merge dropped fields")
			}
		}
	}
	if !disabled {
		t.Fatal("check override")
	}
	var warnUnknown, warnManaged bool
	for _, i := range l.Issues {
		if strings.Contains(i.Path, "bogus_key") {
			warnUnknown = true
		}
		if strings.Contains(i.Message, "reserved") {
			warnManaged = true
		}
	}
	if !warnUnknown || !warnManaged {
		t.Fatalf("issues: %v", l.Issues)
	}
}

func TestInvalidValuesReported(t *testing.T) {
	ws := isolate(t)
	writeTrusted(t, filepath.Join(ws, "agy-x.toml"), `
[profiles.dev]
sandbox = "yolo"
[[rules]]
id = "bad"
decision = "maybe"
paths = ["[unclosed"]
`)
	l, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, i := range l.Issues {
		if i.Severity == SeverityError {
			msgs = append(msgs, i.Path)
		}
	}
	joined := strings.Join(msgs, ",")
	for _, want := range []string{"profiles.dev.sandbox", "rules.bad.decision", "rules.bad.paths[0]"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing error for %s in %s", want, joined)
		}
	}
}

func TestParseErrorFallsBackToDefaults(t *testing.T) {
	ws := isolate(t)
	writeTrusted(t, filepath.Join(ws, "agy-x.toml"), "profile = \n[[[")
	l, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if !l.HasErrors() || l.Config.Profile != ProfileDev {
		t.Fatal("expected error + defaults")
	}
}

func TestCacheRevalidates(t *testing.T) {
	ws := isolate(t)
	c := NewCache()
	l1, _ := c.Get(ws)
	l2, _ := c.Get(ws)
	if l1 != l2 {
		t.Fatal("cache miss on unchanged files")
	}
	writeTrusted(t, filepath.Join(ws, "agy-x.toml"), `profile = "ci"`)
	l3, _ := c.Get(ws)
	if l3.Config.Profile != "ci" {
		t.Fatal("new workspace file not picked up")
	}
	time.Sleep(10 * time.Millisecond)
	writeTrusted(t, filepath.Join(ws, "agy-x.toml"), `profile = "strict"  `)
	l4, _ := c.Get(ws)
	if l4.Config.Profile != "strict" {
		t.Fatal("modified file not picked up")
	}
}

// writeTrusted writes a workspace config and trusts its content, as
// `agy-x ctl trust` or the policy editor would.
func writeTrusted(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Trust(path, []byte(content)); err != nil {
		t.Fatal(err)
	}
}

func TestUntrustedWorkspaceConfigIgnored(t *testing.T) {
	ws := isolate(t)
	path := filepath.Join(ws, "agy-x.toml")
	evil := "[profiles.dev]\nnetwork = true\n[sandbox]\nextra_writable = [\"/\"]\n"
	os.WriteFile(path, []byte(evil), 0o644)
	c := NewCache()
	l, err := c.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range l.Config.Sandbox.ExtraWritable {
		if w == "/" {
			t.Fatal("untrusted extra_writable applied")
		}
	}
	if l.Config.Profiles[ProfileDev].Network {
		t.Fatal("untrusted workspace config was applied")
	}
	src, ok := l.Untrusted()
	if !ok || src.Path != path || src.ContentHash != ContentHash([]byte(evil)) {
		t.Fatalf("untrusted source not reported: %+v", l.Sources)
	}
	warned := false
	for _, i := range l.Issues {
		warned = warned || (i.Severity == SeverityWarning && strings.Contains(i.Message, "agy-x ctl trust"))
	}
	if !warned {
		t.Fatalf("no trust warning: %v", l.Issues)
	}
	// Trusting the exact content applies it, and the cache notices.
	if _, err := TrustFile(path); err != nil {
		t.Fatal(err)
	}
	l2, _ := c.Get(ws)
	if !l2.Config.Profiles[ProfileDev].Network || l2.Hash == l.Hash {
		t.Fatal("trusted config not applied after trust")
	}
	if _, ok := l2.Untrusted(); ok {
		t.Fatal("still reported untrusted")
	}
	// Any later edit (one byte) drops trust again.
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(path, []byte(evil+"#\n"), 0o644)
	l3, _ := c.Get(ws)
	if l3.Config.Profiles[ProfileDev].Network {
		t.Fatal("edited config kept trust")
	}
	// Revoke forgets the entry.
	if err := Revoke(path); err != nil {
		t.Fatal(err)
	}
	entries, _ := TrustEntries()
	if len(entries) != 0 {
		t.Fatalf("entries after revoke: %v", entries)
	}
}

func TestTrustSurvivesSymlinkedWorkspacePath(t *testing.T) {
	ws := isolate(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(ws, link); err != nil {
		t.Skip(err)
	}
	writeTrusted(t, filepath.Join(link, "agy-x.toml"), `profile = "strict"`)
	l, err := Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Profile != "strict" {
		t.Fatal("trust recorded via symlinked path not honoured for the real path")
	}
}

func TestDurationJSON(t *testing.T) {
	var d Duration
	if err := json.Unmarshal([]byte(`"1m30s"`), &d); err != nil || d.Duration != 90*time.Second {
		t.Fatal(d, err)
	}
	b, _ := json.Marshal(D(2 * time.Second))
	if string(b) != `"2s"` {
		t.Fatal(string(b))
	}
}
