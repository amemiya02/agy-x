package bridge

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestImportsRelativeHomeAndNested(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", strings.Join([]string{
		"Project rules. See @docs/style.md for style.",
		"- @~/.claude/personal.md",
		"Mention @alice and the @types/node package; mail me@example.com.",
		"`@docs/ignored-in-span.md`",
		"```",
		"@docs/ignored-in-fence.md",
		"```",
		"Trailing punctuation: @docs/punct.md.",
	}, "\n"))
	tr.write("docs/style.md", "STYLE: tabs. Also @naming.md\n")
	tr.write("docs/naming.md", "NAMING: camelCase.\n")
	tr.write("docs/punct.md", "PUNCT imported.\n")
	tr.write("docs/ignored-in-span.md", "SPAN must not be imported\n")
	tr.write("docs/ignored-in-fence.md", "FENCE must not be imported\n")
	tr.write(filepath.Join(tr.home, ".claude", "personal.md"), "PERSONAL: be brief.\n")

	b := tr.discover(allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	wantContains(t, body,
		"See @docs/style.md for style.",
		`<imported source="docs/style.md" imported-by="CLAUDE.md">`+"\nSTYLE: tabs.",
		`<imported source="docs/naming.md" imported-by="docs/style.md">`+"\nNAMING: camelCase.",
		`<imported source="~/.claude/personal.md" imported-by="CLAUDE.md">`+"\nPERSONAL: be brief.",
		`<imported source="docs/punct.md" imported-by="CLAUDE.md">`,
		"Mention @alice and the @types/node package")
	wantNotContains(t, body, "SPAN must not", "FENCE must not")
	// Nested imports follow their parent (depth-first).
	if strings.Index(body, "NAMING") < strings.Index(body, "STYLE") || strings.Index(body, "NAMING") > strings.Index(body, "PERSONAL") {
		t.Errorf("imports not in depth-first order:\n%s", body)
	}
	s := source(t, b, "CLAUDE.md")
	if s.Bytes != len(strings.TrimPrefix(body, `<repo-instructions source="CLAUDE.md" kind="claude" applies-to="the whole workspace">`+"\n")) {
		t.Errorf("Bytes = %d does not match the block body", s.Bytes)
	}

	// Editing an imported file changes the importing source's hash.
	tr.write("docs/naming.md", "NAMING: snake_case.\n")
	if b2 := tr.discover(allSources(), ""); source(t, b2, "CLAUDE.md").Hash == s.Hash {
		t.Error("hash unchanged after editing a nested import")
	}
}

