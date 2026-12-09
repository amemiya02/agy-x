package memory

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/textutil"
	"github.com/amemiya02/agy-x/internal/transcript"
)

// Extract is Stage 1: it turns one batch of transcript steps (normally the
// steps since the previous extraction) into memory candidates. It is pure and
// deterministic — no I/O, no clock, no LLM — so the same steps always yield
// the same candidates in the same order. Heuristics:
//
//   - error→fix pairs: a command (or tool) fails, files are edited, and the
//     same command then succeeds;
//   - user corrections and preferences ("from now on", "always", "never",
//     "don't", "instead", "prefer", "use X not Y", and Chinese/Japanese
//     equivalents) in USER_INPUT steps;
//   - stable project commands: successful build/test/lint/format/typecheck
//     invocations (confidence grows with repetition);
//   - explicit x_memory_remember calls (direct or through an MCP wrapper).
//
// ws is the absolute workspace root; file evidence is made relative to it and
// paths outside it are dropped. Evidence.Conversation is left empty — use
// ExtractConversation to fill it.
func Extract(ws string, steps []transcript.Step) []Candidate {
	ws = cleanWS(ws)
	acts, users := buildActions(steps)
	var out []Candidate
	out = append(out, extractFixes(ws, acts)...)
	out = append(out, extractCorrections(ws, users)...)
	out = append(out, extractCommands(ws, acts)...)
	out = append(out, extractRemembers(ws, acts)...)
	return finalizeCandidates(ws, out)
}

// ExtractConversation is Extract with Evidence.Conversation set on every
// candidate.
func ExtractConversation(ws, conversationID string, steps []transcript.Step) []Candidate {
	cands := Extract(ws, steps)
	for i := range cands {
		cands[i].Evidence.Conversation = conversationID
	}
	return cands
}

// finalizeCandidates sanitises, merges candidates with the same kind and
// content (keeping the highest confidence and the union of evidence) and
// sorts them by first evidence step, kind and content.
func finalizeCandidates(ws string, in []Candidate) []Candidate {
	byKey := make(map[string]int)
	var out []Candidate
	for _, c := range in {
		c.Workspace = ws
		c.Content = Sanitize(c.Content, MaxContentBytes)
		if c.Content == "" {
			continue
		}
		c.Evidence = normalizeEvidence(ws, c.Evidence)
		key := c.Kind + "\x00" + Fingerprint(Kind(c.Kind), c.Content)
		if i, ok := byKey[key]; ok {
			prev := &out[i]
			if c.Confidence > prev.Confidence {
				prev.Confidence = c.Confidence
			}
			prev.Evidence = mergeEvidence(prev.Evidence, c.Evidence)
			prev.ScopePath = commonScope(prev.ScopePath, c.ScopePath)
			continue
		}
		byKey[key] = len(out)
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := firstStep(out[i].Evidence), firstStep(out[j].Evidence)
		if a != b {
			return a < b
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Content < out[j].Content
	})
	return out
}

func firstStep(ev Evidence) int {
	if len(ev.Steps) == 0 {
		return int(^uint(0) >> 1)
	}
	return ev.Steps[0]
}

// --- transcript → actions ---------------------------------------------------

// action is one tool call paired with the GENERIC step that carries its
// output (the k-th GENERIC step after a PLANNER_RESPONSE answers its k-th
// tool call).
type action struct {
	name     string         // canonical tool name, MCP wrappers unwrapped
	args     map[string]any // unwrapped arguments
	callStep int
	out      *transcript.Step
}

type userMsg struct {
	step int
	text string
}

func buildActions(steps []transcript.Step) ([]action, []userMsg) {
	var acts []action
	var users []userMsg
	var queue []int
	for i := range steps {
		st := &steps[i]
		switch st.Type {
		case transcript.TypeUserInput:
			queue = queue[:0]
			if t := userText(st.Content); t != "" {
				users = append(users, userMsg{step: st.Index, text: t})
			}
		case transcript.TypePlannerResponse:
			queue = queue[:0]
			for _, tc := range st.ToolCalls {
				name, args := unwrapTool(tc.Name, tc.Args)
				acts = append(acts, action{name: name, args: args, callStep: st.Index})
				queue = append(queue, len(acts)-1)
			}
		case transcript.TypeGeneric:
			if len(queue) > 0 {
				acts[queue[0]].out = st
				queue = queue[1:]
			}
		}
	}
	return acts, users
}

