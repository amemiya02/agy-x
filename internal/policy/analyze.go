package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/syntax"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/paths"
)

// Analysis is the flattened, wrapper-free view of a shell command line.
type Analysis struct {
	Commands        []SimpleCommand
	Redirects       []Redirect // output redirections (>, >>, &>, >|, tee targets)
	PipeToShell     bool       // ... | sh/bash/zsh/python/node/pwsh, curl ... | sudo bash, etc.
	HasSubstitution bool       // $(...), `...`, <(...)
	Unparseable     bool
}

// SimpleCommand is one program invocation after unwrapping.
type SimpleCommand struct {
	Argv     []string // unwrapped; Argv[0] is the basename of the program, aliases mapped via config.Executables
	Wrappers []string // e.g. ["sudo", "env"]
	Dynamic  bool     // argv contains expansions that cannot be resolved statically ($VAR, globs in program position)
}

// Redirect is one output redirection target.
type Redirect struct{ Op, Target string }

type dialect uint8

const (
	dialectPOSIX dialect = iota
	dialectPowerShell
	dialectCmd
)

const (
	maxNestDepth   = 8
	maxCommands    = 2048
	maxOperands    = 256
	maxScanTexts   = 16
	subPlaceholder = "$__AGYX_SUBST"
)

// analyzer holds the static inputs of command analysis.
type analyzer struct {
	aliases map[string]string
	home    string
	known   map[string]string // statically known variables
	primary dialect
}