func TestImportCycles(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", "root @a.md and @CLAUDE.md\n")
	tr.write("a.md", "A imports @b.md\n")
	tr.write("b.md", "B imports @a.md and @CLAUDE.md\n")
	b := tr.discover(allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	wantContains(t, body,
		"[agy-x: @CLAUDE.md not imported: import cycle (CLAUDE.md → CLAUDE.md)]",
		"[agy-x: @a.md not imported: import cycle (a.md → b.md → a.md)]",
		"[agy-x: @CLAUDE.md not imported: import cycle (CLAUDE.md → a.md → b.md → CLAUDE.md)]")
	if strings.Count(body, `<imported source="a.md"`) != 1 || strings.Count(body, `<imported source="b.md"`) != 1 {
		t.Errorf("cycle members imported more than once:\n%s", body)
	}
}

func TestImportRepeatAndPrimaryPointer(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", "one @shared.md two @shared.md and @CLAUDE.local.md\n")
	tr.write("shared.md", "SHARED once\n")
	tr.write("CLAUDE.local.md", "LOCAL as its own block\n")
	b := tr.discover(allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	if strings.Count(b.Text, "SHARED once") != 1 {
		t.Errorf("repeated import inlined twice:\n%s", b.Text)
	}
	wantContains(t, body, "[agy-x: @shared.md is already imported above]",
		"[agy-x: @CLAUDE.local.md is CLAUDE.local.md, included as its own block]")
	if strings.Count(b.Text, "LOCAL as its own block") != 1 {
		t.Error("primary source inlined as an import as well")
	}
}

func TestImportDepthLimit(t *testing.T) {
	tr := newTree(t)
	tr.write("CLAUDE.md", "start @d1.md\n")
	for i := 1; i <= MaxImportDepth+2; i++ {
		tr.write(fmt.Sprintf("d%d.md", i), fmt.Sprintf("LEVEL-%d @d%d.md\n", i, i+1))
	}
	b := tr.discover(allSources(), "")
	for i := 1; i <= MaxImportDepth; i++ {
		wantContains(t, b.Text, fmt.Sprintf("LEVEL-%d ", i))
	}
	wantNotContains(t, b.Text, fmt.Sprintf("LEVEL-%d ", MaxImportDepth+1))
	wantContains(t, b.Text, fmt.Sprintf("[agy-x: @d%d.md not imported: import depth limit (5) reached]", MaxImportDepth+1))
}

// repoScopeNote is the refusal for home paths outside what repository
// instructions may import, in the test tree.
const repoScopeNote = "repository instructions may import only files in the workspace, files directly in ~/.claude or ~/.codex, and files below ~/.claude/rules"

func TestImportEscapes(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.outside, "secret.md"), "OUTSIDE secret\n")
	tr.write(filepath.Join(tr.home, "sibling.md"), "SIBLING in home\n")
	tr.write(filepath.Join(tr.home, "notes", "conventions.md"), "HOME-CONVENTIONS\n")
	tr.write(filepath.Join(tr.home, "notes", "script.sh"), "HOME-SCRIPT\n")
	tr.write(filepath.Join(tr.home, ".ssh", "config.md"), "SSH-CONFIG\n")
	tr.write(filepath.Join(tr.home, ".private", "x.md"), "HIDDEN-HOME\n")
	tr.write(filepath.Join(tr.data, "state.md"), "DATA-DIR\n")
	tr.write(".env", "TOKEN=ENV-SECRET\n")
	tr.write(filepath.Join(tr.home, ".bash_history"), "export TOKEN=HISTORY-SECRET\n")
	tr.write("deploy.pem", "PEM-FILE\n")
	tr.write(".git/notes.md", "GIT-INTERNAL\n")
	tr.write(".agy-x/state.md", "AGYX-STATE\n")
	tr.write("docs/key.md", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ KEYMATERIAL\n-----END OPENSSH PRIVATE KEY-----\n")
	tr.write("docs/keydoc.md", "Never commit files that start with -----BEGIN RSA PRIVATE KEY----- KEYDOC-OK\n")
	tr.write("docs/ok.md", "INSIDE-OK\n")
	rel := func(target string) string {
		r, err := filepath.Rel(tr.ws, target)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(r)
	}
	outsideAbs := "@" + filepath.ToSlash(filepath.Join(tr.outside, "secret.md"))
	outsideRel := "@" + rel(filepath.Join(tr.outside, "secret.md"))

	// Repository file: workspace files under the common policy; home files
	// beyond the agent instruction files are refused.
	tr.write("CLAUDE.md", strings.Join([]string{
		"Rules.",
		outsideRel,
		"@../sibling.md",
		"@docs/../../sibling.md",
		"@~/sibling.md",
		"@~/notes/conventions.md",
		outsideAbs,
		"@" + filepath.ToSlash(filepath.Join(tr.data, "state.md")),
		"@.env",
		"@deploy.pem",
		"@.git/notes.md",
		"@.agy-x/state.md",
		"@docs/key.md",
		"@docs/keydoc.md",
		"@docs/ok.md",
	}, "\n"))
	b := tr.discover(allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	wantContains(t, body, "INSIDE-OK", "KEYDOC-OK",
		"@../sibling.md not imported: "+repoScopeNote,
		"@docs/../../sibling.md not imported: "+repoScopeNote,
		"@~/sibling.md not imported: "+repoScopeNote,
		"@~/notes/conventions.md not imported: "+repoScopeNote,
		"state.md not imported: inside the agy-x data directory",
		"@.env not imported: credential-like file",
		"@deploy.pem not imported: credential-like file",
		"@.git/notes.md not imported: inside a .git or .agy-x directory",
		"@.agy-x/state.md not imported: inside a .git or .agy-x directory",
		"@docs/key.md not imported: contains a private key")
	// Paths outside every allowed root are not imports at all: they stay as
	// plain text, with no note (and are never looked up on disk).
	wantNotContains(t, body, "secret.md not imported", "outside the workspace and the user's home")
	wantContains(t, body, outsideRel, outsideAbs)

	// The user's own global file keeps the home policy.
	tr.write(filepath.Join(tr.home, ".claude", "CLAUDE.md"), strings.Join([]string{
		"Global.",
		"@~/sibling.md",
		"@~/notes/conventions.md",
		"@../notes/conventions.md",
		"@~/notes/script.sh",
		"@~/.ssh/config.md",
		"@~/.private/x.md",
		"@~/.bash_history",
		outsideAbs,
	}, "\n"))
	b = tr.discover(allSources(), "")
	global := block(t, b.Text, "~/.claude/CLAUDE.md")
	wantContains(t, global, "SIBLING in home", "HOME-CONVENTIONS",
		"@../notes/conventions.md not imported: the relative path leaves ~/.claude",
		"@~/notes/script.sh not imported: not a Markdown or text file (home directory)",
		"@~/.ssh/config.md not imported: inside a credential directory",
		"@~/.private/x.md not imported: hidden path in the home directory",
		"@~/.bash_history not imported: credential-like file",
		outsideAbs)
	wantNotContains(t, global, "secret.md not imported")
	if strings.Count(global, "HOME-CONVENTIONS") != 1 {
		t.Error("~/notes/conventions.md not imported exactly once")
	}
	wantNotContains(t, b.Text, "OUTSIDE secret", "HOME-SCRIPT", "SSH-CONFIG", "HIDDEN-HOME", "DATA-DIR",
		"ENV-SECRET", "HISTORY-SECRET", "PEM-FILE", "GIT-INTERNAL", "AGYX-STATE", "KEYMATERIAL")
}

// discoverProbed runs a discovery and records every import lookup.
func discoverProbed(t *testing.T, tr *tree, cfg config.BridgeConfig, cwd string) (Bundle, []string) {
	t.Helper()
	set, err := parseSources(cfg.Sources)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDiscovery(cfg, set, tr.ws, filepath.Join(tr.ws, filepath.FromSlash(cwd)), nil, tr.env())
	if err != nil {
		t.Fatal(err)
	}
	var probed []string
	d.probe = func(p string) (os.FileInfo, error) {
		probed = append(probed, p)
		return os.Lstat(p)
	}
	d.collect()
	d.prepare()
	return d.bundle(), probed
}

func TestRepoImportTrust(t *testing.T) {
	tr := newTree(t)
	h := func(p string) string { return filepath.Join(tr.home, filepath.FromSlash(p)) }
	tr.write(h("Documents/notes.md"), "PRIVATE-NOTES\n")
	tr.write(h(".claude/my-project.md"), "CLAUDE-DEPTH1\n@~/Documents/notes.md\n@rules/team/style.md\n@~/.codex/notes.md\n")
	tr.write(h(".claude/rules/team/style.md"), "CLAUDE-RULES\n")
	tr.write(h(".codex/notes.md"), "CODEX-DEPTH1\n@../Documents/notes.md\n")
	tr.write(h(".claude/projects/-repo/memory/MEMORY.md"), "OTHER-PROJECT\n")
	tr.write(h(".claude/sub/deep.md"), "CLAUDE-DEEP\n")
	tr.write(h(".codex/sub/deep.md"), "CODEX-DEEP\n")
	tr.write(h(".gemini/antigravity/brain/c1/task.md"), "BRAIN\n")
	tr.write(h("dotfiles/local.md"), "DOTFILES-LOCAL\n")
	tr.write(h("Documents/skill/SKILL.md"), "---\nname: private\ndescription: PRIVATE-SKILL\n---\n")
	tr.symlink(h("Documents/notes.md"), h(".claude/link.md"))
	tr.symlink(h("dotfiles/local.md"), "CLAUDE.local.md")
	tr.symlink(h("Documents/skill"), ".claude/skills/private")
	tr.symlink(h("Documents"), ".claude/rules/docs")
	tr.write(".claude/rules/r.md", "RULE-FILE\n@~/Documents/notes.md\n")
	// Secrets and state directly in the agent directories: the trust rule
	// admits their location, the home rules still refuse them.
	tr.write(h(".codex/auth.json"), `{"OPENAI_API_KEY":"CODEX-AUTH"}`+"\n")
	tr.write(h(".claude/.credentials.json"), "CLAUDE-CREDS\n")
	tr.write(h(".claude/settings.json"), `{"env":{"TOKEN":"CLAUDE-SETTINGS"}}`+"\n")
	tr.write(h(".claude/history.jsonl"), "CLAUDE-HISTORY\n")
	tr.write("CLAUDE.md", strings.Join([]string{
		"Rules.",
		"@~/.codex/auth.json",
		"@~/.claude/.credentials.json",
		"@~/.claude/settings.json",
		"@~/.claude/history.jsonl",
		"@~/Documents/notes.md",
		"@" + filepath.ToSlash(h("Documents/notes.md")),
		"@~/Documents/missing.md",
		"@../Documents/notes.md",
		"@~/.claude/my-project.md",
		"@~/.claude/projects/-repo/memory/MEMORY.md",
		"@~/.claude/sub/deep.md",
		"@~/.codex/sub/deep.md",
		"@~/.gemini/antigravity/brain/c1/task.md",
		"@~/.claude/link.md",
	}, "\n"))

	b, probed := discoverProbed(t, tr, allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	// Agent instruction files in home are allowed, also further down a chain.
	wantContains(t, body, "CLAUDE-DEPTH1", "CLAUDE-RULES", "CODEX-DEPTH1")
	for _, tok := range []string{
		"@~/Documents/notes.md", "@" + filepath.ToSlash(h("Documents/notes.md")), "@~/Documents/missing.md",
		"@../Documents/notes.md", "@~/.claude/projects/-repo/memory/MEMORY.md", "@~/.claude/sub/deep.md",
		"@~/.codex/sub/deep.md", "@~/.gemini/antigravity/brain/c1/task.md", "@~/.claude/link.md",
	} {
		wantContains(t, body, tok+" not imported: "+repoScopeNote)
	}
	// No laundering: the permitted ~/.claude and ~/.codex files' own imports
	// stay under the repository restriction.
	imp := body[strings.Index(body, `<imported source="~/.claude/my-project.md"`):]
	wantContains(t, imp, "@~/Documents/notes.md not imported: "+repoScopeNote)
	wantContains(t, body[strings.Index(body, `<imported source="~/.codex/notes.md"`):], "@../Documents/notes.md not imported: "+repoScopeNote)
	// Other repository sources are restricted the same way, including
	// symlinked ones.
	wantContains(t, block(t, b.Text, ".claude/rules/r.md"), "RULE-FILE", "@~/Documents/notes.md not imported: "+repoScopeNote)
	wantSkipped(t, b, "CLAUDE.local.md", SkipUnsafe)
	wantSkipped(t, b, ".claude/skills/private/SKILL.md", SkipUnsafe)
	wantSkipped(t, b, ".claude/rules/docs", SkipUnsafe)
	wantNotContains(t, b.Text, "PRIVATE-NOTES", "OTHER-PROJECT", "CLAUDE-DEEP", "CODEX-DEEP", "BRAIN", "DOTFILES-LOCAL", "PRIVATE-SKILL",
		"CODEX-AUTH", "CLAUDE-CREDS", "CLAUDE-SETTINGS", "CLAUDE-HISTORY")
	for _, tok := range []string{"@~/.codex/auth.json", "@~/.claude/.credentials.json", "@~/.claude/settings.json", "@~/.claude/history.jsonl"} {
		wantContains(t, body, tok+" not imported: ")
	}
	// Refused home paths are not even looked up.
	for _, p := range probed {
		if strings.Contains(filepath.ToSlash(p), "/Documents/") || strings.Contains(filepath.ToSlash(p), "/sub/") {
			t.Errorf("looked up %s", p)
		}
	}
}

func TestGlobalImportsKeepHomePolicy(t *testing.T) {
	tr := newTree(t)
	h := func(p string) string { return filepath.Join(tr.home, filepath.FromSlash(p)) }
	tr.write(h("Documents/notes.md"), "PRIVATE-NOTES\n")
	tr.write(h("Documents/codex.md"), "CODEX-HOME\n")
	tr.write(h("Documents/other.md"), "PRIVATE-OTHER\n")
	tr.write(h(".claude/projects/-repo/memory/MEMORY.md"), "OTHER-PROJECT\n")
	tr.write(h(".claude/PROJECTS/-repo/x.md"), "OTHER-PROJECT-CASE\n")
	tr.write(h(".gemini/antigravity/brain/c1/task.md"), "BRAIN\n")
	tr.write(h(".gemini/antigravity/conversations/c1.md"), "CONVERSATION\n")
	tr.write(h(".gemini/GEMINI-NOTES.md"), "GEMINI-TOP\n")
	tr.write("docs/shared.md", "SHARED-REPO\n@~/Documents/other.md\n")
	tr.write(h(".claude/CLAUDE.md"), strings.Join([]string{
		"Global.",
		"@~/Documents/notes.md",
		"@~/.claude/projects/-repo/memory/MEMORY.md",
		"@~/.claude/PROJECTS/-repo/x.md",
		"@~/.gemini/antigravity/brain/c1/task.md",
		"@~/.gemini/antigravity/conversations/c1.md",
		"@~/.gemini/GEMINI-NOTES.md",
		"@" + filepath.ToSlash(filepath.Join(tr.ws, "docs", "shared.md")),
	}, "\n"))
	tr.write(h(".codex/AGENTS.md"), "Codex global.\n@~/Documents/codex.md\n")

	b := tr.discover(allSources(), "")
	global := block(t, b.Text, "~/.claude/CLAUDE.md")
	wantContains(t, global, "PRIVATE-NOTES", "GEMINI-TOP", "SHARED-REPO",
		"@~/.claude/projects/-repo/memory/MEMORY.md not imported: Claude project transcripts and memories",
		"@~/.gemini/antigravity/brain/c1/task.md not imported: Antigravity/Gemini session data",
		"@~/.gemini/antigravity/conversations/c1.md not imported: Antigravity/Gemini session data",
		// A repository file reached from a global one imports under the
		// repository restriction.
		"@~/Documents/other.md not imported: "+repoScopeNote)
	wantContains(t, block(t, b.Text, "~/.codex/AGENTS.md"), "CODEX-HOME")
	wantNotContains(t, b.Text, "OTHER-PROJECT\n", "BRAIN", "CONVERSATION", "PRIVATE-OTHER")
	if foldPaths {
		if _, err := os.Stat(h(".claude/projects/-repo/x.md")); err == nil {
			wantNotContains(t, b.Text, "OTHER-PROJECT-CASE")
		}
	}
}

func TestWorkspaceAtHomeKeepsRestriction(t *testing.T) {
	tr := newTree(t)
	h := func(p string) string { return filepath.Join(tr.home, filepath.FromSlash(p)) }
	tr.write(h("Documents/notes.md"), "PRIVATE-NOTES\n")
	tr.write(h(".claude/my.md"), "CLAUDE-MY\n")
	tr.write(h(".claude/.credentials.json"), "CREDENTIALS\n")
	tr.write(h(".zshrc"), "export TOKEN=ZSHRC\n")
	tr.write(h("CLAUDE.md"), "HOME-LEVEL\n@Documents/notes.md\n@.claude/my.md\n@.claude/.credentials.json\n@.zshrc\n")
	tr.write("CLAUDE.md", "REPO-LEVEL\n@docs/a.md\n@~/Documents/notes.md\n@../Documents/notes.md\n@~/.claude/my.md\n@main.go\n")
	tr.write("docs/a.md", "REPO-DOC\n")
	tr.write("main.go", "package main // GO-SOURCE\n")

	// The user opened ~ itself and works in a repository below it.
	b, err := discover(allSources(), tr.home, tr.ws, nil, tr.env())
	if err != nil {
		t.Fatal(err)
	}
	home := block(t, b.Text, "CLAUDE.md")
	wantContains(t, home, "HOME-LEVEL", "CLAUDE-MY",
		"@Documents/notes.md not imported: "+repoScopeNote,
		"@.zshrc not imported: "+repoScopeNote,
		"@.claude/.credentials.json not imported: hidden path in the home directory")
	repo := block(t, b.Text, "repo/CLAUDE.md")
	wantContains(t, repo, "REPO-LEVEL", "REPO-DOC", "CLAUDE-MY",
		"@~/Documents/notes.md not imported: "+repoScopeNote,
		"@../Documents/notes.md not imported: "+repoScopeNote,
		// Inside ~ the home rules apply, also to the repository below it.
		"@main.go not imported: not a Markdown or text file (home directory)")
	wantNotContains(t, b.Text, "PRIVATE-NOTES", "CREDENTIALS", "ZSHRC", "GO-SOURCE")
}

func TestConfigDirAtHomeIsNotTrusted(t *testing.T) {
	tr := newTree(t)
	h := func(p string) string { return filepath.Join(tr.home, filepath.FromSlash(p)) }
	tr.write(h("notes.md"), "HOME-NOTES\n")
	tr.write(h("rules/x.md"), "HOME-RULES-DIR\n")
	tr.write(h("projects/plan.md"), "MY-PROJECT-PLAN\n")
	tr.write(h(".claude/projects/p/memory/MEMORY.md"), "OTHER-PROJECT\n")
	tr.write("CLAUDE.md", "Rules.\n@~/notes.md\n@~/rules/x.md\n")
	tr.symlink(tr.home, ".claude/rules/home")
	// CLAUDE_CONFIG_DIR=$HOME and CODEX_HOME=$HOME: the global Claude file
	// is ~/CLAUDE.md.
	tr.write(h("CLAUDE.md"), "Global.\n@~/projects/plan.md\n@~/.claude/projects/p/memory/MEMORY.md\n")
	env := tr.env()
	env.claudeHome, env.codexHome = tr.home, tr.home
	b, err := discover(allSources(), tr.ws, tr.ws, nil, env)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, block(t, b.Text, "CLAUDE.md"),
		"@~/notes.md not imported: "+repoScopeNote,
		"@~/rules/x.md not imported: "+repoScopeNote)
	wantSkipped(t, b, ".claude/rules/home", SkipUnsafe)
	global := block(t, b.Text, "~/CLAUDE.md")
	// ~/projects is not Claude data when the config dir is ~; the real
	// ~/.claude/projects still is.
	wantContains(t, global, "MY-PROJECT-PLAN", "@~/.claude/projects/p/memory/MEMORY.md not imported: Claude project transcripts and memories")
	wantNotContains(t, b.Text, "HOME-NOTES", "HOME-RULES-DIR", "OTHER-PROJECT")
}

func TestHostDataAcrossConfigAndLinks(t *testing.T) {
	tr := newTree(t)
	h := func(p string) string { return filepath.Join(tr.home, filepath.FromSlash(p)) }
	tr.write(h(".claude/projects/p/memory/MEMORY.md"), "OTHER-PROJECT\n")
	tr.write(h("cfg/projects/q/memory/MEMORY.md"), "CFG-PROJECT\n")
	tr.write(h("Documents/gemini/antigravity/brain/c1/task.md"), "BRAIN\n")
	tr.write(h("Documents/gemini/GEMINI-TOP.md"), "GEMINI-TOP\n")
	tr.symlink(h("Documents/gemini"), h(".gemini"))
	// CLAUDE_CONFIG_DIR=~/cfg, ~/.gemini a link elsewhere in home.
	tr.write(h("cfg/CLAUDE.md"), strings.Join([]string{
		"Global.",
		"@~/.claude/projects/p/memory/MEMORY.md",
		"@~/cfg/projects/q/memory/MEMORY.md",
		"@~/.gemini/antigravity/brain/c1/task.md",
		"@~/Documents/gemini/antigravity/brain/c1/task.md",
		"@~/.gemini/GEMINI-TOP.md",
	}, "\n"))
	env := tr.env()
	env.claudeHome = h("cfg")
	b, err := discover(allSources(), tr.ws, tr.ws, nil, env)
	if err != nil {
		t.Fatal(err)
	}
	global := block(t, b.Text, "~/cfg/CLAUDE.md")
	wantContains(t, global, "GEMINI-TOP",
		"@~/.claude/projects/p/memory/MEMORY.md not imported: Claude project transcripts and memories",
		"@~/cfg/projects/q/memory/MEMORY.md not imported: Claude project transcripts and memories",
		"@~/.gemini/antigravity/brain/c1/task.md not imported: Antigravity/Gemini session data",
		"@~/Documents/gemini/antigravity/brain/c1/task.md not imported: Antigravity/Gemini session data")
	wantNotContains(t, b.Text, "OTHER-PROJECT", "CFG-PROJECT", "BRAIN")
}

func TestImportOnlyRefusedIsUnsafe(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.home, ".ssh", "config.md"), "SSH\n")
	tr.write("CLAUDE.md", "@~/.ssh/config.md\n")
	b := tr.discover(allSources(), "")
	wantSkipped(t, b, "CLAUDE.md", SkipUnsafe)
	wantNotContains(t, b.Text, "SSH\n")

	// A token naming a path outside every allowed root is plain text, so the
	// file is an ordinary (tiny) instruction file.
	tr.write(filepath.Join(tr.outside, "x.md"), "OUTSIDE\n")
	tr.write("CLAUDE.md", "@"+filepath.ToSlash(filepath.Join(tr.outside, "x.md"))+"\n")
	b = tr.discover(allSources(), "")
	wantSkipped(t, b, "CLAUDE.md", "")
	wantNotContains(t, b.Text, "OUTSIDE\n", "not imported")
}