func (a *action) steps() []int {
	if a.out != nil && a.out.Index != a.callStep {
		return []int{a.callStep, a.out.Index}
	}
	return []int{a.callStep}
}

var (
	userRequestRE = lazyre.New(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)
	hostBlockRE   = lazyre.New(`(?s)<(ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE|SKILL|EPHEMERAL_MESSAGE)>.*?</(ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE|SKILL|EPHEMERAL_MESSAGE)>`)
)

// userText returns what the user typed: the <USER_REQUEST> body when the
// host wrapped it, otherwise the content minus host metadata blocks.
func userText(content string) string {
	if ms := userRequestRE.FindAllStringSubmatch(content, -1); len(ms) > 0 {
		parts := make([]string, 0, len(ms))
		for _, m := range ms {
			parts = append(parts, strings.TrimSpace(m[1]))
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return strings.TrimSpace(hostBlockRE.ReplaceAllString(content, ""))
}

// --- tool names and arguments ----------------------------------------------

// agyxTools are agy-x MCP tools whose names may arrive prefixed with the
// server namespace (agy-x_core_x_patch_apply, mcp__agy-x_core__x_patch_apply).
var agyxTools = []string{"x_memory_remember", "x_patch_apply", "x_semantic_rename"}

func canonicalToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexAny(n, ":/"); i >= 0 && i+1 < len(n) {
		n = n[i+1:]
	}
	if i := strings.LastIndex(n, "__"); i >= 0 && i+2 < len(n) {
		n = n[i+2:]
	}
	n = strings.ReplaceAll(n, "-", "_")
	for _, t := range agyxTools {
		if strings.HasSuffix(n, t) {
			return t
		}
	}
	return n
}

// unwrapTool resolves MCP dispatcher calls (mcp_tool / call_mcp_tool with
// ServerName/ToolName/Arguments) to the inner tool name and arguments.
func unwrapTool(name string, args map[string]any) (string, map[string]any) {
	n := canonicalToolName(name)
	if strings.Contains(n, "mcp") {
		if inner := argString(args, "toolname", "mcptoolname", "tool", "name", "method"); inner != "" {
			innerArgs := argMap(args, "arguments", "toolarguments", "toolargs", "args", "input", "params", "parameters")
			if innerArgs == nil {
				innerArgs = args
			}
			return canonicalToolName(inner), innerArgs
		}
	}
	return n, args
}

func normKey(k string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
}

// argValue finds the first argument whose normalised key matches one of keys
// (in key order; ties between spellings resolved by sorted original key).
func argValue(args map[string]any, keys ...string) (any, bool) {
	if len(args) == 0 {
		return nil, false
	}
	names := make([]string, 0, len(args))
	for k := range args {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, want := range keys {
		for _, k := range names {
			if normKey(k) == want {
				return args[k], true
			}
		}
	}
	return nil, false
}

func argString(args map[string]any, keys ...string) string {
	v, ok := argValue(args, keys...)
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	}
	return ""
}

func argMap(args map[string]any, keys ...string) map[string]any {
	v, ok := argValue(args, keys...)
	if !ok {
		return nil
	}
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		var m map[string]any
		if json.Unmarshal([]byte(t), &m) == nil {
			return m
		}
	}
	return nil
}

func argList(args map[string]any, keys ...string) []any {
	v, ok := argValue(args, keys...)
	if !ok {
		return nil
	}
	switch t := v.(type) {
	case []any:
		return t
	case string:
		var l []any
		if json.Unmarshal([]byte(t), &l) == nil {
			return l
		}
	}
	return nil
}

// --- outcomes ---------------------------------------------------------------

type outcome int

const (
	outUnknown outcome = iota
	outSuccess
	outFailure
)

var exitCodeRE = lazyre.New(`exited with code (-?\d+)`)

var commandTools = map[string]bool{
	"run_command": true, "shell_exec": true, "execute_command": true, "run_shell_command": true,
	"bash": true, "shell": true, "run_terminal_command": true, "exec": true, "powershell": true,
	"run_in_terminal": true,
}

func isCommandTool(n string) bool { return commandTools[n] }

