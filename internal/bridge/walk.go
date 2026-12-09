package bridge

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/textutil"
)

// Level indexes for global files; walk levels count from 0 (workspace root).
const (
	levelGlobalClaude = -2
	levelGlobalCodex  = -1
)

// cand is one discovered file while a Discover call is in progress.
type cand struct {
	src         Source
	level       int
	display     string
	real        string
	text        string // processed own content (frontmatter and comments removed)
	cut         bool
	native      bool
	norm        string // normalised content used for de-duplication
	conditional bool
	trust       trust // restriction its imports run under (from its level)
	appliesTo   string
	overrides   string // display path of the AGENTS.md an override supersedes
	entry       string // skills index line
	content     string // final block body for text kinds
}

func (c *cand) injectable() bool { return !c.native && c.src.Skipped == "" }

type level struct {
	dir   string
	scope string
	idx   int
	trust trust // repository trust of walk levels; zero for global files
}

// levels lists the workspace root and every directory down to cwd. The walk
// stops at .git / .agy-x components, at the first missing directory and at
// a symlinked directory, so every level directory is a resolved path (cwd is
// canonicalised before it is split, so a symlink here was not followed by
// the agent's own cwd).
func (d *discovery) levels() []level {
	out := []level{{dir: d.root, trust: d.levelTrust(d.root)}}
	if d.cwdRel == "" {
		return out
	}
	segs := strings.Split(d.cwdRel, "/")
	dir := d.root
	for i, s := range segs {
		if s == "" || s == "." || s == ".." || blockedComponent(s) {
			break
		}
		dir = filepath.Join(dir, s)
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() {
			break
		}
		out = append(out, level{dir: dir, scope: strings.Join(segs[:i+1], "/"), idx: len(out), trust: d.levelTrust(dir)})
	}
	return out
}

func (d *discovery) scopeAppliesTo(scope string) string {
	if scope == "" {
		return "the whole workspace"
	}
	return scope + "/**"
}

func (d *discovery) collect() {
	if d.include {
		d.collectGlobal()
	}
	lvls := d.levels()
	d.cwdIdx = len(lvls) - 1
	for _, lv := range lvls {
		d.collectLevel(lv)
	}
}

func (d *discovery) collectGlobal() {
	if d.set.claude && d.env.claudeHome != "" {
		if c := d.addText(KindGlobal, filepath.Join(d.env.claudeHome, "CLAUDE.md"), d.env.claudeHome, level{idx: levelGlobalClaude}); c != nil {
			c.appliesTo = "all workspaces (user-level)"
		}
	}
	if (d.set.agents || d.set.override) && d.env.codexHome != "" {
		lv := level{idx: levelGlobalCodex}
		ov := d.addText(KindGlobal, filepath.Join(d.env.codexHome, "AGENTS.override.md"), d.env.codexHome, lv)
		used := ov != nil && ov.injectable()
		if ov != nil {
			ov.appliesTo = "all workspaces (user-level)"
		}
		ag := filepath.Join(d.env.codexHome, "AGENTS.md")
		if used {
			if _, err := os.Lstat(ag); err == nil {
				d.cands = append(d.cands, &cand{
					src:     Source{Path: ag, Kind: KindGlobal, Skipped: SkipOverridden},
					level:   lv.idx,
					display: d.display(ag),
				})
			}
			return
		}
		if c := d.addText(KindGlobal, ag, d.env.codexHome, lv); c != nil {
			c.appliesTo = "all workspaces (user-level)"
		}
	}
}