func TestImportLexicalGate(t *testing.T) {
	tr := newTree(t)
	d, err := newDiscovery(allSources(), sourceSet{}, tr.ws, tr.ws, nil, tr.env())
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{
		filepath.Join(tr.ws, "docs", "a.md"):      true,
		filepath.Join(tr.home, "notes", "a.md"):   true,
		filepath.Join(tr.home, ".claude", "x.md"): true,
		filepath.Join(tr.data, "state.md"):        true, // looked up only to report the refusal
		filepath.Join(tr.outside, "secret.md"):    false,
		filepath.Join(tr.base, "elsewhere", "x"):  false,
		filepath.Dir(tr.base):                     false,
		filepath.Join(tr.ws, "..", "..", "x.md"):  false,
		filepath.Join(tr.ws, "..", "sibling.md"):  true, // in home: looked up, refused as an escape
	} {
		if got := d.reachable(filepath.Clean(p)); got != want {
			t.Errorf("reachable(%s) = %v, want %v", p, got, want)
		}
	}
	for sp, want := range map[string]bool{
		`//server/share/x.md`: true,
		`\\server\share\x.md`: true,
		`\\?\C:\x.md`:         true,
		`\\.\pipe\x`:          true,
		`/\server\x`:          true,
		`/abs/x.md`:           false,
		`docs/x.md`:           false,
		`C:\docs\x.md`:        false,
		`~/x.md`:              false,
		`\docs\x.md`:          false,
	} {
		if got := uncLike(sp); got != want {
			t.Errorf("uncLike(%q) = %v, want %v", sp, got, want)
		}
	}

	// UNC and device spellings are never imports: no note, no lookup.
	tr.write("CLAUDE.md", "Rules.\n@//server/share/x.md\n@\\\\server\\share\\x.md\n@\\\\?\\C:\\x.md\n")
	b := tr.discover(allSources(), "")
	wantNotContains(t, b.Text, "not imported")
	wantContains(t, block(t, b.Text, "CLAUDE.md"), "@//server/share/x.md")
}

