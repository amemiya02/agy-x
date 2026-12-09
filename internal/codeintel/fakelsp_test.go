package codeintel

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	tsruntime "github.com/odvcencio/gotreesitter/grammars/runtime"
)

// The test binary doubles as a fake language server: when started with
// fakeLSPFlag it speaks LSP on stdio instead of running tests. Behaviour is
// selected with key=value arguments (see runFakeLSP).
const (
	fakeLSPFlag   = "-agyx-fake-lsp"
	fakeSleepFlag = "-agyx-fake-sleep"
)

// grammarsLoadedAtStart records how many tree-sitter grammars were decoded
// before any test ran (must be zero: loading is lazy).
var grammarsLoadedAtStart = -1

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case fakeLSPFlag:
			os.Exit(runFakeLSP(os.Args[2:]))
		case fakeSleepFlag:
			time.Sleep(5 * time.Minute)
			os.Exit(0)
		}
	}
	grammarsLoadedAtStart, _ = tsruntime.EmbeddedLanguageCacheStats()
	os.Exit(m.Run())
}

type fakeServer struct {
	opts    map[string]string
	out     *bufio.Writer
	outMu   sync.Mutex
	logMu   sync.Mutex
	logFile *os.File
	enc     string // utf-8 | utf-16

	mu          sync.Mutex
	docs        map[string]string
	versions    map[string]int32
	outstanding map[string]string // server→client request id → method
	initID      json.RawMessage
	hung        map[string]json.RawMessage // request id (string) → raw id
	start       int
	nextReq     int
}

func (f *fakeServer) opt(k string) string { return f.opts[k] }

func (f *fakeServer) optInt(k string) int {
	n, _ := strconv.Atoi(f.opts[k])
	return n
}

func (f *fakeServer) optDur(k string) time.Duration {
	d, _ := time.ParseDuration(f.opts[k])
	return d
}

func (f *fakeServer) log(entry map[string]any) {
	if f.logFile == nil {
		return
	}
	entry["start"] = f.start
	b, _ := json.Marshal(entry)
	f.logMu.Lock()
	f.logFile.Write(append(b, '\n'))
	f.logMu.Unlock()
}

func (f *fakeServer) send(msg map[string]any) {
	msg["jsonrpc"] = "2.0"
	body, _ := json.Marshal(msg)
	f.outMu.Lock()
	defer f.outMu.Unlock()
	fmt.Fprintf(f.out, "Content-Length: %d\r\n\r\n", len(body))
	f.out.Write(body)
	f.out.Flush()
}

func (f *fakeServer) reply(id json.RawMessage, result any) {
	f.send(map[string]any{"id": id, "result": result})
}

