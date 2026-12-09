package codeintel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ts "github.com/odvcencio/gotreesitter"
	tsgo "github.com/odvcencio/gotreesitter/grammars/go"
	tsjavascript "github.com/odvcencio/gotreesitter/grammars/javascript"
	tspython "github.com/odvcencio/gotreesitter/grammars/python"
	tsruntime "github.com/odvcencio/gotreesitter/grammars/runtime"
	tsrust "github.com/odvcencio/gotreesitter/grammars/rust"
	tstsx "github.com/odvcencio/gotreesitter/grammars/tsx"
	tstypescript "github.com/odvcencio/gotreesitter/grammars/typescript"
)

// Tree-sitter limits: outlines are a fast, bounded fallback that runs in
// the daemon, inside its 80 MB RSS budget. A 1 MiB source peaks at roughly
// 20–30 MiB of parser heap; parses run one at a time; larger files and
// parses that stop early go to the language server when one is configured.
const (
	maxOutlineBytes    = 1 << 20
	tsMemoryBudget     = 32 << 20
	maxSymbolDetailLen = 200
)

// tsParseTimeout bounds one parse (a var so race-instrumented test builds,
// several times slower, can scale it).
var tsParseTimeout = 3 * time.Second

// errParseIncomplete marks a parse tree-sitter stopped early (timeout,
// cancellation, memory budget, internal limits): its outline would be
// partial or empty, so it is reported instead.
var errParseIncomplete = errors.New("codeintel: tree-sitter parse incomplete")

// errOutlineTooLarge marks a file above maxOutlineBytes.
var errOutlineTooLarge = errors.New("codeintel: file too large for a tree-sitter outline")

// ErrUnsupported is returned when neither a language server nor a
// tree-sitter grammar handles a file.
var ErrUnsupported = errors.New("codeintel: unsupported file type")

// tsGrammar identifies one built-in grammar. Grammars are decoded on first
// use (the per-language packages only register a blob reader at init).
type tsGrammar int

const (
	tsNone tsGrammar = iota
	tsGo
	tsTypeScript
	tsTSX
	tsJavaScript
	tsPython
	tsRust
	tsGrammarCount
)

func (g tsGrammar) String() string {
	switch g {
	case tsGo:
		return "go"
	case tsTypeScript:
		return "typescript"
	case tsTSX:
		return "tsx"
	case tsJavaScript:
		return "javascript"
	case tsPython:
		return "python"
	case tsRust:
		return "rust"
	}
	return ""
}

func (g tsGrammar) language() *ts.Language {
	switch g {
	case tsGo:
		return tsgo.Language()
	case tsTypeScript:
		return tstypescript.Language()
	case tsTSX:
		return tstsx.Language()
	case tsJavaScript:
		return tsjavascript.Language()
	case tsPython:
		return tspython.Language()
	case tsRust:
		return tsrust.Language()
	}
	return nil
}

// grammarFor maps a file extension to a built-in grammar.
func grammarFor(path string) tsGrammar {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return tsGo
	case ".ts", ".mts", ".cts":
		return tsTypeScript
	case ".tsx":
		return tsTSX
	case ".js", ".jsx", ".mjs", ".cjs":
		return tsJavaScript
	case ".py", ".pyi":
		return tsPython
	case ".rs":
		return tsRust
	}
	return tsNone
}

// treeSitter tracks grammar use so idle grammars can be unloaded by Sweep.
type treeSitter struct {
	lastUse [tsGrammarCount]atomic.Int64 // unix nanos, 0 = never loaded
	mu      sync.Mutex                   // serialises load/unload per process
	parse   chan struct{}                // one parse at a time (memory bound)
	once    sync.Once
}