// result classifies the action's output and returns the exit code (-1 when
// unknown or not a command).
func (a *action) result() (outcome, int) {
	if a.out == nil {
		return outUnknown, -1
	}
	status := strings.ToUpper(a.out.Status)
	if status == "ERROR" || strings.TrimSpace(a.out.Error) != "" {
		return outFailure, -1
	}
	if status == "CANCELED" || status == "CANCELLED" {
		return outUnknown, -1
	}
	if isCommandTool(a.name) {
		head := a.out.Content
		if i := strings.Index(head, "\nCommand output:"); i >= 0 {
			head = head[:i]
		}
		if m := exitCodeRE.FindStringSubmatch(head); m != nil {
			code, err := strconv.Atoi(m[1])
			if err != nil {
				return outUnknown, -1
			}
			if code == 0 {
				return outSuccess, 0
			}
			return outFailure, code
		}
		return outUnknown, -1
	}
	if status == "RUNNING" || status == "PENDING" {
		return outUnknown, -1
	}
	return outSuccess, -1
}

// failureText is the text explaining a failure (command output or tool error).
func (a *action) failureText() string {
	if a.out == nil {
		return ""
	}
	if e := strings.TrimSpace(a.out.Error); e != "" {
		return e
	}
	c := a.out.Content
	if i := strings.Index(c, "\nCommand output:\n"); i >= 0 {
		return c[i+len("\nCommand output:\n"):]
	}
	if strings.Contains(c, "No output from the command.") {
		return ""
	}
	if i := strings.Index(c, "Encountered error in step execution:"); i >= 0 {
		return c[i+len("Encountered error in step execution:"):]
	}
	return c
}

// --- edits -----------------------------------------------------------------

var editTools = map[string]bool{
	"write_file": true, "write_to_file": true, "edit_file": true, "replace_file_content": true,
	"multi_replace_file_content": true, "multi_edit": true, "multiedit": true, "edit": true, "write": true,
	"create_file": true, "delete_file": true, "move": true, "move_file": true, "rename_file": true,
	"code_action": true, "apply_patch": true, "apply_diff": true, "notebook_edit": true, "insert_code": true,
	"str_replace_editor": true, "x_patch_apply": true, "x_semantic_rename": true,
}

func isEditTool(n string) bool { return editTools[n] }

var readPrefixes = []string{"view", "read", "list", "grep", "find", "search", "glob", "get_", "show", "outline", "x_memory", "x_context", "x_code", "x_find", "command_status", "manage_task"}

func isReadTool(n string) bool {
	for _, p := range readPrefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

type edit struct {
	files   []string // workspace-relative
	added   string   // replacement / new text (for symbol checks)
	target  string   // replaced text when the edit is a single replacement
	replace string
}

var (
	patchFileRE = lazyre.New(`(?m)^\*\*\* (?:Update|Add|Delete) File: (.+?)\s*$|^\*\*\* Move to: (.+?)\s*$|^\+\+\+ (?:b/)?(.+?)\s*$|^--- (?:a/)?(.+?)\s*$`)
)

func editOf(ws string, a *action) edit {
	var e edit
	addFile := func(p string) {
		if p == "" || p == "/dev/null" {
			return
		}
		if r, ok := relPath(ws, p); ok && r != "" {
			for _, f := range e.files {
				if f == r {
					return
				}
			}
			e.files = append(e.files, r)
		}
	}
	var added []string
	if patch := argString(a.args, "patch", "input", "diff", "patchtext"); patch != "" && (a.name == "x_patch_apply" || a.name == "apply_patch" || a.name == "apply_diff" || strings.Contains(patch, "*** Begin Patch") || strings.Contains(patch, "\n+++ ")) {
		for _, m := range patchFileRE.FindAllStringSubmatch(patch, -1) {
			for _, g := range m[1:] {
				if g != "" {
					addFile(strings.Trim(g, `"`))
				}
			}
		}
		for _, l := range strings.Split(patch, "\n") {
			if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
				added = append(added, l[1:])
			}
		}
	}
	for _, k := range []string{"path", "absolutepath", "targetfile", "file", "filepath", "source", "from", "destination", "to"} {
		addFile(argString(a.args, k))
	}
	edits := argList(a.args, "edits", "replacementchunks", "chunks")
	for _, it := range edits {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		addFile(argString(m, "path", "file", "targetfile"))
		if r := argString(m, "replacement", "replacementcontent", "newstring", "newtext", "content"); r != "" {
			added = append(added, r)
		}
	}
	repl := argString(a.args, "replacement", "replacementcontent", "newstring", "newtext", "codecontent", "content", "newname")
	if repl != "" {
		added = append(added, repl)
	}
	if len(edits) == 0 {
		e.target = argString(a.args, "target", "targetcontent", "oldstring", "oldtext")
		e.replace = repl
	}
	e.added = strings.Join(added, "\n")
	return e
}

// --- error → fix --------------------------------------------------------------

