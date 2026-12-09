package policy

import "strings"

// The conservative tokenizer reads PowerShell and cmd.exe command lines, and
// POSIX text that mvdan.cc/sh cannot parse. It over-approximates: every
// separator any of the dialects knows splits statements, every group
// ((...), $(...), @(...), {...}, `...`) is analyzed as nested code, and every
// variable is dynamic.

type tokWord struct {
	f      wfield
	groups []int // indexes of nested groups whose output forms part of this word
}

type tokStmt struct {
	words   []tokWord
	pipeIn  bool
	outs    []outTarget
	ins     []wfield
	herestr string
	hasHere bool
}

type tokenizer struct {
	s       string
	d       dialect
	an      *analyzer
	esc     byte
	stmts   []tokStmt
	groups  []string
	cur     tokStmt
	fb      fbuilder
	inWord  bool
	wgroups []int
	redir   string
}

const maxTokGroups = 256

func tokenizeLine(s string, d dialect, an *analyzer) ([]tokStmt, []string) {
	t := &tokenizer{s: s, d: d, an: an}
	switch d {
	case dialectPowerShell:
		t.esc = '`'
	case dialectCmd:
		t.esc = '^'
	default:
		t.esc = '\\'
	}
	t.run()
	return t.stmts, t.groups
}

func (t *tokenizer) addByte(c, m byte) {
	t.fb.addByte(c, m)
	t.inWord = true
}

func (t *tokenizer) add(s string, m byte) {
	t.fb.add(s, m)
	t.inWord = true
}

func (t *tokenizer) group(text string) {
	if len(t.groups) < maxTokGroups {
		t.groups = append(t.groups, text)
		t.wgroups = append(t.wgroups, len(t.groups)-1)
	}
	t.fb.addDyn(subPlaceholder)
	t.inWord = true
}

func (t *tokenizer) known(name string) (string, bool) {
	if t.an == nil {
		return "", false
	}
	v, ok := t.an.known[strings.ToUpper(name)]
	return v, ok
}

func (t *tokenizer) home() string {
	if t.an == nil {
		return ""
	}
	return t.an.home
}

func (t *tokenizer) run() {
	s := t.s
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			t.endWord()
			i++
		case c == '\n':
			t.endWord()
			t.endStmt(false)
			i++
		case c == t.esc:
			switch {
			case i+1 >= len(s):
				i++
			case s[i+1] == '\n':
				i += 2
			case s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n':
				i += 3
			default:
				t.addByte(s[i+1], mQuoted)
				i += 2
			}
		case c == '#' && !t.inWord && t.d != dialectCmd:
			if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(s)
			}
		case c == '<' && t.d == dialectPowerShell && strings.HasPrefix(s[i:], "<#"):
			if j := strings.Index(s[i+2:], "#>"); j >= 0 {
				i += j + 4
			} else {
				i = len(s)
			}
		case c == '\'' && t.d != dialectCmd:
			i = t.single(i)
		case c == '"':
			i = t.double(i)
		case c == '`' && t.d == dialectPOSIX:
			j := closeBacktick(s, i+1)
			t.group(s[i+1 : j])
			i = clampIdx(j+1, len(s))
		case c == '$' && t.d != dialectCmd:
			i = t.dollar(i)
		case c == '@' && t.d == dialectPowerShell && i+1 < len(s) && (s[i+1] == '(' || s[i+1] == '{'):
			open, cl := s[i+1], byte(')')
			if open == '{' {
				cl = '}'
			}
			j := closeGroup(s, i+2, open, cl, t.d)
			t.group(s[i+2 : j])
			i = clampIdx(j+1, len(s))
		case c == '%' && t.d == dialectCmd:
			i = t.percent(i)
		case c == '(' && t.d == dialectPowerShell:
			j := closeGroup(s, i+1, '(', ')', t.d)
			t.group(s[i+1 : j])
			i = clampIdx(j+1, len(s))
		case c == '{' && t.d == dialectPowerShell:
			j := closeGroup(s, i+1, '{', '}', t.d)
			t.group(s[i+1 : j])
			i = clampIdx(j+1, len(s))
		case c == '(' || c == ')' || c == '}' && t.d == dialectPowerShell || c == ';':
			t.endWord()
			t.endStmt(false)
			i++
		case c == '&':
			t.endWord()
			switch {
			case i+1 < len(s) && s[i+1] == '&':
				t.endStmt(false)
				i += 2
			case t.d == dialectPOSIX && i+1 < len(s) && s[i+1] == '>':
				i += 2
				op := "&>"
				if i < len(s) && s[i] == '>' {
					op = "&>>"
					i++
				}
				t.redir = op
			case t.d == dialectPowerShell && len(t.cur.words) == 0:
				i++ // call operator: & 'prog' args
			default:
				t.endStmt(false)
				i++
			}
		case c == '|':
			t.endWord()
			if i+1 < len(s) && s[i+1] == '|' {
				t.endStmt(false)
				i += 2
				continue
			}
			t.endStmt(true)
			i++
			if i < len(s) && s[i] == '&' {
				i++
			}
		case c == '>' || c == '<':
			i = t.redirect(i)
		default:
			t.addByte(c, mLit)
			i++
		}
	}
	t.endWord()
	t.endStmt(false)
}