// acquire takes the parse slot or gives up with ctx.
func (t *treeSitter) acquire(ctx context.Context) error {
	t.once.Do(func() { t.parse = make(chan struct{}, 1) })
	select {
	case t.parse <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *treeSitter) release() { <-t.parse }

func (t *treeSitter) load(g tsGrammar) (lang *ts.Language, err error) {
	defer func() {
		if r := recover(); r != nil {
			lang, err = nil, fmt.Errorf("codeintel: load %s grammar: %v", g, r)
		}
	}()
	t.mu.Lock()
	defer t.mu.Unlock()
	lang = g.language()
	if lang == nil {
		return nil, fmt.Errorf("codeintel: %s grammar unavailable", g)
	}
	t.lastUse[g].Store(time.Now().UnixNano())
	return lang, nil
}

// sweep unloads grammars unused for longer than ttl and returns how many.
func (t *treeSitter) sweep(now time.Time, ttl time.Duration) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for g := tsGo; g < tsGrammarCount; g++ {
		last := t.lastUse[g].Load()
		if last == 0 || now.Sub(time.Unix(0, last)) <= ttl {
			continue
		}
		if tsruntime.UnloadEmbeddedLanguage(g.String() + ".bin") {
			n++
		}
		t.lastUse[g].Store(0)
	}
	return n
}

// loaded reports the grammars currently decoded (tests, status).
func (t *treeSitter) loaded() []string {
	var out []string
	for g := tsGo; g < tsGrammarCount; g++ {
		if t.lastUse[g].Load() != 0 {
			out = append(out, g.String())
		}
	}
	return out
}

// tsSymbol is an outline entry with byte offsets.
type tsSymbol struct {
	name, kind, detail string
	start, end         int // full declaration
	nameStart, nameEnd int // the name (selection range)
	children           []tsSymbol
}

// outline parses src and returns its symbol tree.
func (t *treeSitter) outline(ctx context.Context, g tsGrammar, src []byte) ([]tsSymbol, error) {
	if len(src) > maxOutlineBytes {
		return nil, fmt.Errorf("%w: %d bytes (limit %d)", errOutlineTooLarge, len(src), maxOutlineBytes)
	}
	lang, err := t.load(g)
	if err != nil {
		return nil, err
	}
	if err := t.acquire(ctx); err != nil {
		return nil, err
	}
	defer t.release()
	p := ts.NewParser(lang)
	p.SetTimeoutMicros(uint64(tsParseTimeout / time.Microsecond))
	p.SetMemoryBudgetBytes(tsMemoryBudget)
	var cancelFlag uint32
	p.SetCancellationFlag(&cancelFlag)
	stop := context.AfterFunc(ctx, func() { atomic.StoreUint32(&cancelFlag, 1) })
	defer stop()
	tree, err := p.Parse(src)
	if err != nil {
		return nil, fmt.Errorf("codeintel: parse %s: %w", g, err)
	}
	defer tree.Release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tree.ParseStoppedEarly() {
		return nil, fmt.Errorf("%w (%s, %s)", errParseIncomplete, g, tree.ParseStopReason())
	}
	w := &tsWalker{lang: lang, src: src}
	root := tree.RootNode()
	if root == nil {
		return nil, nil
	}
	switch g {
	case tsGo:
		return w.goFile(root), nil
	case tsTypeScript, tsTSX, tsJavaScript:
		return w.jsBlock(root), nil
	case tsPython:
		return w.pyBlock(root, false), nil
	case tsRust:
		return w.rsItems(root, false), nil
	}
	return nil, ErrUnsupported
}

// tsWalker holds the per-parse state shared by the language walkers.
type tsWalker struct {
	lang *ts.Language
	src  []byte
}

func (w *tsWalker) typ(n *ts.Node) string { return n.Type(w.lang) }

func (w *tsWalker) text(n *ts.Node) string {
	if n == nil {
		return ""
	}
	return n.Text(w.src)
}

func (w *tsWalker) field(n *ts.Node, name string) *ts.Node { return n.ChildByFieldName(name, w.lang) }

// fields returns every named child of n stored under field name (separator
// tokens between repeated fields are skipped).
func (w *tsWalker) fields(n *ts.Node, name string) []*ts.Node {
	var out []*ts.Node
	for i := 0; i < n.ChildCount(); i++ {
		if n.FieldNameForChild(i, w.lang) == name {
			if c := n.Child(i); c != nil && c.IsNamed() {
				out = append(out, c)
			}
		}
	}
	return out
}