// collectLevel adds the sources of one walk level. lv.dir is a resolved
// path (see levels), so files that are not symlinks resolve with one Lstat.
func (d *discovery) collectLevel(lv level) {
	dir := lv.dir
	agents := filepath.Join(dir, "AGENTS.md")
	if d.set.agents {
		d.addNative(KindAgents, agents, dir, lv)
	}
	if d.set.override {
		if c := d.addText(KindAgentsOverride, filepath.Join(dir, "AGENTS.override.md"), dir, lv); c != nil {
			if _, err := os.Lstat(agents); err == nil {
				c.overrides = d.display(agents)
			}
		}
	}
	claudeDir := filepath.Join(dir, ".claude")
	claudeReal, hasClaude := "", false
	if d.set.claude || d.set.rules || d.set.skills {
		claudeReal, hasClaude = resolveDir(claudeDir, dir)
	}
	if d.set.claude {
		d.addText(KindClaude, filepath.Join(dir, "CLAUDE.md"), dir, lv)
		if hasClaude {
			d.addText(KindClaude, filepath.Join(claudeDir, "CLAUDE.md"), claudeReal, lv)
		}
	}
	if d.set.local {
		d.addText(KindClaudeLocal, filepath.Join(dir, "CLAUDE.local.md"), dir, lv)
	}
	rulesDir := filepath.Join(claudeDir, "rules")
	rulesReal, hasRules := "", false
	if d.set.rules && hasClaude {
		rulesReal, hasRules = resolveDir(rulesDir, claudeReal)
	}
	if hasRules {
		for _, e := range d.ruleFiles(rulesDir, rulesReal, lv.trust) {
			if e.refused != "" {
				d.cands = append(d.cands, &cand{
					src:     Source{Path: e.path, Kind: KindClaudeRule, Scope: lv.scope, Skipped: SkipUnsafe},
					level:   lv.idx,
					display: d.display(e.path),
				})
				continue
			}
			d.addRule(e.path, e.realParent, lv)
		}
	}
	if d.set.skills && hasClaude {
		skills := filepath.Join(claudeDir, "skills")
		if real, ok := resolveDir(skills, claudeReal); ok {
			d.collectSkills(skills, real, lv)
		}
	}
	if d.set.agRules {
		for _, sub := range []string{".agents", ".agent", "_agents", "_agent"} {
			subDir := filepath.Join(dir, sub)
			subReal, ok := resolveDir(subDir, dir)
			if !ok {
				continue
			}
			rules := filepath.Join(subDir, "rules")
			rulesReal, ok := resolveDir(rules, subReal)
			if !ok {
				continue
			}
			for _, f := range flatMarkdown(rules) {
				d.addNative(KindAntigravityRule, f, rulesReal, lv)
			}
		}
	}
}

func (d *discovery) newCand(kind, lex string, lv level, l loaded) *cand {
	c := &cand{
		src:     Source{Path: lex, Kind: kind, Scope: lv.scope},
		level:   lv.idx,
		display: d.display(lex),
		real:    l.real,
		cut:     l.cut,
		trust:   lv.trust,
	}
	if l.reason != "" {
		c.src.Skipped = l.reason
	}
	d.cands = append(d.cands, c)
	return c
}

// addNative lists a file Antigravity loads itself; its content is kept for
// de-duplication.
func (d *discovery) addNative(kind, lex, realParent string, lv level) *cand {
	// Native files are never injected (the host reads them itself), so the
	// repository trust check does not apply; their content is only compared.
	l, err := d.load(lex, realParent, trust{})
	if errors.Is(err, errNotFound) {
		return nil
	}
	c := d.newCand(kind, lex, lv, l)
	if c.src.Skipped != "" {
		return c
	}
	_, c.text = processBody(l.text, false)
	c.native = true
	c.norm = normForHash(neutralize(c.text))
	c.src.Bytes = len(c.text)
	c.src.Hash = textutil.ShortHash(c.norm)
	c.src.Skipped = SkipNative
	return c
}

// addText adds an injectable whole-file source (override, CLAUDE.md,
// CLAUDE.local.md, global files).
func (d *discovery) addText(kind, lex, realParent string, lv level) *cand {
	l, err := d.load(lex, realParent, lv.trust)
	if errors.Is(err, errNotFound) {
		return nil
	}
	c := d.newCand(kind, lex, lv, l)
	c.appliesTo = d.scopeAppliesTo(lv.scope)
	if c.src.Skipped != "" {
		return c
	}
	_, c.text = processBody(l.text, false)
	if c.text == "" {
		c.src.Skipped = SkipEmpty
	}
	return c
}

