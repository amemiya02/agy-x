package policy

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/protocol"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Rule ids used by the engine in addition to the config.Rule* constants.
const (
	// RuleSandboxUnavailable: the OS sandbox cannot run on this machine and
	// the command would have been wrapped.
	RuleSandboxUnavailable = "sandbox.unavailable"
	// RuleDenyWrite: the write targets a sandbox.deny_write location.
	RuleDenyWrite = "sandbox.deny-write"
)

// Request is one tool call to decide.
type Request struct {
	Tool             string
	Args             map[string]any
	Workspace        string // absolute workspace root
	Worktree         string // non-empty when the conversation is bound to an agy-x worktree
	Cwd              string
	Profile          string // "" = cfg.Profile
	ConversationID   string
	SandboxAvailable bool        // sandbox.Probe().Available for this platform
	Escalation       *Escalation // pending sandbox failure for this command hash (from approval.Tracker)
}

// Escalation is a recorded sandbox failure that may justify an unsandboxed retry.
type Escalation struct {
	Kind   string // fs_write | fs_read | network | unknown
	Detail string
	At     time.Time
}

// Result is the policy decision for one tool call.
type Result struct {
	Decision    string // protocol.DecisionAllow | DecisionAsk | DecisionForceAsk | DecisionDeny
	RuleID      string // winning rule (config.Rule* constants or user rule id)
	Reason      string // one or two sentences for the agent / approval dialog
	Profile     string
	SandboxMode string
	Network     bool
	Wrap        bool // command must run through `agy-x sbx` (PreToolUse overwrite)
	Unsandboxed bool // escalated retry: run without the OS sandbox after approval
	CommandHash string
	Subject     Subject
	Trace       []TraceStep // ordered explanation for x_policy_explain
}

// TraceStep is one stage of the decision.
type TraceStep struct{ Stage, RuleID, Decision, Note string }

// CommandHash identifies a command line for escalation tracking.
func CommandHash(command string) string {
	return textutil.ShortHash(textutil.NormalizeForHash(command))
}

type toolSel struct {
	all     bool
	names   map[string]bool
	classes map[Class]bool
	exact   bool
}

func (t *toolSel) match(name string, c Class) bool {
	return t.all || t.names[normToolName(name)] || t.classes[c]
}

type crule struct {
	id, decision, reason, desc string
	rank                       int
	managed                    bool
	tools                      toolSel
	cmds                       []*cpattern
	paths, except              []*globPat
	profiles                   map[string]bool
	order                      int
	spec                       [4]int
}

// Engine evaluates tool calls against a configuration. It is immutable and
// safe for concurrent use.
type Engine struct {
	cfg      config.Config
	an       *analyzer
	managed  []*crule
	user     []*crule
	mIdx     patIndex // managed command patterns
	uIdx     patIndex // user command patterns
	safeIdx  patIndex // cfg.SafeCommands
	byID     map[string]*crule
	profiles map[string]config.Profile
}

var classNames = map[string]Class{"read": ClassRead, "write": ClassWrite, "command": ClassCommand, "mcp": ClassMCP,
	"browser": ClassBrowser, "network": ClassNetwork, "other": ClassOther}

// New compiles a configuration. Managed rules always come from
// config.ManagedRules(); user rules are the non-managed, enabled cfg.Rules.
func New(cfg *config.Config) (*Engine, error) {
	if cfg == nil {
		cfg = config.Defaults()
	}
	e := &Engine{cfg: *cfg, byID: map[string]*crule{}, profiles: map[string]config.Profile{}}
	e.an = newAnalyzer(cfg.Executables, cfg.Sandbox.WindowsShell)
	for name, p := range cfg.Profiles {
		e.profiles[name] = normalizeProfile(p)
	}
	order := 0
	for _, r := range config.ManagedRules() {
		r.Managed = true
		cr, err := e.compileRule(r, order)
		if err != nil {
			return nil, err
		}
		order++
		e.managed = append(e.managed, cr)
		e.byID[cr.id] = cr
		for _, p := range cr.cmds {
			e.mIdx.add(patRef{rule: len(e.managed) - 1, pat: p})
		}
	}
	for _, r := range cfg.Rules {
		if r.Managed || strings.HasPrefix(r.ID, "managed.") || r.Disabled {
			continue
		}
		cr, err := e.compileRule(r, order)
		if err != nil {
			return nil, err
		}
		order++
		e.user = append(e.user, cr)
		e.byID[cr.id] = cr
		for _, p := range cr.cmds {
			e.uIdx.add(patRef{rule: len(e.user) - 1, pat: p})
		}
	}
	for _, s := range cfg.SafeCommands {
		if p := compilePattern(s, e.an); p != nil {
			e.safeIdx.add(patRef{rule: -1, pat: p})
		}
	}
	return e, nil
}

func normalizeProfile(p config.Profile) config.Profile {
	switch p.Sandbox {
	case config.SandboxReadOnly, config.SandboxWorkspaceWrite, config.SandboxFullAccess:
	default:
		p.Sandbox = config.SandboxWorkspaceWrite
	}
	switch p.Approval {
	case config.ApprovalOnFailure, config.ApprovalOnRequest, config.ApprovalUntrusted, config.ApprovalNever:
	default:
		p.Approval = config.ApprovalUntrusted
	}
	switch p.FailMode {
	case config.FailOpen, config.FailClosed:
	default:
		p.FailMode = config.FailClosed
	}
	return p
}