func (w *tsWalker) named(n *ts.Node) []*ts.Node {
	cnt := n.NamedChildCount()
	out := make([]*ts.Node, 0, cnt)
	for i := 0; i < cnt; i++ {
		if c := n.NamedChild(i); c != nil {
			out = append(out, c)
		}
	}
	return out
}

// hasToken reports an anonymous child token (keyword) of n.
func (w *tsWalker) hasToken(n *ts.Node, tok string) bool {
	for i := 0; i < n.ChildCount(); i++ {
		c := n.Child(i)
		if c != nil && !c.IsNamed() && w.typ(c) == tok {
			return true
		}
	}
	return false
}

func (w *tsWalker) sym(decl, name *ts.Node, nameText, kind, detail string) tsSymbol {
	s := tsSymbol{name: nameText, kind: kind, detail: detail,
		start: int(decl.StartByte()), end: int(decl.EndByte())}
	if name != nil {
		s.nameStart, s.nameEnd = int(name.StartByte()), int(name.EndByte())
	} else {
		s.nameStart, s.nameEnd = s.start, s.start
	}
	return s
}

// signature returns the declaration text up to (excluding) body, with
// whitespace collapsed and bounded in length.
func (w *tsWalker) signature(decl, body *ts.Node) string {
	end := decl.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	return collapse(string(w.src[decl.StartByte():end]))
}