func (d *discovery) addRule(lex, realParent string, lv level) {
	l, err := d.load(lex, realParent, lv.trust)
	if errors.Is(err, errNotFound) {
		return
	}
	c := d.newCand(KindClaudeRule, lex, lv, l)
	c.appliesTo = d.scopeAppliesTo(lv.scope)
	if c.src.Skipped != "" {
		return
	}
	fm, body := processBody(l.text, true)
	c.text = body
	raw := fm.strs("paths")
	if !fm.has("paths") {
		raw = fm.strs("globs")
	}
	for _, g := range raw {
		if n := normalizeGlob(g); n != "" {
			c.src.Globs = append(c.src.Globs, n)
		}
	}
	if body == "" {
		c.src.Skipped = SkipEmpty
		return
	}
	if len(c.src.Globs) == 0 {
		return
	}
	c.conditional = true
	shown := make([]string, len(c.src.Globs))
	for i, g := range c.src.Globs {
		shown[i] = g
		if lv.scope != "" {
			shown[i] = lv.scope + "/" + g
		}
	}
	c.appliesTo = strings.Join(shown, ", ")
	if !anyValidGlob(c.src.Globs) {
		c.src.Skipped = SkipInvalidGlob
		c.norm = normForHash(neutralize(body))
		c.src.Bytes, c.src.Hash = len(body), textutil.ShortHash(c.norm)
		return
	}
	cwd, _ := underScope(lv.scope, d.cwdRel, d.windows)
	var files []string
	for _, f := range d.files {
		if r, ok := underScope(lv.scope, f, d.windows); ok && r != "" {
			files = append(files, r)
		}
	}
	if !ruleMatches(c.src.Globs, cwd, files, d.windows) {
		c.src.Skipped = SkipConditionalMiss
		c.norm = normForHash(neutralize(body))
		c.src.Bytes, c.src.Hash = len(body), textutil.ShortHash(c.norm)
	}
}

func anyValidGlob(globs []string) bool {
	for _, g := range globs {
		if globValid(g) {
			return true
		}
	}
	return false
}

type ruleEntry struct {
	path       string
	realParent string // resolved directory of path
	refused    string // set for a directory that resolves somewhere unsafe
}

// ruleFiles lists .md files below dir, whose resolved path is real (sorted,
// recursive, symlinked directories followed once). Hidden entries are
// ignored. A directory that resolves outside the allowed roots (or into a
// refused one) is reported as one refused entry instead of being read.
func (d *discovery) ruleFiles(dir, real string, t trust) []ruleEntry {
	var out []ruleEntry
	visited := map[string]bool{}
	var walk func(p, real string, depth int)
	walk = func(p, real string, depth int) {
		if depth > maxRuleDirDepth || len(out) >= maxRuleFilesPerLevel || visited[pathKey(real)] {
			return
		}
		visited[pathKey(real)] = true
		if why := d.policyDir(real, t); why != "" {
			out = append(out, ruleEntry{path: p, refused: why})
			return
		}
		ents, err := os.ReadDir(p)
		if err != nil {
			return
		}
		for _, e := range ents {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(p, name)
			isDir := e.IsDir()
			if e.Type()&fs.ModeSymlink != 0 {
				if fi, err := os.Stat(full); err == nil {
					isDir = fi.IsDir()
				}
			}
			if isDir {
				if childReal, ok := resolveDir(full, real); ok {
					walk(full, childReal, depth+1)
				}
				if len(out) >= maxRuleFilesPerLevel {
					return
				}
				continue
			}
			if strings.EqualFold(filepath.Ext(name), ".md") {
				out = append(out, ruleEntry{path: full, realParent: real})
				if len(out) >= maxRuleFilesPerLevel {
					return
				}
			}
		}
	}
	walk(dir, real, 0)
	return out
}