func (t *tokenizer) single(i int) int {
	s := t.s
	var b strings.Builder
	j := i + 1
	for j < len(s) {
		if s[j] == '\'' {
			if t.d == dialectPowerShell && j+1 < len(s) && s[j+1] == '\'' {
				b.WriteByte('\'')
				j += 2
				continue
			}
			break
		}
		b.WriteByte(s[j])
		j++
	}
	if b.Len() == 0 {
		t.fb.addEmptyQuoted()
	}
	t.add(b.String(), mQuoted)
	return clampIdx(j+1, len(s))
}

func (t *tokenizer) double(i int) int {
	s := t.s
	j := i + 1
	empty := true
	for j < len(s) {
		c := s[j]
		if c == '"' {
			if t.d == dialectPowerShell && j+1 < len(s) && s[j+1] == '"' {
				t.addByte('"', mQuoted)
				empty = false
				j += 2
				continue
			}
			break
		}
		empty = false
		switch {
		case t.d == dialectPOSIX && c == '\\' && j+1 < len(s) && strings.IndexByte("$`\"\\\n", s[j+1]) >= 0:
			if s[j+1] != '\n' {
				t.addByte(s[j+1], mQuoted)
			}
			j += 2
		case t.d == dialectPowerShell && c == '`' && j+1 < len(s):
			t.addByte(s[j+1], mQuoted)
			j += 2
		case t.d == dialectPOSIX && c == '`':
			k := closeBacktick(s, j+1)
			t.group(s[j+1 : k])
			j = k + 1
		case c == '$' && t.d != dialectCmd:
			j = t.dollarQ(j, true)
		case c == '%' && t.d == dialectCmd:
			j = t.percent(j)
		default:
			t.addByte(c, mQuoted)
			j++
		}
	}
	if empty {
		t.fb.addEmptyQuoted()
		t.inWord = true
	}
	return clampIdx(j+1, len(s))
}

func (t *tokenizer) dollar(i int) int { return t.dollarQ(i, false) }

func isNameByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func (t *tokenizer) dollarQ(i int, quoted bool) int {
	s := t.s
	if i+1 >= len(s) {
		t.addByte('$', mLit)
		return i + 1
	}
	n := s[i+1]
	switch {
	case n == '(':
		j := closeGroup(s, i+2, '(', ')', t.d)
		t.group(s[i+2 : j])
		return clampIdx(j+1, len(s))
	case n == '{':
		j := closeGroup(s, i+2, '{', '}', t.d)
		name := s[i+2 : j]
		if v, ok := t.known(strings.TrimPrefix(strings.TrimPrefix(name, "env:"), "ENV:")); ok && validEnvName(strings.TrimPrefix(strings.TrimPrefix(name, "env:"), "ENV:")) {
			t.add(v, mQuoted)
		} else {
			t.fb.addDyn("${" + name + "}")
			t.inWord = true
		}
		return clampIdx(j+1, len(s))
	case n == '\'' && t.d == dialectPOSIX && !quoted:
		j := i + 2
		for j < len(s) && s[j] != '\'' {
			if s[j] == '\\' {
				j++
			}
			j++
		}
		body := s[i+2 : clampIdx(j, len(s))]
		dec := decodeANSIC(body)
		if dec == "" {
			t.fb.addEmptyQuoted()
		}
		t.add(dec, mQuoted)
		return clampIdx(j+1, len(s))
	case isNameByte(n) || (t.d == dialectPowerShell && n == ':'):
		j := i + 1
		for j < len(s) && (isNameByte(s[j]) || (t.d == dialectPowerShell && s[j] == ':' && j+1 < len(s) && isNameByte(s[j+1]))) {
			j++
		}
		name := s[i+1 : j]
		lname := strings.ToLower(name)
		if t.d == dialectPowerShell {
			lname = strings.TrimPrefix(lname, "env:")
			if lname == "true" || lname == "false" {
				t.add("$"+name, mQuoted)
				return j
			}
		}
		if v, ok := t.known(lname); ok && validEnvName(lname) {
			t.add(v, mQuoted)
		} else {
			t.fb.addDyn("$" + name)
			t.inWord = true
		}
		return j
	case strings.IndexByte("@*#?$!-", n) >= 0 && t.d == dialectPOSIX, n == '_' || n == '?' || n == '$' || n == '^':
		t.fb.addDyn("$" + string(n))
		t.inWord = true
		return i + 2
	}
	t.addByte('$', mQuoted)
	return i + 1
}

func (t *tokenizer) percent(i int) int {
	s := t.s
	if i+1 < len(s) && s[i+1] == '%' {
		// %%i loop variable in batch files.
		j := i + 2
		for j < len(s) && isNameByte(s[j]) {
			j++
		}
		t.fb.addDyn(s[i:j])
		t.inWord = true
		return j
	}
	if i+1 < len(s) && (s[i+1] == '~' || (s[i+1] >= '0' && s[i+1] <= '9') || s[i+1] == '*') {
		j := i + 2
		for j < len(s) && isNameByte(s[j]) {
			j++
		}
		t.fb.addDyn(s[i:j])
		t.inWord = true
		return j
	}
	k := strings.IndexByte(s[i+1:], '%')
	if k < 0 {
		t.addByte('%', mLit)
		return i + 1
	}
	name := s[i+1 : i+1+k]
	if strings.ContainsAny(name, " \t\n\"") || name == "" {
		t.addByte('%', mLit)
		return i + 1
	}
	if v, ok := t.known(name); ok && validEnvName(name) {
		t.add(v, mQuoted)
	} else {
		t.fb.addDyn("%" + name + "%")
		t.inWord = true
	}
	return i + 2 + k
}