func collapse(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, " {:=;")
	if len(s) > maxSymbolDetailLen {
		cut := maxSymbolDetailLen
		for cut > 0 && s[cut]&0xC0 == 0x80 {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// ---- Go ------------------------------------------------------------------

func (w *tsWalker) goFile(root *ts.Node) []tsSymbol {
	var out []tsSymbol
	for _, c := range w.named(root) {
		switch w.typ(c) {
		case "function_declaration":
			name := w.field(c, "name")
			out = append(out, w.sym(c, name, w.text(name), "function", w.signature(c, w.field(c, "body"))))
		case "method_declaration":
			name := w.field(c, "name")
			out = append(out, w.sym(c, name, w.text(name), "method", w.signature(c, w.field(c, "body"))))
		case "type_declaration":
			for _, spec := range w.named(c) {
				out = append(out, w.goTypeSpec(spec)...)
			}
		case "const_declaration", "var_declaration":
			kind := "constant"
			if w.typ(c) == "var_declaration" {
				kind = "variable"
			}
			out = append(out, w.goValueSpecs(c, kind)...)
		case "ERROR":
			out = append(out, w.goFile(c)...)
		}
	}
	return out
}

func (w *tsWalker) goTypeSpec(spec *ts.Node) []tsSymbol {
	switch w.typ(spec) {
	case "type_spec", "type_alias":
	default:
		return nil
	}
	name := w.field(spec, "name")
	typ := w.field(spec, "type")
	kind, detail := "type", collapse(w.text(typ))
	var children []tsSymbol
	if w.typ(spec) == "type_alias" {
		detail = "= " + detail
	} else if typ != nil {
		switch w.typ(typ) {
		case "struct_type":
			kind, detail = "struct", ""
			for _, list := range w.named(typ) {
				if w.typ(list) == "field_declaration_list" {
					for _, fd := range w.named(list) {
						if w.typ(fd) == "field_declaration" {
							children = append(children, w.goField(fd)...)
						}
					}
				}
			}
		case "interface_type":
			kind, detail = "interface", ""
			for _, el := range w.named(typ) {
				switch w.typ(el) {
				case "method_elem", "method_spec":
					mn := w.field(el, "name")
					children = append(children, w.sym(el, mn, w.text(mn), "method", collapse(w.text(el))))
				case "comment":
				default:
					// Embedded interface (a plain, possibly qualified type
					// name); type-set unions and ~T constraints are skipped.
					text := collapse(w.text(el))
					if text == "" || strings.ContainsAny(text, "|~ [(") {
						continue
					}
					name := text
					if i := strings.LastIndexByte(name, '.'); i >= 0 {
						name = name[i+1:]
					}
					children = append(children, w.sym(el, el, name, "interface", text))
				}
			}
		}
	}
	s := w.sym(spec, name, w.text(name), kind, detail)
	s.children = children
	return []tsSymbol{s}
}

func (w *tsWalker) goField(fd *ts.Node) []tsSymbol {
	typ := w.field(fd, "type")
	names := w.fields(fd, "name")
	if len(names) == 0 && typ != nil {
		// Embedded field: named after its type.
		embedded := strings.TrimPrefix(w.text(typ), "*")
		if i := strings.LastIndexByte(embedded, '.'); i >= 0 {
			embedded = embedded[i+1:]
		}
		return []tsSymbol{w.sym(fd, typ, embedded, "field", collapse(w.text(typ)))}
	}
	out := make([]tsSymbol, 0, len(names))
	for _, n := range names {
		out = append(out, w.sym(fd, n, w.text(n), "field", collapse(w.text(typ))))
	}
	return out
}

func (w *tsWalker) goValueSpecs(decl *ts.Node, kind string) []tsSymbol {
	var out []tsSymbol
	for _, spec := range w.named(decl) {
		switch w.typ(spec) {
		case "const_spec", "var_spec":
			detail := collapse(w.text(w.field(spec, "type")))
			for _, n := range w.fields(spec, "name") {
				out = append(out, w.sym(spec, n, w.text(n), kind, detail))
			}
		case "var_spec_list", "const_spec_list":
			out = append(out, w.goValueSpecs(spec, kind)...)
		}
	}
	return out
}

// ---- TypeScript / TSX / JavaScript ---------------------------------------

func (w *tsWalker) jsBlock(n *ts.Node) []tsSymbol {
	var out []tsSymbol
	for _, c := range w.named(n) {
		out = append(out, w.jsDecl(c, c)...)
	}
	return out
}

// jsDecl handles one statement; outer is the node whose range the symbol
// takes (the export statement around a declaration).
func (w *tsWalker) jsDecl(c, outer *ts.Node) []tsSymbol {
	switch w.typ(c) {
	case "export_statement":
		if d := w.field(c, "declaration"); d != nil {
			return w.jsDecl(d, c)
		}
		if v := w.field(c, "value"); v != nil {
			switch w.typ(v) {
			case "function_expression", "function", "generator_function", "arrow_function":
				name := w.field(v, "name")
				label := "default"
				if name != nil {
					label = w.text(name)
				}
				return []tsSymbol{w.sym(c, name, label, "function", w.signature(v, w.field(v, "body")))}
			case "class":
				return []tsSymbol{w.jsClass(v, c, "default")}
			}
		}
		return nil
	case "function_declaration", "generator_function_declaration", "function_signature":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(outer, name, w.text(name), "function", w.signature(c, w.field(c, "body")))}
	case "class_declaration", "abstract_class_declaration", "class":
		return []tsSymbol{w.jsClass(c, outer, "")}
	case "interface_declaration":
		name := w.field(c, "name")
		s := w.sym(outer, name, w.text(name), "interface", "")
		if body := w.field(c, "body"); body != nil {
			s.children = w.jsMembers(body)
		}
		return []tsSymbol{s}
	case "type_alias_declaration":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(outer, name, w.text(name), "type", collapse(w.text(w.field(c, "value"))))}
	case "enum_declaration":
		name := w.field(c, "name")
		s := w.sym(outer, name, w.text(name), "enum", "")
		if body := w.field(c, "body"); body != nil {
			for _, m := range w.named(body) {
				switch w.typ(m) {
				case "property_identifier", "string":
					s.children = append(s.children, w.sym(m, m, strings.Trim(w.text(m), `"'`), "enumMember", ""))
				case "enum_assignment":
					mn := w.field(m, "name")
					s.children = append(s.children, w.sym(m, mn, strings.Trim(w.text(mn), `"'`), "enumMember", collapse(w.text(w.field(m, "value")))))
				}
			}
		}
		return []tsSymbol{s}
	case "lexical_declaration", "variable_declaration":
		isConst := w.typ(c) == "lexical_declaration" && w.hasToken(c, "const")
		var out []tsSymbol
		for _, d := range w.named(c) {
			if w.typ(d) != "variable_declarator" {
				continue
			}
			name := w.field(d, "name")
			if name == nil || w.typ(name) != "identifier" {
				continue
			}
			value := w.field(d, "value")
			kind, detail := "variable", ""
			if isConst {
				kind = "constant"
			}
			if value != nil {
				switch w.typ(value) {
				case "arrow_function", "function_expression", "function", "generator_function":
					kind, detail = "function", w.signature(value, w.field(value, "body"))
				case "class":
					cls := w.jsClass(value, d, w.text(name))
					cls.nameStart, cls.nameEnd = int(name.StartByte()), int(name.EndByte())
					out = append(out, cls)
					continue
				}
			}
			if detail == "" {
				detail = collapse(w.text(w.field(d, "type")))
			}
			rangeNode := d
			if len(w.named(c)) == 1 {
				rangeNode = outer
			}
			out = append(out, w.sym(rangeNode, name, w.text(name), kind, detail))
		}
		return out
	case "internal_module", "module":
		name := w.field(c, "name")
		kind := "namespace"
		if w.typ(c) == "module" {
			kind = "module"
		}
		s := w.sym(outer, name, strings.Trim(w.text(name), `"'`), kind, "")
		if body := w.field(c, "body"); body != nil {
			s.children = w.jsBlock(body)
		}
		return []tsSymbol{s}
	case "assignment_expression":
		// CommonJS / prototype style: exports.f = function () {...},
		// module.exports.C = class {...}, Foo.prototype.m = () => ...
		left, right := w.field(c, "left"), w.field(c, "right")
		if left == nil || right == nil {
			return nil
		}
		nameNode := left
		if w.typ(left) == "member_expression" {
			nameNode = w.field(left, "property")
		}
		if nameNode == nil || (w.typ(nameNode) != "identifier" && w.typ(nameNode) != "property_identifier") {
			return nil
		}
		switch w.typ(right) {
		case "function_expression", "function", "generator_function", "arrow_function":
			return []tsSymbol{w.sym(outer, nameNode, w.text(nameNode), "function", w.signature(c, w.field(right, "body")))}
		case "class":
			cls := w.jsClass(right, outer, w.text(nameNode))
			cls.nameStart, cls.nameEnd = int(nameNode.StartByte()), int(nameNode.EndByte())
			return []tsSymbol{cls}
		}
		return nil
	case "expression_statement":
		var out []tsSymbol
		for _, d := range w.named(c) {
			out = append(out, w.jsDecl(d, c)...)
		}
		return out
	case "ambient_declaration", "ERROR":
		var out []tsSymbol
		for _, d := range w.named(c) {
			out = append(out, w.jsDecl(d, d)...)
		}
		return out
	}
	return nil
}