// policyDir applies the location checks of policy to a directory of a
// (repository-controlled) rules walk: not in the agy-x data directory or
// agent session data, inside what repoMayList admits, not through .git,
// .agy-x or a credential directory.
func (d *discovery) policyDir(real string, t trust) string {
	if d.inDenied(real) {
		return "inside the agy-x data directory"
	}
	if why := d.hostData(real); why != "" {
		return why
	}
	if !d.repoMayList(real, t) {
		return "outside the workspace and the agent instruction directories"
	}
	root := d.zoneRoot(real)
	if root == "" {
		return "outside the workspace and the user's home"
	}
	for _, c := range components(root, real) {
		if blockedComponent(c) || sensitiveDirs[strings.ToLower(c)] {
			return "inside a refused directory"
		}
	}
	return ""
}

// flatMarkdown lists the .md files directly inside dir, sorted.
func flatMarkdown(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".md") {
			continue
		}
		full := filepath.Join(dir, name)
		if e.IsDir() {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			if fi, err := os.Stat(full); err == nil && fi.IsDir() {
				continue
			}
		}
		out = append(out, full)
	}
	return out
}

// collectSkills adds one claude-skill source per <dir>/<name>/SKILL.md;
// real is the resolved path of dir.
func (d *discovery) collectSkills(dir, real string, lv level) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	n := 0
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") || (!e.IsDir() && e.Type()&fs.ModeSymlink == 0) {
			continue
		}
		full := filepath.Join(dir, name)
		skillReal, ok := resolveDir(full, real)
		if !ok {
			continue
		}
		if n++; n > maxSkillsPerLevel {
			return
		}
		d.addSkill(name, filepath.Join(full, "SKILL.md"), skillReal, lv)
	}
}

func (d *discovery) addSkill(dirName, lex, realParent string, lv level) {
	l, err := d.load(lex, realParent, lv.trust)
	if errors.Is(err, errNotFound) {
		return
	}
	c := d.newCand(KindClaudeSkill, lex, lv, l)
	c.appliesTo = d.scopeAppliesTo(lv.scope)
	if c.src.Skipped != "" {
		return
	}
	fm, body := processBody(l.text, true)
	name := capLine(collapseSpace(sanitizeLine(fm.str("name"))), 80)
	if name == "" {
		name = capLine(collapseSpace(sanitizeLine(dirName)), 80)
	}
	desc := collapseSpace(sanitizeLine(fm.str("description")))
	if desc == "" {
		desc = firstProse(body)
	}
	desc = capLine(desc, 300)
	line := "- " + name
	if desc != "" {
		line += ": " + desc
	}
	line = neutralize(line + " (" + c.display + ")")
	c.entry = line
	c.norm = line
	c.src.Bytes = len(line)
	c.src.Hash = textutil.ShortHash(line)
}

// firstProse returns the first non-heading prose line of a Markdown body.
func firstProse(body string) string {
	orig := strings.Split(body, "\n")
	for i, l := range maskCode(body) {
		// The masked line decides (fences and code-only lines are skipped);
		// the text comes from the original, code spans included.
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "---") {
			continue
		}
		return collapseSpace(orig[i])
	}
	return ""
}