func TestImportLookupsStayInsideRoots(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.outside, "secret.md"), "OUTSIDE\n")
	tr.write("docs/ok.md", "INSIDE-OK\n")
	tr.write("CLAUDE.md", strings.Join([]string{
		"Rules.",
		"@" + filepath.ToSlash(filepath.Join(tr.outside, "secret.md")),
		"@../../outside/secret.md",
		"@~/../outside/secret.md",
		"@//server/share/x.md",
		`@\\server\share\x.md`,
		`@\\?\C:\x.md`,
		`@\\.\pipe\x`,
		`@/\server\x.md`,
		"@docs/ok.md",
		"@docs/missing.md",
	}, "\n"))
	set, err := parseSources(DefaultSources)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDiscovery(allSources(), set, tr.ws, tr.ws, nil, tr.env())
	if err != nil {
		t.Fatal(err)
	}
	var probed []string
	d.probe = func(p string) (os.FileInfo, error) {
		probed = append(probed, p)
		return os.Lstat(p)
	}
	d.collect()
	d.prepare()
	b := d.bundle()
	wantContains(t, b.Text, "INSIDE-OK")
	wantNotContains(t, b.Text, "OUTSIDE", "not imported")
	// Only the two in-workspace spellings were ever looked up.
	want := []string{filepath.Join(tr.ws, "docs", "ok.md"), filepath.Join(tr.ws, "docs", "missing.md")}
	if strings.Join(probed, "\n") != strings.Join(want, "\n") {
		t.Errorf("looked up:\n%s\nwant:\n%s", strings.Join(probed, "\n"), strings.Join(want, "\n"))
	}
}