func (f *fakeServer) replyErr(id json.RawMessage, code int, msg string) {
	f.send(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (f *fakeServer) request(method string, params any) {
	f.mu.Lock()
	f.nextReq++
	id := "s" + strconv.Itoa(f.nextReq)
	f.outstanding[id] = method
	f.mu.Unlock()
	f.send(map[string]any{"id": id, "method": method, "params": params})
}

// runFakeLSP options:
//
//	log=FILE            append every message (and env) as JSON lines
//	state=FILE          start counter (crash-* options count starts)
//	crash-starts=N      exit during initialize on the first N starts
//	crash-running=N     exit crash-delay after "initialized" on the first N starts
//	init-delay=DUR      delay the initialize response
//	encoding=E          positionEncoding to announce (utf-16 default, utf-8, none)
//	sync=K              textDocumentSync change kind (2 default)
//	diag-delay=DUR      publish diagnostics DUR after open/change (default 20ms)
//	diag-burst=N        publish N times, diag-gap apart
//	no-diag=1           never publish
//	pull=1              announce diagnosticProvider and serve textDocument/diagnostic
//	ask-config=1        send server→client requests during initialize
//	hang=M1,M2          never answer these methods (until $/cancelRequest)
//	ignore-shutdown=1   ignore shutdown/exit and SIGTERM
//	child=FILE          spawn a sleeping grandchild and write its pid to FILE
//	doc-changes=1       rename answers with documentChanges (versioned)
//	ra-status=1         send experimental/serverStatus quiescent=false then true
//	progress=DUR|stuck  report work-done progress from initialize on, for DUR (or forever)
func runFakeLSP(args []string) int {
	f := &fakeServer{opts: map[string]string{}, out: bufio.NewWriter(os.Stdout),
		docs: map[string]string{}, versions: map[string]int32{}, outstanding: map[string]string{},
		hung: map[string]json.RawMessage{}}
	for _, a := range args {
		k, v, _ := strings.Cut(a, "=")
		f.opts[k] = v
	}
	if p := f.opt("log"); p != "" {
		lf, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			f.logFile = lf
			defer lf.Close()
		}
	}
	if p := f.opt("state"); p != "" {
		b, _ := os.ReadFile(p)
		f.start, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		f.start++
		os.WriteFile(p, []byte(strconv.Itoa(f.start)), 0o644)
	}
	f.log(map[string]any{"dir": "env", "env": os.Environ(), "pid": os.Getpid()})
	if f.opt("ignore-shutdown") == "1" {
		signal.Ignore(syscall.SIGTERM, os.Interrupt)
	}
	if p := f.opt("child"); p != "" {
		c := exec.Command(os.Args[0], fakeSleepFlag)
		if err := c.Start(); err == nil {
			os.WriteFile(p, []byte(strconv.Itoa(c.Process.Pid)), 0o644)
		}
	}
	f.enc = "utf-16"
	if e := f.opt("encoding"); e != "" && e != "none" {
		f.enc = e
	}
	in := bufio.NewReader(os.Stdin)
	for {
		body, err := readFrame(in, maxMessageBytes)
		if err != nil {
			f.log(map[string]any{"dir": "eof", "err": err.Error()})
			return 0
		}
		var msg wireMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		if code, exit := f.handle(&msg); exit {
			return code
		}
	}
}

func (f *fakeServer) handle(msg *wireMessage) (int, bool) {
	if msg.Method == "" {
		// Response to a server→client request.
		var id string
		_ = json.Unmarshal(msg.ID, &id)
		f.mu.Lock()
		method := f.outstanding[id]
		delete(f.outstanding, id)
		remaining := len(f.outstanding)
		initID := f.initID
		f.mu.Unlock()
		f.log(map[string]any{"dir": "resp", "id": id, "method": method, "result": msg.Result, "error": msg.Error})
		if remaining == 0 && initID != nil {
			f.mu.Lock()
			f.initID = nil
			f.mu.Unlock()
			f.reply(initID, f.initResult())
		}
		return 0, false
	}
	var params map[string]any
	_ = json.Unmarshal(msg.Params, &params)
	f.log(map[string]any{"dir": "in", "method": msg.Method, "id": msg.ID, "params": params})
	for _, h := range strings.Split(f.opt("hang"), ",") {
		if h != "" && h == msg.Method {
			f.mu.Lock()
			f.hung[string(msg.ID)] = msg.ID
			f.mu.Unlock()
			return 0, false
		}
	}
	switch msg.Method {
	case "initialize":
		if f.start > 0 && f.start <= f.optInt("crash-starts") {
			fmt.Fprintln(os.Stderr, "fake: crashing during initialize")
			return 3, true
		}
		if d := f.optDur("init-delay"); d > 0 {
			time.Sleep(d)
		}
		if pr := f.opt("progress"); pr != "" {
			// Project loading starts during initialize and is reported
			// before the initialize response, so the test is deterministic.
			f.send(map[string]any{"method": "$/progress", "params": map[string]any{"token": "load",
				"value": map[string]any{"kind": "begin", "title": "Loading project"}}})
			if pr != "stuck" {
				go func() {
					time.Sleep(f.optDur("progress"))
					f.send(map[string]any{"method": "$/progress", "params": map[string]any{"token": "load",
						"value": map[string]any{"kind": "end"}}})
				}()
			}
		}
		if f.opt("ask-config") == "1" {
			f.mu.Lock()
			f.initID = msg.ID
			f.mu.Unlock()
			f.request("workspace/configuration", map[string]any{"items": []map[string]any{
				{"section": "fake"}, {"section": "fake.nested"}, {"section": "missing"}, {"scopeUri": "file:///x"},
			}})
			f.request("window/workDoneProgress/create", map[string]any{"token": "t1"})
			f.request("client/registerCapability", map[string]any{"registrations": []map[string]any{
				{"id": "w", "method": "workspace/didChangeWatchedFiles"}}})
			f.request("workspace/applyEdit", map[string]any{"edit": map[string]any{}})
			f.request("fake/unknownMethod", nil)
			return 0, false
		}
		f.reply(msg.ID, f.initResult())
	case "initialized":
		if f.opt("ra-status") == "1" {
			f.send(map[string]any{"method": "experimental/serverStatus", "params": map[string]any{"health": "ok", "quiescent": false}})
			go func() {
				time.Sleep(300 * time.Millisecond)
				f.send(map[string]any{"method": "experimental/serverStatus", "params": map[string]any{"health": "ok", "quiescent": true}})
			}()
		}
		if f.start > 0 && f.start <= f.optInt("crash-running") {
			go func() {
				time.Sleep(f.optDur("crash-delay"))
				fmt.Fprintln(os.Stderr, "fake: crashing while running")
				os.Exit(4)
			}()
		}
	case "shutdown":
		if f.opt("ignore-shutdown") == "1" {
			return 0, false
		}
		f.reply(msg.ID, nil)
	case "exit":
		if f.opt("ignore-shutdown") == "1" {
			return 0, false
		}
		return 0, true
	case "$/cancelRequest":
		id := fmt.Sprint(params["id"])
		f.mu.Lock()
		raw, ok := f.hung[id]
		delete(f.hung, id)
		f.mu.Unlock()
		if ok {
			f.replyErr(raw, codeRequestCancelled, "cancelled")
		}
	case "textDocument/didOpen":
		td := params["textDocument"].(map[string]any)
		uri := td["uri"].(string)
		f.mu.Lock()
		f.docs[uri] = td["text"].(string)
		f.versions[uri] = int32(td["version"].(float64))
		f.mu.Unlock()
		f.scheduleDiagnostics(uri)
	case "textDocument/didChange":
		td := params["textDocument"].(map[string]any)
		uri := td["uri"].(string)
		f.mu.Lock()
		text := f.docs[uri]
		for _, c := range params["contentChanges"].([]any) {
			ch := c.(map[string]any)
			if r, ok := ch["range"].(map[string]any); ok {
				s := f.offset(text, r["start"].(map[string]any))
				e := f.offset(text, r["end"].(map[string]any))
				text = text[:s] + ch["text"].(string) + text[e:]
			} else {
				text = ch["text"].(string)
			}
		}
		f.docs[uri] = text
		f.versions[uri] = int32(td["version"].(float64))
		f.mu.Unlock()
		f.scheduleDiagnostics(uri)
	case "textDocument/didClose":
		uri := params["textDocument"].(map[string]any)["uri"].(string)
		f.mu.Lock()
		delete(f.docs, uri)
		f.mu.Unlock()
	case "fake/getText":
		uri := params["uri"].(string)
		f.mu.Lock()
		text, ok := f.docs[uri]
		f.mu.Unlock()
		if !ok {
			f.reply(msg.ID, nil)
		} else {
			f.reply(msg.ID, text)
		}
	case "textDocument/definition":
		uri, word, _ := f.wordAt(params)
		if word == "" {
			f.reply(msg.ID, nil)
			return 0, false
		}
		f.reply(msg.ID, f.findDecl(uri, word))
	case "textDocument/references":
		_, word, _ := f.wordAt(params)
		f.reply(msg.ID, f.occurrences(word))
	case "textDocument/prepareRename":
		_, word, rng := f.wordAt(params)
		if word == "" || word == "keyword" {
			f.reply(msg.ID, nil)
			return 0, false
		}
		f.reply(msg.ID, rng)
	case "textDocument/rename":
		_, word, _ := f.wordAt(params)
		newName := params["newName"].(string)
		f.reply(msg.ID, f.renameEdit(word, newName))
	case "textDocument/documentSymbol":
		uri := params["textDocument"].(map[string]any)["uri"].(string)
		f.reply(msg.ID, f.symbols(uri))
	case "workspace/symbol":
		f.reply(msg.ID, f.workspaceSymbols(params["query"].(string)))
	case "textDocument/diagnostic":
		uri := params["textDocument"].(map[string]any)["uri"].(string)
		f.mu.Lock()
		text := f.docs[uri]
		f.mu.Unlock()
		f.reply(msg.ID, map[string]any{"kind": "full", "items": f.diagnosticsFor(text, 0)})
	default:
		if msg.hasID() {
			f.replyErr(msg.ID, codeMethodNotFound, "fake: no "+msg.Method)
		}
	}
	return 0, false
}

func (f *fakeServer) initResult() map[string]any {
	caps := map[string]any{
		"textDocumentSync":        map[string]any{"openClose": true, "change": 2, "save": map[string]any{"includeText": false}},
		"documentSymbolProvider":  true,
		"definitionProvider":      true,
		"referencesProvider":      true,
		"renameProvider":          map[string]any{"prepareProvider": true},
		"workspaceSymbolProvider": true,
	}
	if s := f.opt("sync"); s != "" {
		n, _ := strconv.Atoi(s)
		caps["textDocumentSync"] = n
	}
	if f.opt("encoding") != "none" {
		caps["positionEncoding"] = f.enc
	}
	if f.opt("pull") == "1" {
		caps["diagnosticProvider"] = map[string]any{"interFileDependencies": false, "workspaceDiagnostics": false}
	}
	return map[string]any{"capabilities": caps, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
}

// units returns the length of s in the announced encoding (independent of
// the production conversion code).
func (f *fakeServer) units(s string) int {
	if f.enc == "utf-8" {
		return len(s)
	}
	return len(utf16.Encode([]rune(s)))
}

// offset converts an LSP position to a byte offset in text.
func (f *fakeServer) offset(text string, pos map[string]any) int {
	line, char := int(pos["line"].(float64)), int(pos["character"].(float64))
	lines := strings.SplitAfter(text, "\n")
	off := 0
	for i := 0; i < line && i < len(lines); i++ {
		off += len(lines[i])
	}
	if line >= len(lines) {
		return len(text)
	}
	l := strings.TrimRight(lines[line], "\r\n")
	if f.enc == "utf-8" {
		if char > len(l) {
			char = len(l)
		}
		return off + char
	}
	u := 0
	for i, r := range l {
		if u >= char {
			return off + i
		}
		u += len(utf16.Encode([]rune{r}))
	}
	return off + len(l)
}

// pos converts a byte offset in text to an LSP position.
func (f *fakeServer) pos(text string, off int) map[string]any {
	before := text[:off]
	line := strings.Count(before, "\n")
	ls := strings.LastIndexByte(before, '\n') + 1
	return map[string]any{"line": line, "character": f.units(text[ls:off])}
}

func (f *fakeServer) rangeOf(text string, start, end int) map[string]any {
	return map[string]any{"start": f.pos(text, start), "end": f.pos(text, end)}
}

func isWordRune(r rune) bool {
	return r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= 0x80
}

func (f *fakeServer) wordAt(params map[string]any) (string, string, map[string]any) {
	uri := params["textDocument"].(map[string]any)["uri"].(string)
	f.mu.Lock()
	text := f.docs[uri]
	f.mu.Unlock()
	off := f.offset(text, params["position"].(map[string]any))
	s, e := off, off
	for s > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:s])
		if !isWordRune(r) {
			break
		}
		s -= size
	}
	for e < len(text) {
		r, size := utf8.DecodeRuneInString(text[e:])
		if !isWordRune(r) {
			break
		}
		e += size
	}
	return uri, text[s:e], f.rangeOf(text, s, e)
}