func (e *Engine) compileRule(r config.Rule, order int) (*crule, error) {
	d := strings.ToLower(strings.TrimSpace(r.Decision))
	switch d {
	case protocol.DecisionAllow, protocol.DecisionAsk, protocol.DecisionForceAsk, protocol.DecisionDeny:
	default:
		return nil, fmt.Errorf("policy: rule %q: invalid decision %q", r.ID, r.Decision)
	}
	if strings.TrimSpace(r.ID) == "" {
		return nil, fmt.Errorf("policy: rule without id")
	}
	cr := &crule{id: r.ID, decision: d, rank: protocol.DecisionRank(d), reason: strings.TrimSpace(r.Reason),
		desc: strings.TrimSpace(r.Description), managed: r.Managed, order: order}
	cr.tools.names = map[string]bool{}
	cr.tools.classes = map[Class]bool{}
	tools := r.Tools
	if len(tools) == 0 {
		if len(r.Commands) > 0 {
			tools = []string{"command"}
		} else {
			tools = []string{"*"}
		}
	}
	exact := true
	for _, t := range tools {
		t = strings.TrimSpace(t)
		lt := strings.ToLower(t)
		switch {
		case lt == "*":
			cr.tools.all = true
			exact = false
		case classNames[lt] != "":
			cr.tools.classes[classNames[lt]] = true
			exact = false
		case lt != "":
			cr.tools.names[normToolName(t)] = true
		}
	}
	cr.tools.exact = exact
	for _, c := range r.Commands {
		if p := compilePattern(c, e.an); p != nil {
			cr.cmds = append(cr.cmds, p)
		} else {
			return nil, fmt.Errorf("policy: rule %q: empty command pattern", r.ID)
		}
	}
	for _, p := range r.Paths {
		if g := compileGlob(p); g != nil {
			cr.paths = append(cr.paths, g)
		}
	}
	for _, p := range r.ExceptPaths {
		if g := compileGlob(p); g != nil {
			cr.except = append(cr.except, g)
		}
	}
	if len(r.Profiles) > 0 {
		cr.profiles = map[string]bool{}
		for _, p := range r.Profiles {
			cr.profiles[p] = true
		}
	}
	// Specificity: matchers set, literal command words, literal path chars,
	// tool selector exactness.
	matchers := 0
	if len(cr.cmds) > 0 {
		matchers++
	}
	if len(cr.paths) > 0 {
		matchers++
	}
	if !cr.tools.all {
		matchers++
	}
	lit := 0
	for _, p := range cr.cmds {
		if p.literal > lit {
			lit = p.literal
		}
	}
	plit := 0
	for _, g := range cr.paths {
		n := len(strings.NewReplacer("*", "", "?", "", "[", "", "]", "").Replace(g.pat))
		if n > plit {
			plit = n
		}
	}
	te := 0
	switch {
	case exact:
		te = 2
	case !cr.tools.all:
		te = 1
	}
	cr.spec = [4]int{matchers, lit, plit, te}
	return cr, nil
}

func moreSpecific(a, b *crule) bool {
	for i := range a.spec {
		if a.spec[i] != b.spec[i] {
			return a.spec[i] > b.spec[i]
		}
	}
	if a.rank != b.rank {
		return a.rank > b.rank
	}
	return a.order < b.order
}

func (e *Engine) profile(name string) (string, config.Profile) {
	if name == "" {
		name = e.cfg.Profile
	}
	if p, ok := e.profiles[name]; ok {
		return name, p
	}
	if p, ok := e.profiles[config.ProfileDev]; ok {
		return config.ProfileDev, p
	}
	// No profiles configured at all: the most conservative workable profile.
	return config.ProfileStrict, normalizeProfile(config.Profile{})
}

// outcome is a candidate decision from one stage.
type outcome struct {
	decision string
	ruleID   string
	what     string // main sentence without trailing period
	label    string // e.g. "managed rule managed.git-force-push"
	detail   string // optional extra sentence
	stage    string
	// weak marks a match found only by token-stream scanning; between
	// equal decisions a structural match names the rule more precisely.
	weak bool
}

// render produces the final reason for the decision actually returned.
func (o outcome) render(final, profile string, neverMapped bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(o.what, "."))
	if o.label != "" {
		b.WriteString(" (" + o.label + ")")
	}
	switch {
	case neverMapped:
		b.WriteString("; profile " + profile + " has no human approver, so it is denied.")
	case final == protocol.DecisionForceAsk:
		b.WriteString("; a human must approve.")
	case final == protocol.DecisionAsk:
		b.WriteString("; approve to continue.")
	case final == protocol.DecisionDeny:
		b.WriteString("; it is not allowed.")
	default:
		b.WriteString(".")
	}
	if o.detail != "" {
		b.WriteString(" " + strings.TrimSuffix(o.detail, ".") + ".")
	}
	return b.String()
}

func (o outcome) rank() int {
	if o.decision == "" {
		return 0
	}
	return protocol.DecisionRank(o.decision)
}

func maxOutcome(a, b outcome) outcome {
	if b.rank() > a.rank() || (b.rank() == a.rank() && a.weak && !b.weak) {
		return b
	}
	return a
}

type evaluation struct {
	e        *Engine
	req      Request
	profName string
	prof     config.Profile
	subj     Subject
	a        *analysis
	pc       *pathCtx
	cwds     []string
	trace    []TraceStep
	floor    outcome // not overridable by user rules
	boundary outcome // overridable by user rules
	user     outcome
	def      outcome
	unsbx    bool // a bypass / escalation outcome participates
	raw      map[string]string
	input    bool // send_command_input
}

