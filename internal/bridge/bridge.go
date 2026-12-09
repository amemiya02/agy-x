package bridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Source kinds.
const (
	KindAgents          = "agents"
	KindAgentsOverride  = "agents-override"
	KindClaude          = "claude"
	KindClaudeLocal     = "claude-local"
	KindClaudeRule      = "claude-rule"
	KindClaudeSkill     = "claude-skill"
	KindAntigravityRule = "antigravity-rule"
	KindGlobal          = "global"
)

// Reasons a discovered source is not part of Bundle.Text (Source.Skipped).
const (
	// SkipNative: Antigravity loads the file itself (AGENTS.md, .agents/rules).
	SkipNative = "native"
	// SkipBudget: applicable, but it did not fit in max_bytes.
	SkipBudget = "budget"
	// SkipDuplicate: same file or identical content as a native or an
	// already-injected source, or the file only imports such content.
	SkipDuplicate = "duplicate"
	// SkipConditionalMiss: a conditional rule whose globs match neither the
	// cwd nor any of the given files.
	SkipConditionalMiss = "conditional-miss"
	// SkipInvalidGlob: a conditional rule none of whose globs is valid.
	SkipInvalidGlob = "invalid-glob"
	// SkipOverridden: ~/.codex/AGENTS.md when ~/.codex/AGENTS.override.md
	// exists (Codex semantics).
	SkipOverridden = "overridden"
	// SkipUnsafe: refused by the safety policy (outside the workspace and
	// home, symlink escape, credential-like path or content, .git/.agy-x,
	// agy-x data directory).
	SkipUnsafe = "unsafe"
	// SkipUnreadable: I/O error, dangling symlink, not a regular file, binary.
	SkipUnreadable = "unreadable"
	// SkipEmpty: nothing left after stripping comments and frontmatter.
	SkipEmpty = "empty"
)

// Source names accepted in config.BridgeConfig.Sources. Matching is
// case-insensitive and the kind names (e.g. "claude-rule") are accepted as
// aliases.
const (
	SourceAgents           = "AGENTS.md"
	SourceAgentsOverride   = "AGENTS.override.md"
	SourceClaude           = "CLAUDE.md"
	SourceClaudeLocal      = "CLAUDE.local.md"
	SourceClaudeRules      = ".claude/rules"
	SourceClaudeSkills     = ".claude/skills"
	SourceAntigravityRules = ".agents/rules"
)

// DefaultSources is every source the bridge knows, in canonical spelling.
var DefaultSources = []string{
	SourceAgents, SourceAgentsOverride, SourceClaude, SourceClaudeLocal,
	SourceClaudeRules, SourceClaudeSkills, SourceAntigravityRules,
}

const (
	// DefaultMaxBytes is the text budget used when BridgeConfig.MaxBytes is 0.
	DefaultMaxBytes = 12000
	// MaxImportDepth is the deepest `@path` import chain that is followed.
	MaxImportDepth = 5

	maxFileBytes         = 256 << 10 // bytes read from any one file
	maxImportsPerSource  = 64        // imported files inlined per primary source
	maxRuleFilesPerLevel = 512       // .claude/rules files considered per directory
	maxRuleDirDepth      = 8         // .claude/rules nesting followed
	maxSkillsPerLevel    = 512       // .claude/skills entries considered per directory
)

// Source is one discovered instruction file.
type Source struct {
	Path    string   // absolute
	Kind    string   // agents | agents-override | claude | claude-local | claude-rule | claude-skill | antigravity-rule | global
	Scope   string   // workspace-relative dir it applies to ("" = root; also "" for global files)
	Bytes   int      // size of the content this source contributes (after normalisation and import expansion; the index line for skills)
	Hash    string   // textutil.ShortHash of that content ("" when unreadable or unsafe)
	Globs   []string // .claude/rules frontmatter paths: (conditional rules), normalised, relative to Scope
	Skipped string   // reason when not injected (Skip* constants); "" = part of Bundle.Text
}

// Injected reports whether the source's content is part of the bundle text
// (possibly truncated).
func (s Source) Injected() bool { return s.Skipped == "" }