func wordIndexes(text, word string) []int {
	var out []int
	for i := 0; i+len(word) <= len(text); {
		j := strings.Index(text[i:], word)
		if j < 0 {
			break
		}
		j += i
		before, _ := utf8.DecodeLastRuneInString(text[:j])
		after, _ := utf8.DecodeRuneInString(text[j+len(word):])
		if (j == 0 || !isWordRune(before)) && (j+len(word) == len(text) || !isWordRune(after)) {
			out = append(out, j)
		}
		i = j + len(word)
	}
	return out
}

func (f *fakeServer) sortedURIs() []string {
	uris := make([]string, 0, len(f.docs))
	for u := range f.docs {
		uris = append(uris, u)
	}
	for i := 1; i < len(uris); i++ {
		for j := i; j > 0 && uris[j] < uris[j-1]; j-- {
			uris[j], uris[j-1] = uris[j-1], uris[j]
		}
	}
	return uris
}

// findDecl returns the "func <word>" declaration, preferring uri.
func (f *fakeServer) findDecl(uri, word string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	order := append([]string{uri}, f.sortedURIs()...)
	for _, u := range order {
		text := f.docs[u]
		if i := strings.Index(text, "func "+word); i >= 0 {
			s := i + len("func ")
			return []any{map[string]any{"uri": u, "range": f.rangeOf(text, s, s+len(word))}}
		}
	}
	return nil
}