func (ev *evaluation) step(stage, rule, decision, note string) {
	ev.trace = append(ev.trace, TraceStep{Stage: stage, RuleID: rule, Decision: decision, Note: note})
}

// Evaluate decides one tool call. It is pure apart from read-only file
// system access (symlink resolution, glob expansion).
func (e *Engine) Evaluate(req Request) (res Result) {
	profName, prof := e.profile(req.Profile)
	res.Profile = profName
	res.SandboxMode = prof.Sandbox
	res.Network = prof.Network || prof.Sandbox == config.SandboxFullAccess
	defer func() {
		if r := recover(); r != nil {
			d := protocol.DecisionForceAsk
			if prof.Approval == config.ApprovalNever {
				d = protocol.DecisionDeny
			}
			res.Decision = d
			res.RuleID = config.RuleDefault
			res.Reason = "The policy engine failed on this call, so it cannot run unattended; a human must review it."
			res.Wrap = false
			res.Unsandboxed = false
			res.Trace = append(res.Trace, TraceStep{Stage: "error", RuleID: config.RuleDefault, Decision: d, Note: fmt.Sprint(r)})
		}
	}()
	ev := &evaluation{e: e, req: req, profName: profName, prof: prof}
	ev.run(&res)
	return res
}

func (ev *evaluation) run(res *Result) {
	e := ev.e
	req := ev.req
	home := e.an.home
	ws := cleanAbs("", req.Workspace, home)
	wt := cleanAbs("", req.Worktree, home)
	cwd := cleanAbs(ws, req.Cwd, home)
	if cwd == "" {
		cwd = wt
		if cwd == "" {
			cwd = ws
		}
	}
	ev.pc = &pathCtx{e: e, ws: ws, wt: wt, cwd: cwd, home: home}
	ev.subj, ev.a, ev.raw = extractSubject(e.an, req.Tool, req.Args, cwd)
	ev.input = ev.subj.Class == ClassCommand && isInputTool(normToolName(req.Tool))
	if ev.a != nil {
		ev.cwds = commandCwds(ev.subj.Cwd, ev.a, home)
	}
	res.Subject = ev.subj
	if ev.subj.Class == ClassCommand {
		res.CommandHash = CommandHash(ev.subj.Command)
	}
	ev.step("subject", "", "", ev.describeSubject())
	if ev.a != nil {
		ev.step("analyze", "", "", ev.describeAnalysis())
	}

	ev.managedStage()
	ev.boundaryStage()
	ev.userStage()
	ev.defaultStage()
	ev.combine(res)
}

func (ev *evaluation) describeSubject() string {
	s := ev.subj
	var b strings.Builder
	fmt.Fprintf(&b, "tool %s (class %s)", s.Tool, s.Class)
	if s.Command != "" {
		fmt.Fprintf(&b, ", command %q", textutil.Truncate(s.Command, 200))
	}
	if len(s.Paths) > 0 {
		fmt.Fprintf(&b, ", %d path(s)", len(s.Paths))
		if len(s.WritePaths) > 0 {
			fmt.Fprintf(&b, ", %d written", len(s.WritePaths))
		}
	}
	if s.Bypass {
		b.WriteString(", BypassSandbox requested")
	}
	return b.String()
}

func (ev *evaluation) describeAnalysis() string {
	a := ev.a
	var parts []string
	var progs []string
	for _, c := range a.cmds {
		if c.restrictOnly || len(progs) >= 12 {
			continue
		}
		p := c.prog()
		if c.dynProg {
			p = "<dynamic " + c.progPat + ">"
		}
		if len(c.wrappers) > 0 {
			p = strings.Join(c.wrappers, "+") + "+" + p
		}
		progs = append(progs, p)
	}
	parts = append(parts, fmt.Sprintf("%d simple command(s): %s", len(progs), strings.Join(progs, ", ")))
	if a.unparseable {
		parts = append(parts, "not fully parseable (conservative token matching applied)")
	}
	if a.hasSubst {
		parts = append(parts, "contains command substitution")
	}
	if a.pipeToShell {
		parts = append(parts, "pipe-to-shell: "+a.ptsWhy)
	}
	if len(a.redirects) > 0 {
		parts = append(parts, fmt.Sprintf("%d output redirect(s)", len(a.redirects)))
	}
	if a.scan {
		parts = append(parts, "token streams scanned")
	}
	return strings.Join(parts, "; ")
}

// ---------------------------------------------------------------------------
// Stage 1: managed floor

func (ev *evaluation) managedStage() {
	e := ev.e
	hit := false
	addX := func(r *crule, decision, note string, weak bool) {
		hit = true
		o := ev.ruleOutcome(r, decision, note, "managed")
		o.weak = weak
		ev.step("managed", r.id, decision, note)
		ev.floor = maxOutcome(ev.floor, o)
	}
	add := func(r *crule, decision, note string) { addX(r, decision, note, false) }
	var pfs []*pathForms
	var pathsList []string
	pathForms := func() []*pathForms {
		if pfs == nil {
			pathsList = ev.allPaths()
			for _, p := range pathsList {
				pfs = append(pfs, ev.pc.forms(ev.canon(p)))
			}
		}
		return pfs
	}
	for ri, r := range e.managed {
		if !r.tools.match(ev.subj.Tool, ev.subj.Class) {
			continue
		}
		if len(r.cmds) > 0 && ev.a != nil {
			if note, ok, weak := ev.cmdRuleMatch(&e.mIdx, ri, r); ok {
				addX(r, r.decision, note, weak)
				continue
			}
		}
		if len(r.paths) > 0 {
			forms := pathForms() // sets pathsList
			if p, ok := ev.pathRuleMatch(r, forms, pathsList); ok {
				add(r, r.decision, "path "+p+" matches "+r.id)
				continue
			}
		}
		if ev.a == nil {
			continue
		}
		switch r.id {
		case config.RulePipeToShell:
			if ev.a.pipeToShell {
				add(r, r.decision, "pipe-to-shell: "+ev.a.ptsWhy)
			}
		case config.RuleGitForcePush:
			if ok, why := ev.forcePush(); ok {
				add(r, r.decision, why)
			}
		case config.RuleDestructive:
			if d, why := ev.destructive(); d != "" {
				add(r, d, why)
			}
		case config.RuleSelfTamper:
			if d, why := ev.selfTamper(); d != "" {
				add(r, d, why)
			}
		}
	}
	if !hit {
		ev.step("managed", "", "", "no managed rule matched")
	}
}