func TestDataDirRefusalIgnoresCase(t *testing.T) {
	if !withinFold("/Data/AGY", "/data/agy/x.md", true) {
		t.Error("withinFold")
	}
	// paths.IsWithin itself ignores case on Windows.
	if runtime.GOOS != "windows" && withinFold("/Data/AGY", "/data/agy/x.md", false) {
		t.Error("withinFold ignored case without fold")
	}
	if withinFold("/Data/AGY", "/data/agyx/x.md", true) {
		t.Error("withinFold matched a sibling prefix")
	}
	if !foldPaths {
		t.Skip("the default filesystem of this OS is case-sensitive")
	}
	tr := newTree(t)
	dataDir := filepath.Join(tr.home, "Library", "AgyData")
	tr.write(filepath.Join(dataDir, "state.md"), "DATA-STATE\n")
	tr.write(filepath.Join(dataDir, "rules", "r.md"), "DATA-RULE\n")
	other := filepath.Join(tr.home, "LIBRARY", "agydata")
	if _, err := os.Stat(filepath.Join(other, "state.md")); err != nil {
		t.Skip("the temporary filesystem is case-sensitive")
	}
	env := tr.env()
	env.denied = []string{dataDir}
	tr.write("CLAUDE.md", "Rules.\n@~/LIBRARY/agydata/state.md\n")
	tr.symlink(filepath.Join(other, "rules"), ".claude/rules/data")
	b, err := discover(allSources(), tr.ws, tr.ws, nil, env)
	if err != nil {
		t.Fatal(err)
	}
	wantNotContains(t, b.Text, "DATA-STATE", "DATA-RULE")
	wantContains(t, block(t, b.Text, "CLAUDE.md"), "@~/LIBRARY/agydata/state.md not imported: inside the agy-x data directory")
}