type pendingFailure struct {
	display  string
	firstAt  int
	exit     int
	errLines []string
	errText  string
	symbols  []string
	edits    []edit
	steps    []int
}

// identity keys an action for "same command/tool" matching.
func identity(a *action) (key, display string, ok bool) {
	if isCommandTool(a.name) {
		cmd := normalizeCommand(argString(a.args, "commandline", "command", "cmd", "script"))
		if cmd == "" {
			return "", "", false
		}
		cwd := argString(a.args, "cwd", "directory", "workingdirectory")
		return "cmd\x00" + cmd + "\x00" + cwd, cmd, true
	}
	if isEditTool(a.name) || isReadTool(a.name) || a.name == "" {
		return "", "", false
	}
	b, err := json.Marshal(stripVolatileArgs(a.args)) // map keys are sorted by encoding/json
	if err != nil {
		return "", "", false
	}
	return "tool\x00" + a.name + "\x00" + string(b), a.name, true
}

var volatileArgs = map[string]bool{"waitmsbeforeasync": true, "toolsummary": true, "notificationtimeoutseconds": true, "isdaemon": true, "bypasssandbox": true}

func stripVolatileArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if !volatileArgs[normKey(k)] {
			out[k] = v
		}
	}
	return out
}

var symbolPatterns = []*lazyre.Regexp{
	lazyre.New(`undefined: (?:[A-Za-z_][A-Za-z0-9_]*\.)?([A-Za-z_][A-Za-z0-9_]*)`),
	lazyre.New(`undeclared name: ([A-Za-z_][A-Za-z0-9_]*)`),
	lazyre.New(`has no field or method ([A-Za-z_][A-Za-z0-9_]*)`),
	lazyre.New(`unknown field ([A-Za-z_][A-Za-z0-9_]*)`),
	lazyre.New(`Cannot find name '([A-Za-z_$][A-Za-z0-9_$]*)'`),
	lazyre.New(`Property '([A-Za-z_$][A-Za-z0-9_$]*)' does not exist`),
	lazyre.New(`has no exported member '([A-Za-z_$][A-Za-z0-9_$]*)'`),
	lazyre.New(`name '([A-Za-z_][A-Za-z0-9_]*)' is not defined`),
	lazyre.New(`has no attribute '([A-Za-z_][A-Za-z0-9_]*)'`),
	lazyre.New(`cannot import name '([A-Za-z_][A-Za-z0-9_]*)'`),
	lazyre.New("cannot find (?:value|function|type|struct|macro|trait|module) `([A-Za-z_][A-Za-z0-9_]*)`"),
	lazyre.New("no (?:method|field|function) named `([A-Za-z_][A-Za-z0-9_]*)`"),
	lazyre.New(`'([A-Za-z_][A-Za-z0-9_]*)' was not declared`),
	lazyre.New(`undeclared identifier '([A-Za-z_][A-Za-z0-9_]*)'`),
	lazyre.New(`no member named '([A-Za-z_][A-Za-z0-9_]*)'`),
}