// allPaths returns the paths managed path rules are matched against: the
// subject paths plus the operands of the restrict-only POSIX reading of a
// PowerShell or cmd line, which the subject leaves out. Managed rules only
// restrict, so that reading counts for them as it does for command rules.
func (ev *evaluation) allPaths() []string {
	a := ev.a
	if a == nil || !a.hasAlt {
		return ev.subj.Paths
	}
	out := append([]string(nil), ev.subj.Paths...)
	home := ev.pc.home
	for _, c := range a.cmds[a.altFrom:] {
		for _, op := range c.operands {
			for _, raw := range operandPaths(op, ev.cwds, home) {
				p := cleanAbs(ev.subj.Cwd, uriPath(raw), home)
				if p == "" || containsStr(out, p) {
					continue
				}
				if len(out) >= 2*maxSubjectPaths {
					return out
				}
				if _, ok := ev.raw[p]; !ok {
					ev.raw[p] = raw
				}
				out = append(out, p)
			}
		}
	}
	return out
}

func (ev *evaluation) pathRuleMatch(r *crule, pfs []*pathForms, list []string) (string, bool) {
	for i, pf := range pfs {
		matched := false
		for _, g := range r.paths {
			if g.match(pf) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		excepted := false
		for _, g := range r.except {
			if g.match(pf) {
				excepted = true
				break
			}
		}
		if !excepted {
			return list[i], true
		}
	}
	return "", false
}

// cmdRuleMatch matches a restrictive rule's command patterns against every
// simple command (argv and runner/script views) and the token streams;
// weak reports a match found only in a token stream.
func (ev *evaluation) cmdRuleMatch(idx *patIndex, ri int, r *crule) (note string, ok, weak bool) {
	a := ev.a
	for _, c := range a.cmds {
		if note, ok := matchCmdRestrictive(idx, ri, c); ok {
			return note, true, false
		}
	}
	for _, s := range a.streams {
		if note, ok := ev.matchStream(idx, ri, s); ok {
			return note, true, true
		}
	}
	return "", false, false
}

func matchCmdRestrictive(idx *patIndex, ri int, c *cmdInfo) (string, bool) {
	views := make([][]string, 0, 1+len(c.views))
	views = append(views, c.argv)
	views = append(views, c.views...)
	for vi, v := range views {
		if len(v) == 0 {
			continue
		}
		prog, dyn := strings.ToLower(v[0]), ""
		if vi == 0 && c.dynProg {
			dyn = c.progPat
		}
		args := lowerAll(v[1:])
		found := ""
		idx.candidates(prog, dyn, func(pr patRef) bool {
			if pr.rule != ri {
				return true
			}
			if pr.pat.matchRestrictive(args) {
				found = pr.pat.raw
				return false
			}
			return true
		})
		if found != "" {
			return fmt.Sprintf("command %q matches pattern %q", textutil.Truncate(strings.Join(v, " "), 160), found), true
		}
	}
	return "", false
}

func (ev *evaluation) matchStream(idx *patIndex, ri int, toks []string) (string, bool) {
	lower := lowerAll(toks)
	for i, t := range toks {
		prog := ev.e.an.norm(t)
		cands := idx.byProg[prog]
		globs := idx.globs
		if len(cands) == 0 && len(globs) == 0 {
			continue
		}
		end := i + 1 + 256
		if end > len(toks) {
			end = len(toks)
		}
		args := lower[i+1 : end]
		for _, pr := range cands {
			if pr.rule == ri && pr.pat.matchRestrictive(args) {
				return fmt.Sprintf("token stream contains %q (pattern %q)", textutil.Truncate(strings.Join(toks[i:end], " "), 160), pr.pat.raw), true
			}
		}
		for _, pr := range globs {
			if pr.rule == ri && pr.pat.progMatch(prog, "") && pr.pat.matchRestrictive(args) {
				return fmt.Sprintf("token stream matches pattern %q", pr.pat.raw), true
			}
		}
	}
	return "", false
}

func lowerAll(s []string) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = strings.ToLower(x)
	}
	return out
}

func (ev *evaluation) forcePush() (bool, string) {
	for _, c := range ev.a.cmds {
		if ok, why := gitForcePush(c); ok {
			return true, why
		}
	}
	for _, s := range ev.a.streams {
		if ok, why := streamForcePush(s, ev.e.an); ok {
			return true, why
		}
	}
	return false, ""
}

// ---------------------------------------------------------------------------
// Stage 2: path boundary