func (t *tokenizer) redirect(i int) int {
	s := t.s
	c := s[i]
	if t.d == dialectPOSIX && i+1 < len(s) && s[i+1] == '(' {
		j := closeGroup(s, i+2, '(', ')', t.d)
		t.group(s[i+2 : j])
		return clampIdx(j+1, len(s))
	}
	if t.inWord && t.redir == "" && t.fdPrefix() {
		t.fb.reset()
		t.wgroups = nil
		t.inWord = false
	} else {
		t.endWord()
	}
	i++
	if c == '<' {
		switch {
		case i+1 < len(s) && s[i] == '<' && s[i+1] == '<':
			t.redir = "<<<"
			return i + 2
		case i < len(s) && s[i] == '<':
			// Here-document: the delimiter word is skipped; its body lines
			// are tokenized as code, which is conservative.
			i++
			if i < len(s) && s[i] == '-' {
				i++
			}
			t.redir = "<<"
			return i
		case i < len(s) && s[i] == '&':
			t.redir = "<&"
			return i + 1
		case i < len(s) && s[i] == '>':
			t.redir = "<>"
			return i + 1
		}
		t.redir = "<"
		return i
	}
	op := ">"
	if i < len(s) && s[i] == '>' {
		op = ">>"
		i++
	}
	if i < len(s) && s[i] == '|' {
		op = ">|"
		i++
	}
	if i < len(s) && s[i] == '&' {
		i++
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j < len(s) && j == i && s[j] == '-' {
			return j + 1 // >&- closes the descriptor
		}
		if j > i && (j == len(s) || !isWordByte(s[j])) {
			return j // >&2 duplicates a descriptor
		}
		op = ">&"
	}
	t.redir = op
	return i
}

func isWordByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', ';', '&', '|', '(', ')', '<', '>':
		return false
	}
	return true
}

func (t *tokenizer) fdPrefix() bool {
	if len(t.fb.b) == 0 {
		return false
	}
	for i, c := range t.fb.b {
		if t.fb.m[i]&mLit == 0 {
			return false
		}
		if !(c >= '0' && c <= '9') && !(t.d == dialectPowerShell && c == '*') {
			return false
		}
	}
	return true
}

func (t *tokenizer) endWord() {
	if !t.inWord {
		return
	}
	f := rawField{b: append([]byte(nil), t.fb.b...), m: append([]byte(nil), t.fb.m...)}.finish(t.home())
	groups := t.wgroups
	t.fb.reset()
	t.wgroups = nil
	t.inWord = false
	if f.s == "" && !f.quoted {
		return
	}
	if op := t.redir; op != "" {
		t.redir = ""
		switch op {
		case "<<":
			return
		case "<<<":
			t.cur.herestr, t.cur.hasHere = f.s, true
			return
		case "<", "<>", "<&":
			if op == "<&" && (allDigits(f.s) || f.s == "-") {
				return
			}
			t.cur.ins = append(t.cur.ins, f)
			if op != "<>" {
				return
			}
			op = ">"
		}
		if t.d == dialectPowerShell && strings.EqualFold(f.s, "$null") {
			return
		}
		t.cur.outs = append(t.cur.outs, outTarget{op: op, f: f})
		return
	}
	t.cur.words = append(t.cur.words, tokWord{f: f, groups: groups})
}

func (t *tokenizer) endStmt(pipe bool) {
	t.redir = ""
	st := t.cur
	t.cur = tokStmt{pipeIn: pipe}
	st.words = stripKeywords(st.words, t.d)
	if len(st.words) > 0 || len(st.outs) > 0 || len(st.ins) > 0 {
		t.stmts = append(t.stmts, st)
	}
}

var posixKeywords = set("!", "{", "}", "if", "then", "else", "elif", "fi", "do", "done", "while", "until", "esac", "time", "in")
var posixStmtKeywords = set("for", "select", "case", "function")
var psKeywords = set("if", "elseif", "else", "foreach", "for", "while", "do", "until", "switch", "try", "catch", "finally",
	"function", "filter", "param", "begin", "process", "end", "trap", "return", "throw", "exit", "break", "continue", "data",
	"class", "enum", "using")
var cmdCompareOps = set("==", "equ", "neq", "lss", "leq", "gtr", "geq")

