package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

const sample = `# top comment
version = 1
profile = "dev" # trailing comment

[sandbox]
# roots comment
writable_roots = [
  "/a", # first
  "/b",
]
command_timeout = "0s"

# rule about docker
[[rules]]
id = "no-docker" # keep me
decision = "deny"
tools = ["command"]
commands = ["docker run"]

[[rules]]
id = "ask-curl"
decision = "ask"
tools = ["command"]
commands = ["curl"]

[profiles.dev]
network = false
`

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := toml.Unmarshal(b, &m); err != nil {
		t.Fatalf("invalid toml: %v\n%s", err, b)
	}
	return m
}

func TestSetValuePreservesComments(t *testing.T) {
	out, err := SetValue([]byte(sample), []string{"profile"}, "strict")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `profile = "strict" # trailing comment`) || !strings.Contains(s, "# top comment") {
		t.Fatalf("comment lost:\n%s", s)
	}
	out, err = SetValue(out, []string{"sandbox", "writable_roots"}, []string{"/x"})
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	roots := m["sandbox"].(map[string]any)["writable_roots"].([]any)
	if len(roots) != 1 || roots[0] != "/x" {
		t.Fatalf("multi-line array replace: %v\n%s", roots, out)
	}
	if !strings.Contains(string(out), "# roots comment") || !strings.Contains(string(out), `command_timeout = "0s"`) {
		t.Fatalf("neighbors damaged:\n%s", out)
	}
}

func TestSetValueInsertsKeysAndTables(t *testing.T) {
	out, err := SetValue([]byte(sample), []string{"profiles", "dev", "approval"}, "untrusted")
	if err != nil {
		t.Fatal(err)
	}
	out, err = SetValue(out, []string{"memory", "top_k"}, int64(9))
	if err != nil {
		t.Fatal(err)
	}
	out, err = SetValue(out, []string{"profiles", "strict", "network"}, true)
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	if m["profiles"].(map[string]any)["dev"].(map[string]any)["approval"] != "untrusted" {
		t.Fatalf("insert into existing table:\n%s", out)
	}
	if m["memory"].(map[string]any)["top_k"].(int64) != 9 {
		t.Fatal("new table")
	}
	if m["profiles"].(map[string]any)["strict"].(map[string]any)["network"] != true {
		t.Fatal("new nested table")
	}
}

func TestArrayTableEdits(t *testing.T) {
	out, err := SetInArrayTable([]byte(sample), []string{"rules"}, "id", "ask-curl", "decision", "force_ask")
	if err != nil {
		t.Fatal(err)
	}
	out, err = AppendArrayTable(out, []string{"rules"}, []KV{{"id", "new"}, {"decision", "deny"}, {"tools", []string{"write"}}, {"paths", []string{"**/*.lock"}}})
	if err != nil {
		t.Fatal(err)
	}
	out, err = DeleteArrayTable(out, []string{"rules"}, "id", "no-docker")
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	rules := m["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("rules: %v\n%s", rules, out)
	}
	if rules[0].(map[string]any)["decision"] != "force_ask" || rules[1].(map[string]any)["id"] != "new" {
		t.Fatalf("rule edits wrong: %v", rules)
	}
	if strings.Contains(string(out), "# rule about docker") {
		t.Fatalf("attached comment not removed:\n%s", out)
	}
	if m["profiles"] == nil {
		t.Fatal("trailing table lost")
	}
}

func TestApplyEditsAndWriteFile(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "agy-x.toml")
	os.WriteFile(p, []byte(sample), 0o600)
	// Windows keeps only the read-only bit: a writable file reads as 0o666.
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	st, err := ReadFileState(p)
	if err != nil {
		t.Fatal(err)
	}
	val, _ := json.Marshal(true)
	edits := []Edit{
		{Op: "set", Path: []string{"profiles", "dev", "network"}, Value: val},
		{Op: "rule.upsert", Rule: &Rule{ID: "ask-curl", Decision: "deny", Tools: []string{"command"}, Commands: []string{"curl", "wget"}}},
		{Op: "rule.upsert", Rule: &Rule{ID: "brand-new", Decision: "ask", Tools: []string{"read"}, Paths: []string{"**/*.sqlite"}}},
		{Op: "rule.delete", ID: "no-docker"},
		{Op: "check.upsert", Check: &GateCheck{Name: "lint", Match: []string{"**/*.go"}, Command: "golangci-lint run"}},
	}
	st2, err := WriteEdits(p, st.Hash, edits)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.Config.Profiles["dev"].Network {
		t.Fatal("set not applied")
	}
	ids := map[string]string{}
	for _, r := range st2.Config.Rules {
		ids[r.ID] = r.Decision
	}
	if ids["ask-curl"] != "deny" || ids["brand-new"] != "ask" || ids["no-docker"] != "" {
		t.Fatalf("rules: %v", ids)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("mode not preserved: %v, was %v", fi.Mode().Perm(), before.Mode().Perm())
	}
	if !strings.Contains(st2.Content, "# top comment") {
		t.Fatal("comments lost on write")
	}
	if _, err := WriteEdits(p, st.Hash, edits[:1]); err != ErrConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
	bad := []Edit{{Op: "set", Path: []string{"x"}, Value: json.RawMessage(`{"a":1}`)}}
	if _, err := WriteEdits(p, "", bad); err == nil {
		t.Fatal("objects must be rejected")
	}
}

func TestEditsOnMissingFileCreateIt(t *testing.T) {
	isolate(t)
	p := filepath.Join(t.TempDir(), "agy-x.toml")
	val, _ := json.Marshal("strict")
	st, err := WriteEdits(p, "", []Edit{{Op: "set", Path: []string{"profile"}, Value: val}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Config.Profile != "strict" || !st.Exists {
		t.Fatalf("%+v", st)
	}
}