func (ev *evaluation) boundaryStage() {
	pc := ev.pc
	s := ev.subj
	readOnly := ev.prof.Sandbox == config.SandboxReadOnly
	var targets []string
	switch s.Class {
	case ClassWrite:
		if readOnly {
			ev.addFloor(outcome{decision: protocol.DecisionDeny, ruleID: config.RuleReadOnlyProfile, stage: "boundary",
				what: fmt.Sprintf("Profile %s is read-only: file modifications are not allowed", ev.profName), label: config.RuleReadOnlyProfile},
				"write tool in a read-only profile")
		}
		targets = s.WritePaths
		if len(targets) == 0 {
			ev.boundary = maxOutcome(ev.boundary, outcome{decision: protocol.DecisionAsk, ruleID: config.RuleOutsideWritable, stage: "boundary",
				what: fmt.Sprintf("The target path of %s could not be determined, so it cannot be checked against the writable roots", s.Tool), label: config.RuleOutsideWritable})
			ev.step("boundary", config.RuleOutsideWritable, protocol.DecisionAsk, "no target path in the arguments")
			return
		}
	case ClassCommand:
		if ev.a == nil {
			return
		}
		for _, o := range ev.a.outs {
			if isDeviceTarget(o.f.s) {
				continue
			}
			if o.f.dyn() {
				if ev.prof.Sandbox == config.SandboxFullAccess || readOnly {
					d := protocol.DecisionAsk
					rule := config.RuleOutsideWritable
					if readOnly {
						d, rule = protocol.DecisionDeny, config.RuleReadOnlyProfile
					}
					o2 := outcome{decision: d, ruleID: rule, stage: "boundary",
						what: fmt.Sprintf("Output is redirected to %q, which cannot be resolved statically", o.f.s), label: rule}
					if readOnly {
						ev.addFloor(o2, "dynamic redirect target in a read-only profile")
					} else {
						ev.boundary = maxOutcome(ev.boundary, o2)
						ev.step("boundary", rule, d, "dynamic redirect target "+o.f.s)
					}
				} else {
					ev.step("boundary", "", "", "dynamic redirect target "+o.f.s+" left to the OS sandbox")
				}
				continue
			}
			for _, c := range ev.cwds {
				if a := cleanAbs(c, o.f.s, pc.home); a != "" && !containsStr(targets, a) {
					targets = append(targets, a)
					if _, ok := ev.raw[a]; !ok {
						ev.raw[a] = rawAbs(c, o.f.s, pc.home)
					}
				}
				if filepath.IsAbs(o.f.s) {
					break
				}
			}
		}
		if readOnly && len(targets) > 0 {
			ev.addFloor(outcome{decision: protocol.DecisionDeny, ruleID: config.RuleReadOnlyProfile, stage: "boundary",
				what: fmt.Sprintf("Profile %s is read-only, but the command writes %s", ev.profName, targets[0]), label: config.RuleReadOnlyProfile},
				"output redirect in a read-only profile")
		}
	default:
		return
	}
	for _, t := range targets {
		cp := ev.canon(t)
		if d := pc.denyWriteHit(cp); d != "" {
			ev.addFloor(outcome{decision: protocol.DecisionDeny, ruleID: RuleDenyWrite, stage: "boundary",
				what: fmt.Sprintf("%s is protected by sandbox.deny_write (%q)", t, d), label: RuleDenyWrite},
				"deny_write "+d+" covers "+t)
			continue
		}
		if !cp.ok {
			ev.boundary = maxOutcome(ev.boundary, outcome{decision: protocol.DecisionAsk, ruleID: config.RuleOutsideWritable, stage: "boundary",
				what: fmt.Sprintf("The write target %s cannot be resolved (symlink loop)", t), label: config.RuleOutsideWritable})
			ev.step("boundary", config.RuleOutsideWritable, protocol.DecisionAsk, "unresolvable path "+t)
			continue
		}
		if pc.wt != "" && pc.ws != "" && !withinCI(pc.wt, cp.res) && !withinCI(pc.wt, cp.lex) &&
			(withinCI(pc.ws, cp.lex) || withinCI(pc.ws, cp.res) || pc.withinResolved(pc.ws, cp.res)) {
			ev.boundary = maxOutcome(ev.boundary, outcome{decision: protocol.DecisionAsk, ruleID: config.RuleWorktreeBoundary, stage: "boundary",
				what: fmt.Sprintf("This conversation works in worktree %s, but %s is in the parent workspace", pc.wt, t), label: config.RuleWorktreeBoundary})
			ev.step("boundary", config.RuleWorktreeBoundary, protocol.DecisionAsk, t+" is outside the bound worktree")
			continue
		}
		if !pc.insideWritable(cp, s.Class == ClassWrite) {
			note := t
			if cp.res != cp.lex {
				note += " (resolves to " + cp.res + ")"
			}
			where := "the writable roots"
			if s.Class == ClassWrite {
				where = "the project (workspace, worktree and sandbox.writable_roots)"
			}
			ev.boundary = maxOutcome(ev.boundary, outcome{decision: protocol.DecisionAsk, ruleID: config.RuleOutsideWritable, stage: "boundary",
				what: fmt.Sprintf("%s is outside %s", note, where), label: config.RuleOutsideWritable})
			ev.step("boundary", config.RuleOutsideWritable, protocol.DecisionAsk, note+" is outside "+where)
			continue
		}
		ev.step("boundary", "", protocol.DecisionAllow, t+" is inside the writable roots")
	}
}

// canon resolves a subject path using its raw spelling.
func (ev *evaluation) canon(p string) canonPath {
	return ev.pc.canonRaw(p, ev.raw[p])
}

func (pc *pathCtx) withinResolved(root, target string) bool {
	if r, ok := pc.resolve(root); ok {
		return withinCI(r, target)
	}
	return false
}