func errorSymbols(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, re := range symbolPatterns {
		for _, m := range re.FindAllStringSubmatch(text, 8) {
			s := m[1]
			if len(s) >= 3 && identRE.MatchString(s) && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// relativizeText strips the workspace prefix from paths in s.
func relativizeText(ws, s string) string {
	if ws == "" {
		return s
	}
	s = strings.ReplaceAll(s, ws+"/", "")
	if strings.Contains(ws, `\`) {
		// Windows tools print C:\ws\x and C:/ws/x alike.
		s = strings.ReplaceAll(s, ws+`\`, "")
		s = strings.ReplaceAll(s, strings.ReplaceAll(ws, `\`, "/")+"/", "")
	}
	return s
}

func failureInfo(ws string, a *action) (lines []string, text string) {
	text = textutil.StripANSI(a.failureText())
	text = relativizeText(ws, text)
	if strings.TrimSpace(text) == "" {
		return nil, ""
	}
	for _, l := range textutil.ErrorLines(text, 3, 600) {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		lines = append(lines, capBytes(l, 200))
		if len(lines) == 2 {
			break
		}
	}
	return lines, text
}

func extractFixes(ws string, acts []action) []Candidate {
	pending := make(map[string]*pendingFailure)
	var order []string
	var out []Candidate
	for i := range acts {
		a := &acts[i]
		if isEditTool(a.name) {
			if o, _ := a.result(); o == outFailure {
				continue
			}
			e := editOf(ws, a)
			if len(e.files) == 0 {
				continue
			}
			for _, k := range order {
				if p := pending[k]; p != nil {
					p.edits = append(p.edits, e)
					p.steps = append(p.steps, a.steps()...)
				}
			}
			continue
		}
		key, display, ok := identity(a)
		if !ok {
			continue
		}
		o, exit := a.result()
		switch o {
		case outFailure:
			lines, text := failureInfo(ws, a)
			p := pending[key]
			if p == nil {
				p = &pendingFailure{display: display, firstAt: a.callStep}
				pending[key] = p
				order = append(order, key)
			}
			p.exit, p.errLines, p.errText = exit, lines, text
			for _, s := range errorSymbols(text) {
				if !containsStr(p.symbols, s) {
					p.symbols = append(p.symbols, s)
				}
			}
			p.steps = append(p.steps, a.steps()...)
		case outSuccess:
			p := pending[key]
			if p == nil {
				continue
			}
			delete(pending, key)
			if len(p.edits) == 0 {
				continue // flaky or environmental: nothing was changed
			}
			p.steps = append(p.steps, a.steps()...)
			out = append(out, fixCandidate(ws, a, p))
		}
	}
	return out
}

func fixCandidate(ws string, a *action, p *pendingFailure) Candidate {
	var files []string
	var added []string
	for _, e := range p.edits {
		for _, f := range e.files {
			if !containsStr(files, f) {
				files = append(files, f)
			}
		}
		added = append(added, e.added)
	}
	allAdded := strings.Join(added, "\n")
	var symbols []string
	for _, s := range p.symbols {
		if containsWord(allAdded, s) {
			symbols = append(symbols, s)
		}
	}
	var b strings.Builder
	if isCommandTool(a.name) {
		fmt.Fprintf(&b, "`%s` failed", capBytes(p.display, 160))
	} else {
		fmt.Fprintf(&b, "Tool %s failed", p.display)
	}
	switch {
	case len(p.errLines) > 0:
		fmt.Fprintf(&b, ": %s", strings.Join(p.errLines, " | "))
	case p.exit > 0:
		fmt.Fprintf(&b, " (exit %d)", p.exit)
	}
	b.WriteString(". Fixed by editing ")
	shown := files
	if len(shown) > 4 {
		shown = shown[:4]
	}
	b.WriteString(strings.Join(shown, ", "))
	if len(files) > len(shown) {
		fmt.Fprintf(&b, " and %d more", len(files)-len(shown))
	}
	if len(p.edits) == 1 {
		e := p.edits[0]
		if e.target != "" && e.replace != "" && len(e.target) <= 120 && len(e.replace) <= 120 &&
			!strings.Contains(e.target, "\n") && !strings.Contains(e.replace, "\n") {
			fmt.Fprintf(&b, " (changed %q to %q)", strings.TrimSpace(e.target), strings.TrimSpace(e.replace))
		}
	}
	b.WriteString(".")
	conf := 0.6
	if len(p.errLines) > 0 {
		conf += 0.1
	}
	for _, f := range files {
		if strings.Contains(p.errText, f) || strings.Contains(p.errText, path.Base(f)) {
			conf += 0.1
			break
		}
	}
	var cmds []string
	if isCommandTool(a.name) {
		cmds = []string{capBytes(p.display, 300)}
	}
	return Candidate{
		Kind:       string(KindFix),
		Content:    b.String(),
		ScopePath:  commonDir(files),
		Confidence: conf,
		Evidence: Evidence{
			Steps:    p.steps,
			Files:    files,
			Symbols:  symbols,
			Commands: cmds,
			Source:   SourceErrorFix,
		},
	}
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// --- explicit x_memory_remember ---------------------------------------------

func extractRemembers(ws string, acts []action) []Candidate {
	var out []Candidate
	for i := range acts {
		a := &acts[i]
		if a.name != "x_memory_remember" {
			continue
		}
		content := argString(a.args, "content", "fact", "text", "memory")
		if strings.TrimSpace(content) == "" {
			continue
		}
		kind, err := ParseKind(argString(a.args, "kind"))
		if err != nil {
			kind = KindFact
		}
		out = append(out, Candidate{
			Kind:       string(kind),
			Content:    content,
			ScopePath:  normScope(ws, argString(a.args, "scope", "scopepath", "path")),
			Confidence: 1,
			Evidence:   Evidence{Steps: a.steps(), Source: SourceRemember},
		})
	}
	return out
}