func (w *tsWalker) jsClass(c, outer *ts.Node, fallbackName string) tsSymbol {
	name := w.field(c, "name")
	label := w.text(name)
	if label == "" {
		label = fallbackName
	}
	heritage := ""
	for _, ch := range w.named(c) {
		if w.typ(ch) == "class_heritage" {
			heritage = collapse(w.text(ch))
		}
	}
	s := w.sym(outer, name, label, "class", heritage)
	if body := w.field(c, "body"); body != nil {
		s.children = w.jsMembers(body)
	}
	return s
}

func (w *tsWalker) jsMembers(body *ts.Node) []tsSymbol {
	var out []tsSymbol
	for _, m := range w.named(body) {
		switch w.typ(m) {
		case "method_definition", "method_signature", "abstract_method_signature":
			name := w.field(m, "name")
			kind := "method"
			switch {
			case w.text(name) == "constructor":
				kind = "constructor"
			case w.hasToken(m, "get") || w.hasToken(m, "set"):
				kind = "property"
			}
			out = append(out, w.sym(m, name, w.text(name), kind, w.signature(m, w.field(m, "body"))))
		case "public_field_definition", "field_definition", "property_signature":
			name := w.field(m, "name")
			if name == nil {
				name = w.field(m, "property")
			}
			kind, detail := "property", collapse(w.text(w.field(m, "type")))
			if v := w.field(m, "value"); v != nil && (w.typ(v) == "arrow_function" || w.typ(v) == "function_expression") {
				kind, detail = "method", w.signature(v, w.field(v, "body"))
			}
			out = append(out, w.sym(m, name, w.text(name), kind, strings.TrimPrefix(detail, ": ")))
		}
	}
	return out
}