func (ev *evaluation) addFloor(o outcome, note string) {
	ev.floor = maxOutcome(ev.floor, o)
	ev.step(o.stage, o.ruleID, o.decision, note)
}

// ---------------------------------------------------------------------------
// Stage 3: user rules

func (ev *evaluation) userRuleApplies(r *crule) bool {
	if r.profiles != nil && !r.profiles[ev.profName] {
		return false
	}
	return r.tools.match(ev.subj.Tool, ev.subj.Class)
}

func (ev *evaluation) userStage() {
	e := ev.e
	if len(e.user) == 0 {
		return
	}
	// Line-level candidates: path-only and tool-only rules, plus restrictive
	// command rules matched through the token streams.
	var pfs []*pathForms
	list := ev.subj.Paths
	for _, p := range list {
		pfs = append(pfs, ev.pc.forms(ev.canon(p)))
	}
	var line []*crule
	for ri, r := range e.user {
		if !ev.userRuleApplies(r) {
			continue
		}
		hasCmd := len(r.cmds) > 0
		hasPath := len(r.paths) > 0
		switch {
		case !hasCmd && !hasPath:
			line = append(line, r)
		case !hasCmd && hasPath:
			if _, ok := ev.pathRuleMatch(r, pfs, list); ok {
				line = append(line, r)
			}
		case hasCmd && ev.a != nil:
			if r.rank > protocol.DecisionRank(protocol.DecisionAllow) {
				if hasPath {
					if _, ok := ev.pathRuleMatch(r, pfs, list); ok {
						line = append(line, r)
						continue
					}
				}
				for _, s := range ev.a.streams {
					if _, ok := ev.matchStream(&e.uIdx, ri, s); ok {
						line = append(line, r)
						break
					}
				}
			}
		}
	}
	if ev.a == nil {
		best := pickBest(line)
		if best != nil {
			ev.user = ev.ruleOutcome(best, best.decision, "", "user")
			ev.step("user", best.id, best.decision, "most specific matching user rule")
		}
		return
	}
	var pathOK map[*crule]bool
	pathMatch := func(r *crule) bool {
		if len(r.paths) == 0 {
			return true
		}
		if pathOK == nil {
			pathOK = map[*crule]bool{}
		}
		v, ok := pathOK[r]
		if !ok {
			_, v = ev.pathRuleMatch(r, pfs, list)
			pathOK[r] = v
		}
		return v
	}
	// A restrict-only command that repeats a real one (as the POSIX reading
	// of a PowerShell line mostly does) matches only the restrictive rules
	// the real one matches; it is left to the real one, where a more
	// specific allow rule wins as usual.
	realCmds := map[string]bool{}
	for _, c := range ev.a.cmds {
		if !c.restrictOnly {
			realCmds[matchKey(c)] = true
		}
	}
	var winners []*crule
	uncovered := 0
	for _, c := range ev.a.cmds {
		if c.restrictOnly && realCmds[matchKey(c)] {
			continue
		}
		cands := append([]*crule(nil), line...)
		for ri, r := range e.user {
			if len(r.cmds) == 0 || !ev.userRuleApplies(r) {
				continue
			}
			restrictive := r.rank > protocol.DecisionRank(protocol.DecisionAllow)
			if restrictive {
				if _, ok := matchCmdRestrictive(&e.uIdx, ri, c); ok {
					cands = append(cands, r)
				}
				continue
			}
			if c.restrictOnly || !pathMatch(r) {
				continue
			}
			if ev.allowCovers(r, c) {
				cands = append(cands, r)
			}
		}
		best := pickBest(cands)
		if best == nil {
			if !c.restrictOnly && !ev.isSafe(c) {
				uncovered++
			}
			continue
		}
		if c.restrictOnly && best.rank <= protocol.DecisionRank(protocol.DecisionAllow) {
			continue
		}
		winners = append(winners, best)
	}
	if len(winners) == 0 {
		if b := pickBest(line); b != nil && len(ev.a.cmds) == 0 {
			winners = append(winners, b)
		} else {
			return
		}
	}
	top := winners[0]
	for _, w := range winners[1:] {
		if w.rank > top.rank || (w.rank == top.rank && moreSpecific(w, top)) {
			top = w
		}
	}
	if top.rank <= protocol.DecisionRank(protocol.DecisionAllow) && uncovered > 0 {
		ev.step("user", top.id, "", fmt.Sprintf("user allow rule covers only part of the command line (%d simple command(s) not covered)", uncovered))
		return
	}
	ev.user = ev.ruleOutcome(top, top.decision, "", "user")
	ev.step("user", top.id, top.decision, "most specific matching user rule")
}

// matchKey identifies what matchCmdRestrictive sees of a command. Each view
// is "[" count ";" and each word "len:" word, so the key decodes one way:
// no word, whatever bytes it holds, can make two different commands share
// it.
func matchKey(c *cmdInfo) string {
	var b strings.Builder
	part := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	if c.dynProg {
		b.WriteByte('d')
		part(c.progPat)
	}
	for _, v := range append([][]string{c.argv}, c.views...) {
		b.WriteByte('[')
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(';')
		for _, w := range v {
			part(w)
		}
	}
	return b.String()
}

func pickBest(cands []*crule) *crule {
	var best *crule
	for _, r := range cands {
		if best == nil || moreSpecific(r, best) {
			best = r
		}
	}
	return best
}