func (f *fakeServer) occurrences(word string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []any{}
	for _, u := range f.sortedURIs() {
		text := f.docs[u]
		for _, i := range wordIndexes(text, word) {
			out = append(out, map[string]any{"uri": u, "range": f.rangeOf(text, i, i+len(word))})
		}
	}
	return out
}

func (f *fakeServer) renameEdit(word, newName string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opt("doc-changes") == "1" {
		var changes []any
		for _, u := range f.sortedURIs() {
			text := f.docs[u]
			var edits []any
			for _, i := range wordIndexes(text, word) {
				edits = append(edits, map[string]any{"range": f.rangeOf(text, i, i+len(word)), "newText": newName})
			}
			if len(edits) > 0 {
				changes = append(changes, map[string]any{
					"textDocument": map[string]any{"uri": u, "version": f.versions[u] + int32(f.optInt("version-skew"))},
					"edits":        edits,
				})
			}
		}
		return map[string]any{"documentChanges": changes}
	}
	changes := map[string]any{}
	for _, u := range f.sortedURIs() {
		text := f.docs[u]
		var edits []any
		for _, i := range wordIndexes(text, word) {
			edits = append(edits, map[string]any{"range": f.rangeOf(text, i, i+len(word)), "newText": newName})
		}
		if len(edits) > 0 {
			changes[u] = edits
		}
	}
	return map[string]any{"changes": changes}
}