// ---- Python --------------------------------------------------------------

func (w *tsWalker) pyBlock(n *ts.Node, inClass bool) []tsSymbol {
	var out []tsSymbol
	for _, c := range w.named(n) {
		out = append(out, w.pyStmt(c, c, inClass)...)
	}
	return out
}

func (w *tsWalker) pyStmt(c, outer *ts.Node, inClass bool) []tsSymbol {
	switch w.typ(c) {
	case "function_definition":
		name := w.field(c, "name")
		kind := "function"
		if inClass {
			kind = "method"
			if w.text(name) == "__init__" {
				kind = "constructor"
			}
		}
		return []tsSymbol{w.sym(outer, name, w.text(name), kind, w.signature(c, w.field(c, "body")))}
	case "class_definition":
		name := w.field(c, "name")
		s := w.sym(outer, name, w.text(name), "class", collapse(w.text(w.field(c, "superclasses"))))
		if body := w.field(c, "body"); body != nil {
			s.children = w.pyBlock(body, true)
		}
		return []tsSymbol{s}
	case "decorated_definition":
		if d := w.field(c, "definition"); d != nil {
			return w.pyStmt(d, c, inClass)
		}
	case "expression_statement":
		var out []tsSymbol
		for _, a := range w.named(c) {
			if w.typ(a) == "assignment" {
				out = append(out, w.pyAssign(a, inClass)...)
			}
		}
		return out
	case "assignment":
		return w.pyAssign(c, inClass)
	case "ERROR":
		return w.pyBlock(c, inClass)
	}
	return nil
}

func (w *tsWalker) pyAssign(a *ts.Node, inClass bool) []tsSymbol {
	left := w.field(a, "left")
	if left == nil {
		return nil
	}
	var targets []*ts.Node
	switch w.typ(left) {
	case "identifier":
		targets = []*ts.Node{left}
	case "pattern_list", "tuple_pattern":
		for _, t := range w.named(left) {
			if w.typ(t) == "identifier" {
				targets = append(targets, t)
			}
		}
	}
	detail := collapse(w.text(w.field(a, "type")))
	var out []tsSymbol
	for _, t := range targets {
		name := w.text(t)
		kind := "variable"
		switch {
		case inClass:
			kind = "field"
		case name == strings.ToUpper(name) && strings.ToLower(name) != name:
			kind = "constant"
		}
		out = append(out, w.sym(a, t, name, kind, detail))
	}
	return out
}

// ---- Rust ----------------------------------------------------------------

func (w *tsWalker) rsItems(n *ts.Node, inImpl bool) []tsSymbol {
	var out []tsSymbol
	for _, c := range w.named(n) {
		out = append(out, w.rsItem(c, inImpl)...)
	}
	return out
}