// allowCovers reports whether a user allow rule's command patterns cover a
// simple command: strict positional prefix, never for dynamic or
// privileged commands, and dangerous flags only when the pattern names them.
func (ev *evaluation) allowCovers(r *crule, c *cmdInfo) bool {
	if c.dynProg || c.privileged || c.dynamic {
		return false
	}
	prog := c.prog()
	args := c.argv[1:]
	for _, p := range r.cmds {
		if !p.progMatch(prog, "") || !p.matchAllow(args) {
			continue
		}
		ok := true
		for _, m := range c.unsafe {
			if m.token == ">" {
				continue // writes are judged by the path boundary
			}
			if !p.containsToken(m.token) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// isSafe: the command matches cfg.SafeCommands and has no dangerous marks.
func (ev *evaluation) isSafe(c *cmdInfo) bool {
	if c.dynProg || c.dynamic || c.privileged || len(c.unsafe) > 0 || len(c.env) > 0 && hasExecEnv(c) {
		return false
	}
	prog := c.prog()
	args := c.argv[1:]
	if neutralBuiltins[prog] && c.dialect == dialectPOSIX {
		return true
	}
	safe := false
	ev.e.safeIdx.candidates(prog, "", func(pr patRef) bool {
		if pr.pat.matchAllow(args) {
			safe = true
			return false
		}
		return true
	})
	return safe
}

// neutralBuiltins change only the shell's own state.
var neutralBuiltins = set("cd", "pushd", "popd", "dirs", "true", "false", ":", "test", "[", "[[", "exit", "wait", "set",
	"shopt", "pwd", "shift", "return", "break", "continue")

func hasExecEnv(c *cmdInfo) bool {
	for _, e := range c.env {
		if execEnvVar(strings.ToUpper(e.name)) {
			return true
		}
	}
	return false
}

// lineSafe reports whether every command of the line is safe.
func (ev *evaluation) lineSafe() (bool, string) {
	a := ev.a
	if a == nil {
		return false, "no command"
	}
	if a.unparseable {
		return false, "the command line could not be fully parsed"
	}
	if a.hasSubst {
		return false, "the command line uses command substitution"
	}
	if a.hasFuncs {
		return false, "the command line defines functions or aliases"
	}
	if a.xargs {
		return false, "the command line runs commands through xargs/parallel"
	}
	if len(a.execEnv) > 0 {
		return false, "the command line sets " + a.execEnv[0] + ", which changes what programs run"
	}
	n := 0
	for _, c := range a.cmds {
		if c.restrictOnly {
			continue
		}
		n++
		if !ev.isSafe(c) {
			if len(c.unsafe) > 0 {
				return false, c.prog() + ": " + c.unsafe[0].why
			}
			if c.dynProg {
				return false, "the program name is computed at run time"
			}
			if c.dynamic {
				return false, c.prog() + " has arguments that cannot be resolved statically"
			}
			return false, c.prog() + " is not in safe_commands"
		}
	}
	if n == 0 {
		return false, "no command"
	}
	return true, ""
}

// ---------------------------------------------------------------------------
// Stage 4: profile defaults

func (ev *evaluation) defaultStage() {
	p := ev.prof
	s := ev.subj
	allow := outcome{decision: protocol.DecisionAllow, ruleID: config.RuleDefault, stage: "default"}
	if s.Class != ClassCommand {
		allow.what = fmt.Sprintf("%s tools are allowed by default in profile %s", s.Class, ev.profName)
		ev.def = allow
		ev.step("default", config.RuleDefault, protocol.DecisionAllow, string(s.Class)+" tool")
		return
	}
	if p.Sandbox == config.SandboxFullAccess {
		allow.what = fmt.Sprintf("Profile %s runs commands with full access", ev.profName)
		ev.def = allow
		ev.step("default", config.RuleDefault, protocol.DecisionAllow, "full-access sandbox: unwrapped")
		return
	}
	safe, why := ev.lineSafe()
	esc := ev.req.Escalation
	bypass := s.Bypass && !ev.input
	if ev.input {
		esc = nil
	}
	switch p.Approval {
	case config.ApprovalUntrusted:
		if safe {
			allow.what = "All commands are in safe_commands"
			ev.def = allow
			ev.step("default", config.RuleDefault, protocol.DecisionAllow, "safe command (untrusted mode)")
		} else {
			ev.def = outcome{decision: protocol.DecisionAsk, ruleID: config.RuleDefault, stage: "default",
				what: fmt.Sprintf("Profile %s only runs safe commands unattended (%s)", ev.profName, why)}
			ev.step("default", config.RuleDefault, protocol.DecisionAsk, "not safe: "+why)
		}
		if bypass {
			ev.unsbx = true
			ev.addFloor(outcome{decision: protocol.DecisionForceAsk, ruleID: config.RuleSandboxBypass, stage: "default",
				what: fmt.Sprintf("The agent asked to run outside the OS sandbox (BypassSandbox) in profile %s", ev.profName), label: config.RuleSandboxBypass},
				"BypassSandbox in untrusted mode")
		}
		if esc != nil {
			ev.unsbx = true
			ev.addFloor(outcome{decision: protocol.DecisionForceAsk, ruleID: config.RuleEscalation, stage: "default",
				what: escalationReason(esc) + "; an unsandboxed retry needs explicit approval", label: config.RuleEscalation},
				"pending sandbox escalation in untrusted mode")
		}
	default: // on-failure, on-request, never
		allow.what = fmt.Sprintf("Profile %s runs commands inside the OS sandbox", ev.profName)
		ev.def = allow
		ev.step("default", config.RuleDefault, protocol.DecisionAllow, p.Approval+": run sandboxed")
		if bypass {
			ev.unsbx = true
			d := protocol.DecisionAsk
			ev.addFloor(outcome{decision: d, ruleID: config.RuleSandboxBypass, stage: "default",
				what: "The agent asked to run outside the OS sandbox (BypassSandbox)", label: config.RuleSandboxBypass},
				"BypassSandbox requested")
		}
		if esc != nil {
			ev.unsbx = true
			ev.addFloor(outcome{decision: protocol.DecisionAsk, ruleID: config.RuleEscalation, stage: "default",
				what: escalationReason(esc) + "; it can be retried once without the sandbox", label: config.RuleEscalation},
				"pending sandbox escalation")
		}
	}
}

func escalationReason(esc *Escalation) string {
	kind := esc.Kind
	if kind == "" {
		kind = "unknown"
	}
	var what string
	switch kind {
	case "fs_write":
		what = "a file write was blocked"
	case "fs_read":
		what = "a file read was blocked"
	case "network":
		what = "network access was blocked"
	default:
		what = "the command failed"
	}
	s := "The previous sandboxed run of this command failed: " + what
	if esc.Detail != "" {
		s += " (" + textutil.Truncate(esc.Detail, 160) + ")"
	}
	return s
}

// ---------------------------------------------------------------------------
// Combination

func (ev *evaluation) combine(res *Result) {
	p := ev.prof
	base := ev.user
	if base.decision == "" {
		base = maxOutcome(ev.def, ev.boundary)
	} else if ev.boundary.decision != "" && base.rank() < ev.boundary.rank() {
		ev.step("user", base.ruleID, base.decision, "user rule overrides the path boundary ("+ev.boundary.ruleID+")")
	}
	final := base
	if ev.floor.rank() >= final.rank() && ev.floor.decision != "" {
		final = ev.floor
	}
	isCmd := ev.subj.Class == ClassCommand && !ev.input
	unsbx := ev.unsbx && (final.decision == protocol.DecisionAsk || final.decision == protocol.DecisionForceAsk) && p.Sandbox != config.SandboxFullAccess
	wrap := false
	if isCmd && p.Sandbox != config.SandboxFullAccess && !unsbx {
		switch final.decision {
		case protocol.DecisionAllow:
			wrap = true
		case protocol.DecisionAsk, protocol.DecisionForceAsk:
			wrap = p.WrapOnAsk
		}
	}
	if wrap && !ev.req.SandboxAvailable {
		d := protocol.DecisionAsk
		mode := "fails open"
		if p.FailMode == config.FailClosed {
			d = protocol.DecisionDeny
			mode = "fails closed"
		}
		o := outcome{decision: d, ruleID: RuleSandboxUnavailable, stage: "sandbox",
			what: fmt.Sprintf("OS sandbox unavailable on this machine and profile %s %s", ev.profName, mode), label: RuleSandboxUnavailable}
		if o.rank() > final.rank() {
			final = o
		} else if final.decision != protocol.DecisionDeny {
			final.detail = strings.TrimSpace(final.detail + " The OS sandbox is unavailable, so it runs unsandboxed after approval.")
		}
		wrap = false
		ev.step("sandbox", RuleSandboxUnavailable, d, "OS sandbox unavailable; profile "+mode)
	}
	neverMapped := false
	if p.Approval == config.ApprovalNever && (final.decision == protocol.DecisionAsk || final.decision == protocol.DecisionForceAsk) {
		ev.step("final", final.ruleID, protocol.DecisionDeny, "approval mode never: "+final.decision+" becomes deny")
		final.decision = protocol.DecisionDeny
		neverMapped = true
	}
	if final.decision == protocol.DecisionDeny {
		wrap, unsbx = false, false
	}
	if final.decision == "" {
		final = outcome{decision: protocol.DecisionAllow, ruleID: config.RuleDefault, what: "Allowed by default"}
	}
	res.Decision = final.decision
	res.RuleID = final.ruleID
	res.Reason = final.render(final.decision, ev.profName, neverMapped)
	res.Wrap = wrap
	res.Unsandboxed = unsbx
	res.Network = res.Network || unsbx
	ev.step("final", final.ruleID, final.decision, fmt.Sprintf("wrap=%t unsandboxed=%t", wrap, unsbx))
	res.Trace = ev.trace
}

// ruleOutcome builds the outcome of a matched rule.
func (ev *evaluation) ruleOutcome(r *crule, decision, note, stage string) outcome {
	what := r.reason
	if r.managed {
		if s, ok := managedSentences[r.id]; ok {
			what = s
		}
	}
	if what == "" {
		what = r.desc
	}
	if what == "" {
		what = "This call matches rule " + r.id
	}
	kind := "user rule "
	if r.managed {
		kind = "managed rule "
	}
	o := outcome{decision: decision, ruleID: r.id, what: what, label: kind + r.id, stage: stage}
	if note != "" {
		o.detail = "Detail: " + textutil.Truncate(note, 200)
	}
	return o
}

var managedSentences = map[string]string{
	config.RuleGitForcePush: "Force push to a remote rewrites shared history",
	config.RuleProdDeploy:   "This deploys or changes live infrastructure",
	config.RuleDBMigration:  "This runs a database migration that may be irreversible",
	config.RuleSecretRead:   "This touches a credentials file; secrets must not reach the model unreviewed",
	config.RuleDestructive:  "This command can destroy the system or the home directory",
	config.RulePipeToShell:  "This executes code downloaded from the network or piped into an interpreter",
	config.RuleSelfTamper:   "This modifies or disables agy-x itself or its shadow history",
	config.RulePublish:      "Publishing a package or release is public and irreversible",
}