func newAnalyzer(executables map[string]string, windowsShell string) *analyzer {
	an := &analyzer{aliases: map[string]string{}, known: map[string]string{}}
	for k, v := range executables {
		k = progBase(k)
		v = progBase(v)
		if k != "" && v != "" {
			an.aliases[k] = v
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		an.home = filepath.Clean(h)
		an.known["HOME"] = an.home
		an.known["USERPROFILE"] = an.home
	}
	if t := paths.ExpandVars("$TMPDIR"); t != "" && filepath.IsAbs(t) {
		an.known["TMPDIR"] = filepath.Clean(t)
		an.known["TEMP"] = filepath.Clean(t)
		an.known["TMP"] = filepath.Clean(t)
	}
	if runtime.GOOS == "windows" {
		if strings.EqualFold(windowsShell, "cmd") {
			an.primary = dialectCmd
		} else {
			an.primary = dialectPowerShell
		}
	}
	return an
}

func (an *analyzer) norm(s string) string { return normProg(s, an.aliases) }

var defaultAnalyzerState struct {
	once sync.Once
	an   *analyzer
}

// defaultAnalyzer uses the built-in configuration's executables aliases.
func defaultAnalyzer() *analyzer {
	defaultAnalyzerState.once.Do(func() {
		cfg := config.Defaults()
		defaultAnalyzerState.an = newAnalyzer(cfg.Executables, cfg.Sandbox.WindowsShell)
	})
	return defaultAnalyzerState.an
}

// Analyze parses a shell command line and flattens it into simple commands.
// See the package documentation for the unwrapping rules.
func Analyze(line string) Analysis { return defaultAnalyzer().analyze(line).public() }

type operand struct {
	s     string
	glob  bool
	dyn   bool
	worst string // for dynamic operands: the value with unresolved parts empty
}

type unsafeMark struct{ token, why string }

type envAssign struct {
	name, value string
	dyn         bool
}

type outTarget struct {
	op string
	f  wfield
}

// cmdInfo is the internal, richer form of a SimpleCommand.
type cmdInfo struct {
	argv         []string
	fields       []wfield // aligned with argv (fields[0] is the raw program word)
	rawProg      string
	progPat      string // lowercase glob for a dynamic program position ("" when static)
	wrappers     []string
	views        [][]string // extra argv views for restrictive matching only
	env          []envAssign
	dynamic      bool
	dynProg      bool
	privileged   bool
	restrictOnly bool
	pipeIn       bool
	nameOnly     bool
	unsafe       []unsafeMark
	operands     []operand
	readsStdin   bool
	stdinDL      bool
	stdinFile    []string // files or streams redirected into stdin
	script       string
	scriptDL     bool
	codeDL       bool
	outTargets   []string
	dialect      dialect
	gitForceCfg  string // non-empty when configuration implies a forced/mirror push
}

func (c *cmdInfo) prog() string {
	if len(c.argv) == 0 {
		return ""
	}
	return c.argv[0]
}

func (c *cmdInfo) addUnsafe(token, why string) {
	c.unsafe = append(c.unsafe, unsafeMark{token: token, why: why})
}

// analysis is the internal result of analyzing one command line.
type analysis struct {
	line        string
	cmds        []*cmdInfo
	redirects   []Redirect
	outs        []outTarget
	inputs      []operand
	hasSubst    bool
	unparseable bool
	hasFuncs    bool
	execEnv     []string
	forkBomb    bool
	pipeToShell bool
	ptsWhy      string
	scan        bool
	scanTexts   []string
	codeTexts   []string
	cdTargets   []operand
	downloads   map[string]bool
	downloader  bool
	xargs       bool // commands run through xargs/parallel
	streams     [][]string
	codeTokens  []string
	// altFrom indexes the first command of the restrict-only POSIX reading
	// of a PowerShell or cmd line; hasAlt reports that reading.
	altFrom int
	hasAlt  bool
}

func (a *analysis) public() Analysis {
	out := Analysis{
		Redirects:       append([]Redirect(nil), a.redirects...),
		PipeToShell:     a.pipeToShell,
		HasSubstitution: a.hasSubst,
		Unparseable:     a.unparseable,
	}
	for _, c := range a.cmds {
		if c.restrictOnly {
			continue
		}
		out.Commands = append(out.Commands, SimpleCommand{
			Argv:     append([]string(nil), c.argv...),
			Wrappers: append([]string(nil), c.wrappers...),
			Dynamic:  c.dynamic || c.dynProg,
		})
	}
	return out
}

func (a *analysis) markPTS(why string) {
	if !a.pipeToShell {
		a.pipeToShell = true
		a.ptsWhy = why
	}
}

func (a *analysis) addScan(text string) {
	a.scan = true
	if text == "" || len(a.scanTexts) >= maxScanTexts {
		return
	}
	for _, t := range a.scanTexts {
		if t == text {
			return
		}
	}
	a.scanTexts = append(a.scanTexts, text)
}

var parserPool = sync.Pool{New: func() any { return syntax.NewParser(syntax.KeepComments(false), syntax.Variant(syntax.LangBash)) }}

func parsePOSIX(code string) (f *syntax.File, err error) {
	p := parserPool.Get().(*syntax.Parser)
	defer func() {
		if r := recover(); r != nil {
			f, err = nil, errParserPanic
			return
		}
		parserPool.Put(p)
	}()
	return p.Parse(strings.NewReader(code), "")
}

type parserPanic struct{}

func (parserPanic) Error() string { return "shell parser panicked" }

var errParserPanic error = parserPanic{}

// normalizeLine removes bytes that no shell treats as part of a command.
func normalizeLine(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	if strings.Contains(s, "\r\n") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	return s
}

func (an *analyzer) analyze(line string) (a *analysis) {
	line = normalizeLine(line)
	a = &analysis{line: line, downloads: map[string]bool{}}
	defer func() {
		if r := recover(); r != nil {
			// A bug in the analyzer must never make a command look safe.
			a.unparseable = true
			a.addScan(line)
			a.finalize(an)
		}
	}()
	w := newWalker(an, a)
	w.parseAndWalk(line, ctx{dialect: an.primary}, an.primary)
	if an.primary != dialectPOSIX {
		// Git Bash / WSL users run POSIX syntax on Windows too: match
		// restrictive rules against that reading as well.
		if f, err := parsePOSIX(line); err == nil {
			a.altFrom, a.hasAlt = len(a.cmds), true
			w2 := newWalker(an, a)
			w2.stmts(f.Stmts, ctx{dialect: dialectPOSIX, restrictOnly: true})
		}
	}
	a.finalize(an)
	return a
}

type ctx struct {
	wrappers     []string
	pipeIn       bool
	inPipe       bool
	background   bool
	restrictOnly bool
	stdinText    string
	hasStdinText bool
	stdinFields  []wfield
	outTargets   []string
	dialect      dialect
}

func (c ctx) withWrapper(w ...string) ctx {
	c.wrappers = append(append([]string(nil), c.wrappers...), w...)
	return c
}

// child returns the context for commands that do not inherit this
// statement's stdin or redirections (substitutions, nested code).
func (c ctx) child() ctx {
	return ctx{wrappers: c.wrappers, restrictOnly: c.restrictOnly, dialect: c.dialect}
}

type gitKV struct{ k, v string }

type walker struct {
	an        *analyzer
	a         *analysis
	vars      map[string]string
	ambiguous map[string]bool
	funcs     map[string]*syntax.Stmt
	aliases   map[string]string
	callStack []string
	posArgs   []string
	posKnown  bool
	scope     int
	depth     int
	gitEnv    []gitKV
}

func newWalker(an *analyzer, a *analysis) *walker {
	return &walker{
		an: an, a: a,
		vars:      map[string]string{},
		ambiguous: map[string]bool{},
		funcs:     map[string]*syntax.Stmt{},
		aliases:   map[string]string{},
	}
}

func (w *walker) sub() *walker {
	s := &walker{
		an: w.an, a: w.a,
		vars:      make(map[string]string, len(w.vars)),
		ambiguous: make(map[string]bool, len(w.ambiguous)),
		funcs:     w.funcs,
		aliases:   w.aliases,
		callStack: w.callStack,
		depth:     w.depth + 1,
		gitEnv:    w.gitEnv,
	}
	for k, v := range w.vars {
		s.vars[k] = v
	}
	for k, v := range w.ambiguous {
		s.ambiguous[k] = v
	}
	return s
}

// parseAndWalk analyzes code in the given dialect, falling back to the
// conservative tokenizer when POSIX parsing fails.
func (w *walker) parseAndWalk(code string, c ctx, d dialect) {
	if d == dialectPOSIX {
		f, err := parsePOSIX(code)
		if err == nil {
			w.stmts(f.Stmts, c)
			return
		}
		w.a.unparseable = true
	}
	w.a.addScan(code)
	w.tokenWalk(code, c, d)
}

// nestedCode analyzes a code string embedded in an argument (sh -c, eval,
// cmd /c, powershell -Command, git aliases, ...).
func (w *walker) nestedCode(code wfield, c ctx, d dialect) {
	if code.download {
		w.a.markPTS("executes code produced by a network download")
	}
	if code.dyn() {
		w.a.addScan(code.s)
	}
	if strings.TrimSpace(code.s) == "" {
		return
	}
	if w.depth >= maxNestDepth {
		w.a.unparseable = true
		w.a.addScan(code.s)
		return
	}
	w.sub().parseAndWalk(code.s, c, d)
}

func (w *walker) stmts(list []*syntax.Stmt, c ctx) {
	for _, s := range list {
		w.stmt(s, c)
	}
}

type stmtIO struct {
	outs         []string
	stdinText    string
	hasStdinText bool
	stdinFields  []wfield
}

func (w *walker) stmt(s *syntax.Stmt, c ctx) {
	if s == nil {
		return
	}
	var io stmtIO
	for _, r := range s.Redirs {
		w.redirect(r, c, &io)
	}
	c2 := c
	if len(io.outs) > 0 {
		c2.outTargets = append(append([]string(nil), c.outTargets...), io.outs...)
	}
	if io.hasStdinText {
		c2.stdinText, c2.hasStdinText = io.stdinText, true
	}
	if io.stdinFields != nil {
		c2.stdinFields = io.stdinFields
	}
	if s.Background || s.Coprocess {
		c2.background = true
	}
	w.command(s.Cmd, c2)
}

func (w *walker) addOutput(op string, f wfield) {
	w.a.redirects = append(w.a.redirects, Redirect{Op: op, Target: f.s})
	w.a.outs = append(w.a.outs, outTarget{op: op, f: f})
}

func (w *walker) redirect(r *syntax.Redirect, c ctx, io *stmtIO) {
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc:
		if r.Hdoc != nil {
			io.stdinText = w.heredocText(r, c)
			io.hasStdinText = true
		}
		return
	case syntax.WordHdoc:
		f := w.wordValue(r.Word, c)
		io.stdinText, io.hasStdinText = f.s, true
		if f.download {
			io.stdinFields = []wfield{f}
		}
		return
	case syntax.DplIn:
		fs := w.word(r.Word, c)
		if len(fs) == 1 && (allDigits(fs[0].s) || fs[0].s == "-") {
			return
		}
		for _, f := range fs {
			w.a.inputs = append(w.a.inputs, operand{s: f.s, glob: f.hasGlob(), dyn: f.dyn()})
		}
		io.stdinFields = fs
		return
	case syntax.RdrIn:
		fs := w.word(r.Word, c)
		for _, f := range fs {
			w.a.inputs = append(w.a.inputs, operand{s: f.s, glob: f.hasGlob(), dyn: f.dyn()})
		}
		io.stdinFields = fs
		return
	}
	op := r.Op.String()
	if r.N != nil && r.N.Value != "" {
		op = r.N.Value + op
	}
	fs := w.word(r.Word, c)
	if r.Op == syntax.DplOut {
		if len(fs) == 1 && (allDigits(fs[0].s) || fs[0].s == "-") {
			return
		}
		op = ">&"
	}
	if r.Op == syntax.RdrInOut {
		for _, f := range fs {
			w.a.inputs = append(w.a.inputs, operand{s: f.s, glob: f.hasGlob(), dyn: f.dyn()})
		}
	}
	for _, f := range fs {
		w.addOutput(op, f)
		io.outs = append(io.outs, f.s)
	}
}