// Bundle is the result of one discovery.
type Bundle struct {
	Sources []Source
	Text    string // the composed instruction block (≤ MaxBytes)
	Hash    string

	// r carries what Step and Delta need to render blocks again. It does not
	// survive serialisation; both degrade gracefully without it.
	r *renderInfo
}

// Discover walks global → repo root → each directory down to cwd and
// composes instructions the host does not load natively. AGENTS.md is
// native to Antigravity (skip but list it); AGENTS.override.md replaces
// AGENTS.md at its level; CLAUDE.md, CLAUDE.local.md, .claude/rules/*.md
// (frontmatter `paths:` globs: include only when cwd/files match),
// .claude/skills/*/SKILL.md (index: name + description + path only), global
// ~/.claude/CLAUDE.md and ~/.codex/AGENTS.md when include_global. Supports
// `@path` imports (relative to the importing file, ~ allowed, depth ≤ 5,
// cycles detected, must stay inside the repo or the user's home), strips
// HTML comments, dedupes identical content, enforces MaxBytes with
// nearest-scope-first priority and an explicit truncation note.
//
// workspace is the root of the walk; cwd and files may be absolute or
// relative to workspace (a cwd outside the workspace walks the root only;
// files outside it are ignored). A disabled config yields an empty bundle.
// Errors are returned only for unusable arguments (no workspace, workspace
// not a directory) and unknown source names; per-file problems are reported
// through Source.Skipped.
func Discover(cfg config.BridgeConfig, workspace, cwd string, files []string) (Bundle, error) {
	if !cfg.Enabled {
		return Bundle{}, nil
	}
	return discover(cfg, workspace, cwd, files, currentEnvironment())
}

// ValidateSources reports unknown entries of config.BridgeConfig.Sources.
func ValidateSources(names []string) error {
	_, err := parseSources(names)
	return err
}

// EffectiveMaxBytes is the text budget Discover applies for a configured
// max_bytes value.
func EffectiveMaxBytes(configured int) int {
	switch {
	case configured <= 0:
		return DefaultMaxBytes
	case configured > textutil.ModelCap:
		return textutil.ModelCap
	}
	return configured
}

type sourceSet struct {
	agents, override, claude, local, rules, skills, agRules bool
}

var sourceAliases = map[string]string{
	"agents.md": SourceAgents, "agents": SourceAgents,
	"agents.override.md": SourceAgentsOverride, "agents-override": SourceAgentsOverride,
	"claude.md": SourceClaude, "claude": SourceClaude,
	"claude.local.md": SourceClaudeLocal, "claude-local": SourceClaudeLocal,
	".claude/rules": SourceClaudeRules, "claude-rule": SourceClaudeRules, "claude-rules": SourceClaudeRules,
	".claude/skills": SourceClaudeSkills, "claude-skill": SourceClaudeSkills, "claude-skills": SourceClaudeSkills,
	".agents/rules": SourceAntigravityRules, ".agent/rules": SourceAntigravityRules,
	"antigravity-rule": SourceAntigravityRules, "antigravity-rules": SourceAntigravityRules,
}