// prepare expands imports, removes duplicates and marks empty sources. It
// visits injectable sources in budget-priority order so the copy that is
// kept is the one most likely to fit.
func (d *discovery) prepare() {
	nativeReal := map[string]string{}
	nativeNorm := map[string]string{}
	primaries := map[string]string{}
	for _, c := range d.cands {
		switch {
		case c.native:
			if c.real != "" {
				nativeReal[pathKey(c.real)] = c.display
			}
			if c.norm != "" {
				nativeNorm[textutil.Hash(c.norm)] = c.display
			}
		case c.injectable() && c.entry == "" && c.real != "":
			primaries[pathKey(c.real)] = c.display
		}
	}
	order := d.priorityOrder()
	keptReal := map[string]bool{}
	keptNorm := map[string]bool{}
	for _, c := range order {
		if !c.injectable() {
			continue
		}
		key := pathKey(c.real)
		if _, ok := nativeReal[key]; ok || keptReal[key] {
			c.src.Skipped = SkipDuplicate
			if c.entry == "" {
				c.norm = normForHash(neutralize(c.text))
				c.src.Bytes, c.src.Hash = len(c.text), textutil.ShortHash(c.norm)
			}
			continue
		}
		if c.entry == "" {
			d.expand(c, nativeReal, nativeNorm, primaries)
			if !c.injectable() {
				continue
			}
			h := textutil.Hash(c.norm)
			if _, ok := nativeNorm[h]; ok || keptNorm[h] {
				c.src.Skipped = SkipDuplicate
				continue
			}
			keptNorm[h] = true
		}
		keptReal[key] = true
	}
}

// expand builds the block body of a text source with its imports.
func (d *discovery) expand(c *cand, nativeReal, nativeNorm, primaries map[string]string) {
	// The source itself is first on the import stack, so a self-import is
	// reported as a cycle before the primaries lookup is reached.
	x := &expander{d: d, nativeReal: nativeReal, nativeNorm: nativeNorm, primaries: primaries, seen: map[string]bool{}}
	// Repository files, and anything whose content lives in the workspace,
	// import under the repository restriction; the user's global files
	// keep the home policy.
	t := d.below(c.trust, c.real)
	toks, masked, attempted := x.run(c.text, c.real, 0, []frame{{key: pathKey(c.real), display: c.display}}, t)
	if importOnly(c.text, toks, masked, attempted) && x.inlined == 0 {
		switch {
		case x.covered > 0:
			c.src.Skipped = SkipDuplicate
		case x.unsafe > 0:
			c.src.Skipped = SkipUnsafe
		default:
			c.src.Skipped = SkipEmpty
		}
		c.norm = normForHash(neutralize(c.text))
		c.src.Bytes, c.src.Hash = len(c.text), textutil.ShortHash(c.norm)
		return
	}
	var b strings.Builder
	b.WriteString(neutralize(c.text))
	if c.cut {
		b.WriteString("\n" + cutNote)
	}
	for _, p := range x.parts {
		b.WriteString("\n\n")
		b.WriteString(p)
	}
	c.content = b.String()
	c.norm = normForHash(c.content)
	c.src.Bytes = len(c.content)
	c.src.Hash = textutil.ShortHash(c.norm)
}

// kindRank orders sources of one level for the budget: what is most
// specific to the user and the current files first.
func kindRank(c *cand) int {
	switch c.src.Kind {
	case KindAgentsOverride:
		return 0
	case KindClaudeLocal:
		return 1
	case KindClaude:
		return 2
	case KindClaudeRule:
		if c.conditional {
			return 3
		}
		return 4
	case KindClaudeSkill:
		return 5
	}
	return 0
}

// distance is how far a level is from the cwd for budget purposes; global
// files come after the workspace root.
func (d *discovery) distance(lvl, cwdIdx int) int {
	if lvl < 0 {
		return cwdIdx + 1 + (lvl - levelGlobalClaude)
	}
	return cwdIdx - lvl
}

func (d *discovery) priorityOrder() []*cand {
	cwdIdx := d.cwdIdx
	out := make([]*cand, len(d.cands))
	copy(out, d.cands)
	pos := make(map[*cand]int, len(d.cands))
	for i, c := range d.cands {
		pos[c] = i
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if da, db := d.distance(a.level, cwdIdx), d.distance(b.level, cwdIdx); da != db {
			return da < db
		}
		if ra, rb := kindRank(a), kindRank(b); ra != rb {
			return ra < rb
		}
		return pos[a] < pos[b]
	})
	return out
}