func (w *walker) heredocText(r *syntax.Redirect, c ctx) string {
	quotedDelim := false
	if r.Word != nil {
		for _, p := range r.Word.Parts {
			switch x := p.(type) {
			case *syntax.SglQuoted, *syntax.DblQuoted:
				quotedDelim = true
			case *syntax.Lit:
				if strings.Contains(x.Value, `\`) {
					quotedDelim = true
				}
			}
		}
	}
	var fb fbuilder
	if quotedDelim {
		for _, p := range r.Hdoc.Parts {
			if l, ok := p.(*syntax.Lit); ok {
				fb.add(l.Value, mQuoted)
			}
		}
	} else {
		w.wordParts(&fb, r.Hdoc.Parts, true, c)
	}
	return string(stripEmpty(fb.b, fb.m))
}

func stripEmpty(b, m []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := range b {
		if m[i]&mEmpty == 0 {
			out = append(out, b[i])
		}
	}
	return out
}

func (w *walker) command(cmd syntax.Command, c ctx) {
	switch x := cmd.(type) {
	case nil:
		// Redirect-only statement such as "> file" or "< .env".
	case *syntax.CallExpr:
		w.call(x, c)
	case *syntax.BinaryCmd:
		if x.Op == syntax.Pipe || x.Op == syntax.PipeAll {
			w.scope++
			cx := c
			cx.inPipe = true
			w.stmt(x.X, cx)
			cy := cx
			cy.pipeIn = true
			cy.stdinText, cy.hasStdinText, cy.stdinFields = "", false, nil
			w.stmt(x.Y, cy)
			w.scope--
			return
		}
		w.stmt(x.X, c)
		w.scope++
		w.stmt(x.Y, c)
		w.scope--
	case *syntax.Subshell:
		w.scope++
		w.stmts(x.Stmts, c)
		w.scope--
	case *syntax.Block:
		w.scope++
		w.stmts(x.Stmts, c)
		w.scope--
	case *syntax.IfClause:
		w.scope++
		for cl := x; cl != nil; cl = cl.Else {
			w.stmts(cl.Cond, c)
			w.stmts(cl.Then, c)
		}
		w.scope--
	case *syntax.WhileClause:
		w.scope++
		w.stmts(x.Cond, c)
		w.stmts(x.Do, c)
		w.scope--
	case *syntax.ForClause:
		w.scope++
		switch l := x.Loop.(type) {
		case *syntax.WordIter:
			for _, it := range l.Items {
				w.word(it, c)
			}
			if l.Name != nil {
				w.setAmbiguous(l.Name.Value)
			}
			for _, n := range l.Names {
				w.setAmbiguous(n.Value)
			}
		case *syntax.CStyleLoop:
			w.walkSubst(l.Init, c)
			w.walkSubst(l.Cond, c)
			w.walkSubst(l.Post, c)
		}
		w.stmts(x.Do, c)
		w.scope--
	case *syntax.CaseClause:
		w.word(x.Word, c)
		w.scope++
		for _, it := range x.Items {
			for _, p := range it.Patterns {
				w.word(p, c)
			}
			w.stmts(it.Stmts, c)
		}
		w.scope--
	case *syntax.FuncDecl:
		w.funcDecl(x, c)
	case *syntax.ArithmCmd:
		w.walkSubst(x.X, c)
	case *syntax.TestClause:
		w.walkSubst(x.X, c)
	case *syntax.DeclClause:
		w.decl(x, c)
	case *syntax.LetClause:
		for _, e := range x.Exprs {
			w.walkSubst(e, c)
		}
	case *syntax.TimeClause:
		w.stmt(x.Stmt, c.withWrapper("time"))
	case *syntax.CoprocClause:
		w.scope++
		w.stmt(x.Stmt, c)
		w.scope--
	case *syntax.TestDecl:
		w.scope++
		w.word(x.Description, c)
		w.stmt(x.Body, c)
		w.scope--
	case *syntax.RepeatClause:
		w.scope++
		w.word(x.Count, c)
		w.stmts(x.Do, c)
		w.scope--
	case *syntax.TryClause:
		w.scope++
		if x.Try != nil {
			w.stmts(x.Try.Stmts, c)
		}
		if x.Always != nil {
			w.stmts(x.Always.Stmts, c)
		}
		w.scope--
	default:
		// A node kind this build does not know: never treat it as safe.
		w.a.unparseable = true
		w.a.addScan(w.a.line)
	}
}

func (w *walker) setAmbiguous(name string) {
	w.ambiguous[name] = true
	delete(w.vars, name)
}

func (w *walker) call(x *syntax.CallExpr, c ctx) {
	if len(x.Args) == 0 {
		for _, as := range x.Assigns {
			w.assign(as, c, true)
		}
		return
	}
	var env []envAssign
	for _, as := range x.Assigns {
		env = append(env, w.assign(as, c, false))
	}
	var fs []wfield
	for _, wd := range x.Args {
		fs = append(fs, w.word(wd, c)...)
		if len(fs) > maxFields {
			break
		}
	}
	w.emit(fs, c, env)
}

func (w *walker) assign(as *syntax.Assign, c ctx, stmtLevel bool) envAssign {
	if as == nil {
		return envAssign{}
	}
	name := ""
	if as.Name != nil {
		name = as.Name.Value
	}
	var val wfield
	dyn := false
	if as.Value != nil {
		val = w.wordValue(as.Value, c)
		dyn = val.dyn()
	}
	if as.Array != nil {
		dyn = true
		for _, el := range as.Array.Elems {
			if el.Value != nil {
				w.word(el.Value, c)
			}
			if el.Index != nil {
				w.walkSubst(el.Index, c)
			}
		}
	}
	if as.Index != nil {
		dyn = true
		w.walkSubst(as.Index, c)
	}
	if name == "" {
		return envAssign{}
	}
	if stmtLevel {
		if as.Append || dyn || as.Array != nil || as.Naked || w.scope > 0 || w.ambiguous[name] {
			if !as.Naked {
				w.setAmbiguous(name)
			}
		} else {
			w.vars[name] = val.s
		}
	}
	w.checkExecEnv(name, val, c)
	return envAssign{name: name, value: val.s, dyn: dyn}
}

func (w *walker) decl(x *syntax.DeclClause, c ctx) {
	for _, as := range x.Assigns {
		w.assign(as, c, false)
	}
	for _, as := range x.Args {
		if as.Naked {
			if as.Value != nil {
				w.word(as.Value, c)
			}
			continue
		}
		w.assign(as, c, true)
	}
}

func (w *walker) funcDecl(x *syntax.FuncDecl, c ctx) {
	w.a.hasFuncs = true
	w.a.addScan(w.a.line)
	var names []string
	if x.Name != nil {
		names = append(names, x.Name.Value)
	}
	for _, n := range x.Names {
		names = append(names, n.Value)
	}
	for _, n := range names {
		w.funcs[n] = x.Body
	}
	// The body is potentially executed: analyze it once with unknown arguments.
	saved, savedKnown := w.posArgs, w.posKnown
	w.posArgs, w.posKnown = nil, false
	w.callStack = append(w.callStack, names...)
	w.scope++
	w.stmt(x.Body, c.child())
	w.scope--
	w.callStack = w.callStack[:len(w.callStack)-len(names)]
	w.posArgs, w.posKnown = saved, savedKnown
}

// word expands a shell word into fields.
func (w *walker) word(word *syntax.Word, c ctx) []wfield {
	if word == nil {
		return nil
	}
	var fb fbuilder
	w.wordParts(&fb, word.Parts, false, c)
	return fb.fields(w.an.home, true)
}

// wordValue expands a word without field splitting or brace expansion
// (assignment values, here-strings).
func (w *walker) wordValue(word *syntax.Word, c ctx) wfield {
	if word == nil {
		return wfield{}
	}
	var fb fbuilder
	w.wordParts(&fb, word.Parts, false, c)
	rf := rawField{b: fb.b, m: fb.m}
	f := rf.finish(w.an.home)
	f.download = fb.download
	return f
}

func (w *walker) wordParts(fb *fbuilder, parts []syntax.WordPart, quoted bool, c ctx) {
	for _, p := range parts {
		switch x := p.(type) {
		case *syntax.Lit:
			if quoted {
				fb.add(unescapeDq(x.Value), mQuoted)
			} else {
				addUnquotedLit(fb, x.Value)
			}
		case *syntax.SglQuoted:
			v := x.Value
			if x.Dollar {
				v = decodeANSIC(v)
			}
			if v == "" {
				fb.addEmptyQuoted()
			}
			fb.add(v, mQuoted)
		case *syntax.DblQuoted:
			if len(x.Parts) == 0 {
				fb.addEmptyQuoted()
			}
			w.wordParts(fb, x.Parts, true, c)
		case *syntax.ParamExp:
			w.paramExp(fb, x, quoted, c)
		case *syntax.CmdSubst:
			if w.subst(x.Stmts, c) {
				fb.download = true
			}
			fb.addDyn(subPlaceholder)
		case *syntax.ArithmExp:
			w.walkSubst(x.X, c)
			fb.addDyn(subPlaceholder)
		case *syntax.ProcSubst:
			if w.subst(x.Stmts, c) {
				fb.download = true
			}
			fb.add("/dev/fd/63", mDyn|mAlt)
		case *syntax.ExtGlob:
			fb.add("*", mLit)
		default:
			fb.addDyn(subPlaceholder)
		}
	}
}

func addUnquotedLit(fb *fbuilder, s string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			if i+1 < len(s) {
				if s[i+1] != '\n' {
					fb.addByte(s[i+1], mQuoted)
				}
				i++
			}
			continue
		}
		fb.addByte(s[i], mLit)
	}
}

// subst analyzes the statements of a command or process substitution and
// reports whether they download from the network.
func (w *walker) subst(list []*syntax.Stmt, c ctx) bool {
	w.a.hasSubst = true
	before := len(w.a.cmds)
	w.scope++
	w.stmts(list, c.child())
	w.scope--
	return w.downloaderSince(before)
}

func (w *walker) downloaderSince(before int) bool {
	for _, cmd := range w.a.cmds[before:] {
		if downloaderProgs[cmd.prog()] {
			return true
		}
	}
	return false
}

// walkSubst finds substitutions inside arithmetic and test expressions.
func (w *walker) walkSubst(n syntax.Node, c ctx) {
	if n == nil {
		return
	}
	syntax.Walk(n, func(node syntax.Node) bool {
		switch x := node.(type) {
		case *syntax.CmdSubst:
			w.subst(x.Stmts, c)
			return false
		case *syntax.ProcSubst:
			w.subst(x.Stmts, c)
			return false
		}
		return true
	})
}

func (w *walker) lookup(name string) (string, bool) {
	if w.ambiguous[name] || strings.HasPrefix(name, "__AGYX") {
		return "", false
	}
	if v, ok := w.vars[name]; ok {
		return v, true
	}
	if v, ok := w.an.known[name]; ok {
		return v, true
	}
	return "", false
}

func (w *walker) paramExp(fb *fbuilder, x *syntax.ParamExp, quoted bool, c ctx) {
	// Substitutions nested in operators still run.
	if x.Exp != nil && x.Exp.Word != nil {
		var tmp fbuilder
		w.wordParts(&tmp, x.Exp.Word.Parts, quoted, c)
		if tmp.download {
			fb.download = true
		}
	}
	if x.Repl != nil {
		var tmp fbuilder
		if x.Repl.Orig != nil {
			w.wordParts(&tmp, x.Repl.Orig.Parts, quoted, c)
		}
		if x.Repl.With != nil {
			w.wordParts(&tmp, x.Repl.With.Parts, quoted, c)
		}
	}
	if x.Slice != nil {
		w.walkSubst(x.Slice.Offset, c)
		w.walkSubst(x.Slice.Length, c)
	}
	if x.Index != nil {
		w.walkSubst(x.Index, c)
	}
	if x.Param == nil {
		fb.addDyn(subPlaceholder)
		return
	}
	name := x.Param.Value
	plain := x.Flags == nil && !x.Excl && !x.Length && !x.Width && !x.IsSet && x.NestedParam == nil &&
		x.Index == nil && len(x.Subscripts) == 0 && len(x.Modifiers) == 0 && x.Slice == nil &&
		x.Repl == nil && x.Names == 0 && x.Split == syntax.OptUnset && x.GlobSubst == syntax.OptUnset &&
		x.RcExpand == syntax.OptUnset
	placeholder := "$" + name
	if name == "@" || name == "*" {
		if plain && x.Exp == nil && w.posKnown {
			for i, a := range w.posArgs {
				if i > 0 {
					if quoted && name == "@" {
						fb.addByte(0, mBreak)
					} else if quoted {
						fb.addByte(' ', mQuoted)
					} else {
						fb.addByte(' ', mExp)
					}
				}
				if quoted {
					fb.add(a, mQuoted)
				} else {
					fb.add(a, mExp)
				}
			}
			return
		}
		fb.addDyn(placeholder)
		return
	}
	if n := len(name); n > 0 && allDigits(name) && w.posKnown {
		idx := int(name[0] - '0')
		if n == 1 && idx >= 1 && plain && x.Exp == nil {
			if idx <= len(w.posArgs) {
				if quoted {
					fb.add(w.posArgs[idx-1], mQuoted)
				} else {
					fb.add(w.posArgs[idx-1], mExp)
				}
			}
			return
		}
	}
	val, ok := w.lookup(name)
	if plain && x.Exp == nil && ok {
		if quoted {
			fb.add(val, mQuoted)
		} else {
			fb.add(val, mExp)
		}
		return
	}
	if plain && x.Exp != nil {
		switch x.Exp.Op {
		case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull:
			if ok && val != "" {
				if quoted {
					fb.add(val, mQuoted)
				} else {
					fb.add(val, mExp)
				}
				return
			}
			if x.Exp.Word != nil {
				// Unknown variable: keep the default as a plausible value.
				var tmp fbuilder
				w.wordParts(&tmp, x.Exp.Word.Parts, quoted, c)
				fb.add(string(stripEmpty(tmp.b, tmp.m)), mDyn|mAlt)
				return
			}
		}
	}
	fb.addDyn(placeholder)
}

// checkExecEnv flags environment assignments that make programs execute
// attacker-chosen code, and analyzes command-valued variables.
func (w *walker) checkExecEnv(name string, val wfield, c ctx) {
	up := strings.ToUpper(name)
	if execEnvVar(up) {
		w.a.execEnv = append(w.a.execEnv, up)
	}
	if strings.HasPrefix(up, "GIT_CONFIG_KEY_") {
		w.gitEnv = append(w.gitEnv, gitKV{k: "\x00key" + strings.TrimPrefix(up, "GIT_CONFIG_KEY_"), v: val.s})
	}
	if strings.HasPrefix(up, "GIT_CONFIG_VALUE_") {
		w.gitEnv = append(w.gitEnv, gitKV{k: "\x00val" + strings.TrimPrefix(up, "GIT_CONFIG_VALUE_"), v: val.s})
	}
	if up == "GIT_CONFIG_PARAMETERS" {
		for _, kv := range parseGitConfigParameters(val.s) {
			w.gitEnv = append(w.gitEnv, kv)
		}
	}
	if cmdEnvVar(up) && strings.TrimSpace(val.s) != "" {
		code := val
		code.s = strings.TrimLeft(val.s, "|")
		code.mask = val.mask[len(val.s)-len(code.s):]
		w.nestedCode(code, c.child(), dialectPOSIX)
	}
}

// parseGitConfigParameters parses GIT_CONFIG_PARAMETERS ('k'='v' 'k2'='v2').
func parseGitConfigParameters(s string) []gitKV {
	var out []gitKV
	toks := streamShell(s)
	for _, t := range toks {
		k, v, _ := strings.Cut(t, "=")
		if k != "" {
			out = append(out, gitKV{k: strings.ToLower(k), v: v})
		}
	}
	return out
}

func execEnvVar(up string) bool {
	switch up {
	case "PATH", "IFS", "PAGER", "GIT_PAGER", "MANPAGER", "SYSTEMD_PAGER", "EDITOR", "VISUAL", "GIT_EDITOR",
		"GIT_SEQUENCE_EDITOR", "GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "SUDO_ASKPASS",
		"GIT_EXTERNAL_DIFF", "GIT_EXEC_PATH", "GIT_TEMPLATE_DIR", "GIT_CONFIG", "GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_PROXY_COMMAND", "LESSOPEN",
		"LESSCLOSE", "BASH_ENV", "ENV", "PROMPT_COMMAND", "PS4", "SHELLOPTS", "BASHOPTS", "NODE_OPTIONS",
		"PERL5OPT", "PERL5LIB", "PERLLIB", "RUBYOPT", "RUBYLIB", "PYTHONSTARTUP", "PYTHONPATH", "PYTHONHOME",
		"PYTHONINSPECT", "ZDOTDIR", "GOFLAGS", "CARGO_BUILD_RUSTC_WRAPPER", "RUSTC_WRAPPER", "NPM_CONFIG_SCRIPT_SHELL",
		"SHELL", "BROWSER", "TERMINAL":
		return true
	}
	for _, p := range [...]string{"LD_", "DYLD_", "GIT_CONFIG_", "BASH_FUNC_"} {
		if strings.HasPrefix(up, p) {
			return true
		}
	}
	return false
}

func cmdEnvVar(up string) bool {
	switch up {
	case "PAGER", "GIT_PAGER", "MANPAGER", "SYSTEMD_PAGER", "EDITOR", "VISUAL", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "SUDO_ASKPASS", "GIT_EXTERNAL_DIFF",
		"GIT_PROXY_COMMAND", "LESSOPEN", "LESSCLOSE", "PROMPT_COMMAND", "BROWSER", "TERMINAL", "RUSTC_WRAPPER",
		"CARGO_BUILD_RUSTC_WRAPPER", "NPM_CONFIG_SCRIPT_SHELL":
		return true
	}
	return false
}

// shQuote quotes s for re-parsing by a POSIX shell.
func shQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '=' || c == '+' || c == '@' || c == ',' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteFields(fs []wfield) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		if f.dyn() {
			parts[i] = subPlaceholder
		} else {
			parts[i] = shQuote(f.s)
		}
	}
	return strings.Join(parts, " ")
}
