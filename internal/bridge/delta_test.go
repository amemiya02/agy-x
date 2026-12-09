package bridge

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeltaEnteringSubdirectory(t *testing.T) {
	tr := newTree(t)
	tr.write("AGENTS.md", "native\n")
	tr.write("CLAUDE.md", "ROOT rules\n")
	tr.write("svc/CLAUDE.md", "SVC rules\n")
	tr.write("svc/AGENTS.md", "SVC native\n")
	tr.write("svc/.claude/skills/ship/SKILL.md", "---\nname: ship\ndescription: ship it\n---\n")
	tr.write("svc/api/CLAUDE.local.md", "API local\n")

	root := tr.discover(allSources(), "")
	svc := tr.discover(allSources(), "svc")
	d := Delta(root, svc)
	if len(d.Sources) != 2 {
		t.Fatalf("delta sources = %+v", d.Sources)
	}
	if d.Sources[0].Kind != KindClaude || d.Sources[1].Kind != KindClaudeSkill {
		t.Errorf("delta kinds = %s, %s", d.Sources[0].Kind, d.Sources[1].Kind)
	}
	wantContains(t, d.Text, "# Additional repository instructions (bridged by agy-x)", "SVC rules", "- ship: ship it (svc/.claude/skills/ship/SKILL.md)")
	wantNotContains(t, d.Text, "ROOT rules", "SVC native")
	if d.Hash == "" || d.Hash == svc.Hash {
		t.Errorf("delta hash = %q", d.Hash)
	}
	md := d.Step().SystemMessage.Metadata["user_markdown"].(string)
	wantContains(t, md, "2 more instruction files now apply", "`svc/CLAUDE.md` · claude · injected")

	// Deeper still: only the new file.
	api := tr.discover(allSources(), "svc/api")
	d2 := Delta(svc, api)
	if len(d2.Sources) != 1 || !strings.HasSuffix(filepath.ToSlash(d2.Sources[0].Path), "svc/api/CLAUDE.local.md") {
		t.Fatalf("second delta = %+v", d2.Sources)
	}
	if !strings.Contains(d2.Step().SystemMessage.Metadata["user_markdown"].(string), "1 more instruction file now applies") {
		t.Error("singular delta heading")
	}

	// Nothing new: empty delta, nil step; deterministic hash otherwise.
	if e := Delta(api, api); len(e.Sources) != 0 || e.Text != "" || e.Hash != "" || e.Step() != nil {
		t.Errorf("self delta = %+v", e)
	}
	if again := Delta(root, tr.discover(allSources(), "svc")); again.Hash != d.Hash || again.Text != d.Text {
		t.Error("delta is not deterministic")
	}
	// Moving back up adds nothing.
	if up := Delta(api, root); len(up.Sources) != 0 {
		t.Errorf("moving up produced %d sources", len(up.Sources))
	}
	// From an empty prev everything applicable is new.
	if full := Delta(Bundle{}, svc); len(full.Sources) != 3 {
		t.Errorf("delta from empty = %d sources", len(full.Sources))
	}
}

func TestDeltaChangedContentAndConditionalRule(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", "v1\n")
	tr.write(".claude/rules/api.md", "---\npaths: src/api/**\n---\nAPI rule\n")
	prev := tr.discover(allSources(), "")

	tr.write("CLAUDE.md", "v2\n")
	cur := tr.discover(allSources(), "")
	d := Delta(prev, cur)
	if len(d.Sources) != 1 || !strings.Contains(d.Text, "v2") {
		t.Fatalf("changed file not re-delivered: %+v\n%s", d.Sources, d.Text)
	}

	withFile := tr.discover(allSources(), "", "src/api/handler.go")
	d = Delta(cur, withFile)
	if len(d.Sources) != 1 || d.Sources[0].Kind != KindClaudeRule || !strings.Contains(d.Text, "API rule") {
		t.Fatalf("newly matching rule not delivered: %+v", d.Sources)
	}
	wantContains(t, d.Text, `applies-to="src/api/**"`)
}

func TestDeltaBudget(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", lines("ROOT", 200))
	tr.write("sub/CLAUDE.md", lines("SUB", 200))
	cfg := allSources()
	cfg.MaxBytes = 3000
	prev := tr.discover(cfg, "")
	cur := tr.discover(cfg, "sub")
	// In cur the root file is over budget; it was already delivered in prev.
	d := Delta(prev, cur)
	if len(d.Sources) != 1 || d.Sources[0].Scope != "sub" {
		t.Fatalf("delta = %+v", d.Sources)
	}
	if len(d.Text) > 3000 {
		t.Errorf("delta text %d bytes over budget", len(d.Text))
	}
	wantContains(t, d.Text, "SUB line 000", "truncated by agy-x")
	// A source that was over budget in prev counts as delivered (the note named it).
	if again := Delta(cur, cur); len(again.Sources) != 0 {
		t.Error("budget-omitted source re-delivered")
	}
}

func TestDeltaWithoutRenderData(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", "root\n")
	tr.write("sub/CLAUDE.md", "SUB secret content\n")
	prev := tr.discover(allSources(), "")
	cur := tr.discover(allSources(), "sub")

	roundTrip := func(b Bundle) Bundle {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		var out Bundle
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// prev from storage: only Sources are needed.
	d := Delta(roundTrip(prev), cur)
	if len(d.Sources) != 1 || !strings.Contains(d.Text, "SUB secret content") {
		t.Fatalf("delta with stored prev = %+v", d.Sources)
	}
	// cur without render data: the model is pointed at the file.
	d = Delta(prev, roundTrip(cur))
	if len(d.Sources) != 1 {
		t.Fatalf("delta sources = %+v", d.Sources)
	}
	wantContains(t, d.Text, "this instruction file now applies; read ", filepath.ToSlash(filepath.Join(tr.ws, "sub", "CLAUDE.md")))
	if st := d.Step(); st == nil {
		t.Error("no step for a pointer delta")
	}
	// A stored bundle still renders a step.
	if st := roundTrip(cur).Step(); st == nil || !strings.Contains(st.SystemMessage.Metadata["user_markdown"].(string), "sub/CLAUDE.md") {
		t.Error("stored bundle step lost its source list")
	}
}