// stripKeywords removes the control-flow keywords that precede a command so
// that the command itself is matched (if exist x del /s y -> del /s y).
func stripKeywords(ws []tokWord, d dialect) []tokWord {
	for iter := 0; iter < 16 && len(ws) > 0; iter++ {
		w0 := ws[0].f
		// PowerShell assignment: $x = <pipeline> runs the pipeline.
		if d == dialectPowerShell && len(ws) >= 2 && strings.HasPrefix(w0.s, "$") && isPSAssignOp(ws[1].f.s) {
			ws = ws[2:]
			if len(ws) > 0 && ws[0].f.quoted {
				return nil
			}
			continue
		}
		if w0.dyn() || w0.quoted {
			return ws
		}
		k := strings.ToLower(w0.s)
		switch d {
		case dialectPOSIX:
			if posixStmtKeywords[k] {
				return nil
			}
			if posixKeywords[k] {
				ws = ws[1:]
				continue
			}
		case dialectPowerShell:
			if psKeywords[k] {
				// The arguments of PowerShell keywords are groups, analyzed
				// separately; "return cmd" / "exit cmd" forms keep the rest.
				if k == "return" || k == "throw" || k == "exit" {
					ws = ws[1:]
					continue
				}
				return nil
			}
		case dialectCmd:
			if strings.HasPrefix(k, "@") && len(k) > 1 {
				f := ws[0].f
				f.s, f.mask = f.s[1:], f.mask[1:]
				ws = append([]tokWord{{f: f, groups: ws[0].groups}}, ws[1:]...)
				continue
			}
			switch k {
			case "@", "do", "else":
				ws = ws[1:]
				continue
			case "if":
				i := 1
				for i < len(ws) && (strings.EqualFold(ws[i].f.s, "/i") || strings.EqualFold(ws[i].f.s, "not")) {
					i++
				}
				if i >= len(ws) {
					return nil
				}
				c := strings.ToLower(ws[i].f.s)
				switch {
				case c == "exist" || c == "defined" || c == "errorlevel" || c == "cmdextversion":
					i += 2
				case strings.Contains(c, "=="):
					i++
				case i+1 < len(ws) && cmdCompareOps[strings.ToLower(ws[i+1].f.s)]:
					i += 3
				default:
					i++
				}
				if i >= len(ws) {
					return nil
				}
				ws = ws[i:]
				continue
			case "for":
				for i := 1; i < len(ws); i++ {
					if strings.EqualFold(ws[i].f.s, "do") {
						ws = ws[i+1:]
						break
					}
					if i == len(ws)-1 {
						return nil
					}
				}
				continue
			}
		}
		return ws
	}
	return ws
}

func isPSAssignOp(s string) bool {
	switch s {
	case "=", "+=", "-=", "*=", "/=", "%=", "??=":
		return true
	}
	return false
}

// closeGroup returns the index of the bracket closing a group that starts
// at i (just after the opening bracket), or len(s) when unterminated.
func closeGroup(s string, i int, open, cl byte, d dialect) int {
	depth := 0
	esc := byte('\\')
	switch d {
	case dialectPowerShell:
		esc = '`'
	case dialectCmd:
		esc = '^'
	}
	for i < len(s) {
		c := s[i]
		switch {
		case c == esc:
			i += 2
			continue
		case c == '\'' && d != dialectCmd:
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return len(s)
			}
			i += j + 2
			continue
		case c == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == esc {
					j++
				}
				j++
			}
			i = j + 1
			continue
		case c == open:
			depth++
		case c == cl:
			if depth == 0 {
				return i
			}
			depth--
		}
		i++
	}
	return len(s)
}

func closeBacktick(s string, i int) int {
	for i < len(s) {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == '`' {
			return i
		}
		i++
	}
	return len(s)
}