func (w *tsWalker) rsItem(c *ts.Node, inImpl bool) []tsSymbol {
	switch w.typ(c) {
	case "function_item", "function_signature_item":
		name := w.field(c, "name")
		kind := "function"
		if inImpl {
			kind = "method"
		}
		return []tsSymbol{w.sym(c, name, w.text(name), kind, w.signature(c, w.field(c, "body")))}
	case "struct_item", "union_item":
		name := w.field(c, "name")
		s := w.sym(c, name, w.text(name), "struct", "")
		if body := w.field(c, "body"); body != nil && w.typ(body) == "field_declaration_list" {
			s.children = w.rsFields(body)
		}
		return []tsSymbol{s}
	case "enum_item":
		name := w.field(c, "name")
		s := w.sym(c, name, w.text(name), "enum", "")
		if body := w.field(c, "body"); body != nil {
			for _, v := range w.named(body) {
				if w.typ(v) == "enum_variant" {
					vn := w.field(v, "name")
					s.children = append(s.children, w.sym(v, vn, w.text(vn), "enumMember", ""))
				}
			}
		}
		return []tsSymbol{s}
	case "trait_item":
		name := w.field(c, "name")
		s := w.sym(c, name, w.text(name), "interface", "")
		if body := w.field(c, "body"); body != nil {
			s.children = w.rsItems(body, true)
		}
		return []tsSymbol{s}
	case "impl_item":
		typ := w.field(c, "type")
		label := "impl " + collapse(w.text(typ))
		if tr := w.field(c, "trait"); tr != nil {
			label = "impl " + collapse(w.text(tr)) + " for " + collapse(w.text(typ))
		}
		s := w.sym(c, typ, label, "impl", "")
		if body := w.field(c, "body"); body != nil {
			s.children = w.rsItems(body, true)
		}
		return []tsSymbol{s}
	case "mod_item":
		name := w.field(c, "name")
		s := w.sym(c, name, w.text(name), "module", "")
		if body := w.field(c, "body"); body != nil {
			s.children = w.rsItems(body, false)
		}
		return []tsSymbol{s}
	case "const_item":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(c, name, w.text(name), "constant", collapse(w.text(w.field(c, "type"))))}
	case "static_item":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(c, name, w.text(name), "variable", collapse(w.text(w.field(c, "type"))))}
	case "type_item", "associated_type":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(c, name, w.text(name), "type", collapse(w.text(w.field(c, "type"))))}
	case "macro_definition":
		name := w.field(c, "name")
		return []tsSymbol{w.sym(c, name, w.text(name), "macro", "")}
	case "foreign_mod_item":
		if body := w.field(c, "body"); body != nil {
			return w.rsItems(body, false)
		}
	case "ERROR":
		return w.rsItems(c, inImpl)
	}
	return nil
}

func (w *tsWalker) rsFields(list *ts.Node) []tsSymbol {
	var out []tsSymbol
	for _, f := range w.named(list) {
		if w.typ(f) == "field_declaration" {
			n := w.field(f, "name")
			out = append(out, w.sym(f, n, w.text(n), "field", collapse(w.text(w.field(f, "type")))))
		}
	}
	return out
}

// findSymbol returns the first symbol (depth-first, source order) named
// name. A dotted name ("Server.Start", "Outer.Inner.m") also matches a
// nested symbol path and Go methods by receiver type.
func findSymbol(syms []tsSymbol, name string) (tsSymbol, bool) {
	if s, ok := dfsFind(syms, func(s *tsSymbol) bool { return s.name == name }); ok {
		return s, true
	}
	parts := strings.Split(name, ".")
	if len(parts) < 2 {
		return tsSymbol{}, false
	}
	var match func(list []tsSymbol, parts []string) (tsSymbol, bool)
	match = func(list []tsSymbol, parts []string) (tsSymbol, bool) {
		for _, s := range list {
			if s.name != parts[0] {
				continue
			}
			if len(parts) == 1 {
				return s, true
			}
			if r, ok := match(s.children, parts[1:]); ok {
				return r, true
			}
		}
		return tsSymbol{}, false
	}
	var found tsSymbol
	ok := false
	dfsFind(syms, func(s *tsSymbol) bool {
		if s.name == parts[0] {
			found, ok = match([]tsSymbol{*s}, parts)
		}
		return ok
	})
	if ok {
		return found, true
	}
	recv, method := parts[len(parts)-2], parts[len(parts)-1]
	return dfsFind(syms, func(s *tsSymbol) bool {
		if s.kind != "method" || s.name != method {
			return false
		}
		i := strings.IndexByte(s.detail, '(')
		if i < 0 {
			return false
		}
		j := strings.IndexByte(s.detail[i:], ')')
		return j > 0 && findWord([]byte(s.detail[i:i+j]), recv, 0) >= 0
	})
}

func dfsFind(list []tsSymbol, pred func(*tsSymbol) bool) (tsSymbol, bool) {
	for i := range list {
		if pred(&list[i]) {
			return list[i], true
		}
		if r, ok := dfsFind(list[i].children, pred); ok {
			return r, true
		}
	}
	return tsSymbol{}, false
}