func parseSources(names []string) (sourceSet, error) {
	var set sourceSet
	var bad []string
	for _, n := range names {
		k := strings.ToLower(strings.TrimSpace(n))
		k = strings.ReplaceAll(k, `\`, "/")
		k = strings.TrimSuffix(strings.TrimPrefix(k, "./"), "/")
		switch sourceAliases[k] {
		case SourceAgents:
			set.agents = true
		case SourceAgentsOverride:
			set.override = true
		case SourceClaude:
			set.claude = true
		case SourceClaudeLocal:
			set.local = true
		case SourceClaudeRules:
			set.rules = true
		case SourceClaudeSkills:
			set.skills = true
		case SourceAntigravityRules:
			set.agRules = true
		default:
			bad = append(bad, strconv.Quote(n))
		}
	}
	if len(bad) > 0 {
		return set, fmt.Errorf("bridge: unknown source %s (known: %s)", strings.Join(bad, ", "), strings.Join(DefaultSources, ", "))
	}
	return set, nil
}

// environment is everything Discover takes from the process environment.
type environment struct {
	home       string   // canonical home directory ("" when unknown)
	claudeHome string   // canonical $CLAUDE_CONFIG_DIR or ~/.claude
	codexHome  string   // canonical $CODEX_HOME or ~/.codex
	denied     []string // canonical agy-x data directory candidates
}

func currentEnvironment() environment {
	var e environment
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		e.home = canonical(h)
	}
	e.claudeHome = configHome(os.Getenv("CLAUDE_CONFIG_DIR"), e.home, ".claude")
	e.codexHome = configHome(os.Getenv("CODEX_HOME"), e.home, ".codex")
	e.denied = dataDirCandidates(e.home)
	return e
}

func configHome(override, home, name string) string {
	if v := strings.TrimSpace(override); v != "" {
		return canonical(paths.ExpandHome(v))
	}
	if home == "" {
		return ""
	}
	return canonical(filepath.Join(home, name))
}

// dataDirCandidates lists every directory the agy-x daemon may keep its
// state in (internal/paths resolution order) without creating any of them.
func dataDirCandidates(home string) []string {
	var out []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		c := canonical(paths.ExpandHome(p))
		for _, o := range out {
			if o == c {
				return
			}
		}
		out = append(out, c)
	}
	add(os.Getenv(paths.EnvDataDir))
	add(os.Getenv(paths.EnvPluginData))
	switch runtime.GOOS {
	case "darwin":
		if home != "" {
			add(filepath.Join(home, "Library", "Application Support", "agy-x"))
		}
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			add(filepath.Join(d, "agy-x"))
		} else if home != "" {
			add(filepath.Join(home, "AppData", "Local", "agy-x"))
		}
	default:
		if d := os.Getenv("XDG_STATE_HOME"); d != "" {
			add(filepath.Join(d, "agy-x"))
		} else if home != "" {
			add(filepath.Join(home, ".local", "state", "agy-x"))
		}
	}
	return out
}

// canonical returns the absolute, symlink-resolved form of p. For a path
// that does not exist, the deepest existing ancestor is resolved and the rest
// appended, so comparisons stay consistent (/var vs /private/var on macOS).
func canonical(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	dir, rest := abs, ""
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
	}
}

// discovery is the state of one Discover call.
type discovery struct {
	set       sourceSet
	env       environment
	root      string   // canonical workspace root
	wsAbs     string   // workspace as given, absolute and cleaned
	cwdRel    string   // slash path of cwd relative to root ("" = root)
	files     []string // slash paths relative to root
	windows   bool
	fold      bool                              // case-insensitive safety checks (foldPaths)
	probe     func(string) (os.FileInfo, error) // first lookup of an import path (os.Lstat)
	maxBytes  int
	include   bool     // include_global
	homeRoots []string // canonical home-like roots, longest first

	// Agent directories for the repository trust (see agentRoots) and the
	// Gemini state directories hostData refuses.
	claudeRoots, codexRoots, geminiRoots []string
	rootHoldsHome                        bool // the workspace is or contains a home-like directory

	cands  []*cand
	cwdIdx int // index of the cwd level (0 = workspace root)
}

func discover(cfg config.BridgeConfig, workspace, cwd string, files []string, env environment) (Bundle, error) {
	set, err := parseSources(cfg.Sources)
	if err != nil {
		return Bundle{}, err
	}
	d, err := newDiscovery(cfg, set, workspace, cwd, files, env)
	if err != nil {
		return Bundle{}, err
	}
	d.collect()
	d.prepare()
	return d.bundle(), nil
}

func newDiscovery(cfg config.BridgeConfig, set sourceSet, workspace, cwd string, files []string, env environment) (*discovery, error) {
	if strings.TrimSpace(workspace) == "" {
		workspace = cwd
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("bridge: neither workspace nor cwd given")
	}
	ws, err := filepath.Abs(paths.ExpandHome(workspace))
	if err != nil {
		return nil, fmt.Errorf("bridge: workspace %q: %w", workspace, err)
	}
	fi, err := os.Stat(ws)
	if err != nil {
		return nil, fmt.Errorf("bridge: workspace: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("bridge: workspace %s is not a directory", ws)
	}
	d := &discovery{
		set:      set,
		env:      env,
		root:     canonical(ws),
		wsAbs:    filepath.Clean(ws),
		windows:  runtime.GOOS == "windows",
		fold:     foldPaths,
		probe:    os.Lstat,
		maxBytes: EffectiveMaxBytes(cfg.MaxBytes),
		include:  cfg.IncludeGlobal,
	}
	for _, h := range []string{env.claudeHome, env.codexHome, env.home} {
		if h == "" || isVolumeRoot(h) {
			continue
		}
		dup := false
		for _, o := range d.homeRoots {
			dup = dup || o == h
		}
		if !dup {
			d.homeRoots = append(d.homeRoots, h)
		}
	}
	sort.SliceStable(d.homeRoots, func(i, j int) bool { return len(d.homeRoots[i]) > len(d.homeRoots[j]) })
	if h := env.home; h != "" {
		dot := func(name string) []string {
			p := filepath.Join(h, name)
			return []string{canonical(p), p}
		}
		d.claudeRoots = agentRoots(h, append([]string{env.claudeHome}, dot(".claude")...)...)
		d.codexRoots = agentRoots(h, append([]string{env.codexHome}, dot(".codex")...)...)
		d.geminiRoots = agentRoots(h, dot(".gemini")...)
	} else {
		d.claudeRoots = agentRoots("", env.claudeHome)
		d.codexRoots = agentRoots("", env.codexHome)
	}
	for _, hl := range d.homeLike() {
		d.rootHoldsHome = d.rootHoldsHome || paths.IsWithin(d.root, hl)
	}

	if strings.TrimSpace(cwd) != "" {
		if rel, ok := d.rel(paths.ExpandHome(cwd), true); ok {
			d.cwdRel = rel
		}
	}
	seen := map[string]bool{}
	for _, f := range files {
		if strings.TrimSpace(f) == "" {
			continue
		}
		if rel, ok := d.rel(paths.ExpandHome(f), false); ok && rel != "" && !seen[rel] {
			seen[rel] = true
			d.files = append(d.files, rel)
		}
	}
	sort.Strings(d.files)
	return d, nil
}

// isVolumeRoot reports whether p is a filesystem root ("/" or "C:\"); such a
// "home" would admit every file and is ignored.
func isVolumeRoot(p string) bool {
	return filepath.Dir(p) == p
}

// rel returns p relative to the workspace root as a slash path. Relative p
// is taken relative to the workspace. With resolve, symlinks are resolved
// first (the cwd: its levels are read from disk); otherwise the path as
// written is preferred (files: only matched against globs) and resolution is
// the fallback.
func (d *discovery) rel(p string, resolve bool) (string, bool) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(d.root, p)
	}
	p = filepath.Clean(p)
	if resolve {
		if r, ok := relSlash(d.root, canonical(p), d.windows); ok {
			return r, true
		}
	}
	if r, ok := relSlash(d.root, p, d.windows); ok {
		return r, true
	}
	if r, ok := relSlash(d.wsAbs, p, d.windows); ok {
		return r, true
	}
	if !resolve {
		return relSlash(d.root, canonical(p), d.windows)
	}
	return "", false
}

// display renders p for the model and the user: workspace-relative, "~/"
// for home files, absolute (slash form) otherwise.
func (d *discovery) display(p string) string {
	return displayPath(d.root, d.env.home, p, d.windows)
}

func displayPath(root, home, p string, windows bool) string {
	if root != "" {
		if r, ok := relSlash(root, p, windows); ok {
			if r == "" {
				return "."
			}
			return sanitizeLine(r)
		}
	}
	if home != "" {
		if r, ok := relSlash(home, p, windows); ok {
			if r == "" {
				return "~"
			}
			return "~/" + sanitizeLine(r)
		}
	}
	return sanitizeLine(slashPath(p, windows))
}