// tokenWalk analyzes code with the conservative tokenizer.
func (w *walker) tokenWalk(code string, c ctx, d dialect) {
	stmts, groups := tokenizeLine(code, d, w.an)
	dl := make([]bool, len(groups))
	for gi, g := range groups {
		before := len(w.a.cmds)
		w.a.hasSubst = true
		w.nestedCode(qf(g), c.child(), d)
		dl[gi] = w.downloaderSince(before)
	}
	if d == dialectPowerShell {
		l := strings.ToLower(code)
		if (strings.Contains(l, "iex") || strings.Contains(l, "invoke-expression") || strings.Contains(l, "scriptblock]::create")) && psDownloadText(l) {
			w.a.markPTS("Invoke-Expression evaluates code downloaded from the network")
		}
	}
	for si, st := range stmts {
		cs := c
		cs.pipeIn = st.pipeIn || (si == 0 && c.pipeIn)
		cs.inPipe = st.pipeIn || (si+1 < len(stmts) && stmts[si+1].pipeIn)
		if si > 0 {
			cs.stdinText, cs.hasStdinText, cs.stdinFields = "", false, nil
		}
		for _, o := range st.outs {
			w.addOutput(o.op, o.f)
			cs.outTargets = append(append([]string(nil), cs.outTargets...), o.f.s)
		}
		if len(st.ins) > 0 {
			for _, f := range st.ins {
				w.a.inputs = append(w.a.inputs, operand{s: f.s, glob: f.hasGlob(), dyn: f.dyn()})
			}
			cs.stdinFields = st.ins
		}
		if st.hasHere {
			cs.stdinText, cs.hasStdinText = st.herestr, true
		}
		if len(st.words) == 0 {
			continue
		}
		fs := make([]wfield, len(st.words))
		for i, tw := range st.words {
			fs[i] = tw.f
			for _, g := range tw.groups {
				if g < len(dl) && dl[g] {
					fs[i].download = true
				}
			}
		}
		w.emit(fs, cs, nil)
	}
}

const maxStreamTokens = 4096

func isStreamSep(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '\v', ';', '&', '|', '(', ')', '<', '>', '{', '}', ',':
		return true
	}
	return false
}

// streamShell splits text into words the way any shell might: quotes are
// removed, escapes resolved, variable references and every separator split
// words. It is used only to match restrictive rules.
func streamShell(s string) []string {
	var toks []string
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			toks = append(toks, string(cur))
			cur = cur[:0]
		}
	}
	for i := 0; i < len(s) && len(toks) < maxStreamTokens; i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '^':
		case c == '\\':
			if i+1 < len(s) {
				i++
				if isStreamSep(s[i]) {
					flush()
				} else {
					cur = append(cur, s[i])
				}
			}
		case c == '`':
			if len(cur) == 0 {
				flush()
			} else if i+1 < len(s) && !isStreamSep(s[i+1]) {
				// PowerShell escape inside a word: g`it -> git.
				i++
				cur = append(cur, s[i])
			}
		case c == '$':
			if i+1 < len(s) && s[i+1] == '\'' {
				j := i + 2
				for j < len(s) && s[j] != '\'' {
					if s[j] == '\\' {
						j++
					}
					j++
				}
				for _, b := range []byte(decodeANSIC(s[i+2 : clampIdx(j, len(s))])) {
					if isStreamSep(b) {
						flush()
					} else {
						cur = append(cur, b)
					}
				}
				i = j
				continue
			}
			flush()
			j := i + 1
			if j < len(s) && s[j] == '{' {
				for j < len(s) && s[j] != '}' {
					j++
				}
				i = j
				continue
			}
			for j < len(s) && (isNameByte(s[j]) || s[j] == ':') {
				j++
			}
			if j == i+1 && j < len(s) && strings.IndexByte("@*#?$!-", s[j]) >= 0 {
				j++
			}
			i = j - 1
		case isStreamSep(c):
			flush()
		default:
			cur = append(cur, c)
		}
	}
	flush()
	return toks
}

func isCodeTokByte(c byte) bool {
	return isNameByte(c) || c >= 0x80 || strings.IndexByte("./+@%~:-\\", c) >= 0
}

// streamCode splits program text of other languages (python -c, node -e,
// awk programs) into identifier-like tokens.
func streamCode(s string) []string {
	var toks []string
	start := -1
	for i := 0; i <= len(s) && len(toks) < maxStreamTokens; i++ {
		if i < len(s) && isCodeTokByte(s[i]) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			toks = append(toks, s[start:i])
			start = -1
		}
	}
	return toks
}