func (f *fakeServer) symbols(uri string) []any {
	f.mu.Lock()
	text := f.docs[uri]
	f.mu.Unlock()
	out := []any{}
	off := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		if strings.HasPrefix(line, "func ") {
			name := strings.FieldsFunc(line[5:], func(r rune) bool { return !isWordRune(r) })[0]
			end := off + len(strings.TrimRight(line, "\r\n"))
			out = append(out, map[string]any{
				"name": name, "kind": 12, "detail": "fake",
				"range":          f.rangeOf(text, off, end),
				"selectionRange": f.rangeOf(text, off+5, off+5+len(name)),
			})
		}
		off += len(line)
	}
	return out
}

func (f *fakeServer) workspaceSymbols(query string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []any{}
	for _, u := range f.sortedURIs() {
		text := f.docs[u]
		if i := strings.Index(text, "func "+query); i >= 0 {
			end := i + len("func "+query)
			out = append(out, map[string]any{"name": query, "kind": 12,
				"location": map[string]any{"uri": u, "range": f.rangeOf(text, i, end)}})
		}
	}
	return out
}

// diagnosticsFor reports one error per occurrence of "ERROR" (message
// carries the burst number).
func (f *fakeServer) diagnosticsFor(text string, burst int) []any {
	out := []any{}
	for _, i := range wordIndexes(text, "ERROR") {
		out = append(out, map[string]any{
			"range":    f.rangeOf(text, i, i+5),
			"severity": 1,
			"source":   "fake",
			"code":     42,
			"message":  fmt.Sprintf("bad thing #%d", burst),
		})
	}
	return out
}

func (f *fakeServer) scheduleDiagnostics(uri string) {
	if f.opt("no-diag") == "1" || f.opt("pull") == "1" {
		return
	}
	delay := 20 * time.Millisecond
	if d := f.optDur("diag-delay"); d > 0 {
		delay = d
	}
	burst := f.optInt("diag-burst")
	if burst < 1 {
		burst = 1
	}
	gap := f.optDur("diag-gap")
	go func() {
		time.Sleep(delay)
		for b := 1; b <= burst; b++ {
			if b > 1 {
				time.Sleep(gap)
			}
			f.mu.Lock()
			text, ok := f.docs[uri]
			version := f.versions[uri]
			f.mu.Unlock()
			if !ok {
				return
			}
			f.send(map[string]any{"method": "textDocument/publishDiagnostics", "params": map[string]any{
				"uri": uri, "version": version, "diagnostics": f.diagnosticsFor(text, b),
			}})
		}
	}()
}