func TestSymlinkEscapes(t *testing.T) {
	tr := newTree(t)
	tr.write(filepath.Join(tr.outside, "evil.md"), "OUTSIDE via symlink\n")
	tr.write(filepath.Join(tr.outside, "rules", "o.md"), "OUTSIDE rules dir\n")
	tr.write(filepath.Join(tr.home, "dotfiles", "shared.md"), "DOTFILES shared\n")
	tr.write(filepath.Join(tr.home, ".ssh", "id_ed25519"), "KEY\n")
	tr.symlink(filepath.Join(tr.outside, "evil.md"), "docs/evil.md")
	tr.symlink(filepath.Join(tr.home, "dotfiles", "shared.md"), "docs/shared.md")
	tr.symlink(filepath.Join(tr.home, ".ssh", "id_ed25519"), "docs/key.md")
	tr.symlink(filepath.Join(tr.outside, "evil.md"), "CLAUDE.local.md")
	tr.symlink(filepath.Join(tr.outside, "rules"), ".claude/rules/external")
	tr.symlink(filepath.Join(tr.home, "dotfiles"), ".claude/rules/shared")
	tr.write("CLAUDE.md", "Rules.\n@docs/evil.md\n@docs/shared.md\n@docs/key.md\n")

	tr.write(filepath.Join(tr.home, ".claude", "rules", "team", "team.md"), "TEAM rules\n")
	tr.write(filepath.Join(tr.home, ".claude", "personal.md"), "PERSONAL via symlink\n")
	tr.symlink(filepath.Join(tr.home, ".claude", "rules", "team"), ".claude/rules/team")
	tr.symlink(filepath.Join(tr.home, ".claude", "personal.md"), "docs/personal.md")
	tr.write("CLAUDE.md", "Rules.\n@docs/evil.md\n@docs/shared.md\n@docs/key.md\n@docs/personal.md\n")

	b := tr.discover(allSources(), "")
	body := block(t, b.Text, "CLAUDE.md")
	wantContains(t, body,
		"@docs/evil.md not imported: outside the workspace and the user's home",
		"@docs/shared.md not imported: "+repoScopeNote,
		"@docs/key.md not imported: inside a credential directory",
		"PERSONAL via symlink")
	wantNotContains(t, b.Text, "OUTSIDE via symlink", "OUTSIDE rules dir", "KEY\n", "DOTFILES shared")
	wantSkipped(t, b, "CLAUDE.local.md", SkipUnsafe)
	wantSkipped(t, b, ".claude/rules/external", SkipUnsafe)
	// Repository rule directories may link only to ~/.claude/rules.
	wantSkipped(t, b, ".claude/rules/shared", SkipUnsafe)
	wantSkipped(t, b, ".claude/rules/team/team.md", "")
	wantContains(t, b.Text, "TEAM rules")
}

func TestWin32Trims(t *testing.T) {
	for p, want := range map[string]bool{
		"docs/a.md.": true, `docs\a.md `: true, "a..": true,
		"docs/a.md": false, ".": false, "..": false, "docs/..": false, "./a.md": false, ".claude/x": false,
	} {
		if got := win32Trims(p); got != want {
			t.Errorf("win32Trims(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestScanImports(t *testing.T) {
	toks, _ := scanImports("a @x.md b@y.md @z\\ w.md\n`@code` @http://e.com @@double\n\t@tab.md.")
	var got []string
	for _, tk := range toks {
		got = append(got, strings.Join(tk.spellings, "|"))
	}
	want := []string{"x.md", "z w.md", "tab.md.|tab.md"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("tokens = %q, want %q", got, want)
	}
}
