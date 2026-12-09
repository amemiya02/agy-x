package codeintel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amemiya02/agy-x/internal/paths"
)

// Location is a span in a file. Lines and columns are 1-based; columns count
// UTF-8 bytes (LSP UTF-16 offsets are converted). Path is absolute; files
// inside the workspace use the caller's spelling of the workspace root.
type Location struct {
	Path                             string
	Line, Column, EndLine, EndColumn int
}

// Symbol is one outline entry.
type Symbol struct {
	Name, Kind, Detail string
	Range              Location
	Children           []Symbol
}

// Diagnostic is one language-server diagnostic.
type Diagnostic struct {
	Path                            string
	Range                           Location
	Severity, Source, Code, Message string
}

// Query designates a position: Line/Column (1-based, UTF-8 byte column), or
// Symbol on Line, or — with Line == 0 — the first declaration of Symbol in
// the file (tree-sitter), else the best workspace/symbol match.
type Query struct {
	Path         string // absolute or workspace-relative
	Line, Column int    // 1-based; 0 = resolve Symbol
	Symbol       string // name to locate (first declaration via tree-sitter, else workspace/symbol)
}

// Outline returns the symbols of a file. A running language server answers
// when one is up for the file (engine "lsp"); otherwise the in-process
// tree-sitter engine does (engine "treesitter") without spawning a server.
// Files without a built-in grammar fall back to spawning their server.
func (p *Pool) Outline(ctx context.Context, ws, path string) ([]Symbol, string, error) {
	if p.isClosed() {
		return nil, "", ErrClosed
	}
	t, err := p.resolveTarget(ws, path)
	if err != nil {
		return nil, "", err
	}
	if fi, err := os.Stat(t.path); err != nil {
		return nil, "", err
	} else if fi.IsDir() {
		return nil, "", fmt.Errorf("codeintel: %s is a directory", path)
	}
	if s := p.runningServer(t); s != nil {
		syms, err := p.lspOutline(ctx, t)
		if err == nil {
			return syms, "lsp", nil
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		p.log.Debug("codeintel: LSP outline failed; using tree-sitter", "path", t.path, "err", err)
	}
	if t.grammar != tsNone {
		src, err := os.ReadFile(t.path)
		if err != nil {
			return nil, "", err
		}
		syms, err := p.ts.outline(ctx, t.grammar, src)
		if err == nil {
			idx := newTextIndex(src)
			return convertTSSymbols(syms, idx, t.outPath(t.path)), "treesitter", nil
		}
		if ctx.Err() != nil || !(errors.Is(err, errOutlineTooLarge) || errors.Is(err, errParseIncomplete)) ||
			t.lang == "" || !p.cfg.Enabled {
			return nil, "", err
		}
		// Too large or too costly for the in-process parser: the
		// language server (its own process) outlines it.
		p.log.Debug("codeintel: tree-sitter outline unavailable; using the language server", "path", t.path, "err", err)
		lsyms, lerr := p.lspOutline(ctx, t)
		if lerr != nil {
			return nil, "", fmt.Errorf("%w; language server: %w", err, lerr)
		}
		return lsyms, "lsp", nil
	}
	if t.lang != "" && p.cfg.Enabled {
		syms, err := p.lspOutline(ctx, t)
		if err != nil {
			return nil, "", err
		}
		return syms, "lsp", nil
	}
	return nil, "", fmt.Errorf("%w: %s", ErrUnsupported, filepath.Base(path))
}

func (p *Pool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func convertTSSymbols(syms []tsSymbol, idx *textIndex, path string) []Symbol {
	if len(syms) == 0 {
		return nil
	}
	out := make([]Symbol, 0, len(syms))
	for _, s := range syms {
		l, c := idx.userPos(s.start)
		el, ec := idx.userPos(s.end)
		out = append(out, Symbol{Name: s.name, Kind: s.kind, Detail: s.detail,
			Range:    Location{Path: path, Line: l, Column: c, EndLine: el, EndColumn: ec},
			Children: convertTSSymbols(s.children, idx, path)})
	}
	return out
}

func (p *Pool) lspOutline(ctx context.Context, t *target) ([]Symbol, error) {
	var out []Symbol
	err := p.withSession(ctx, t, func(ss *session) error {
		if !capEnabled(ss.in.caps.DocumentSymbolProvider) {
			return fmt.Errorf("codeintel: %s does not provide document symbols", t.lang)
		}
		var raw []json.RawMessage
		if err := ss.call(ctx, "textDocument/documentSymbol", map[string]any{
			"textDocument": textDocumentIdentifier{URI: ss.doc.uri},
		}, &raw); err != nil {
			return err
		}
		r := ss.resolver()
		out = nil
		if len(raw) == 0 {
			return nil
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw[0], &probe); err != nil {
			return fmt.Errorf("codeintel: decode document symbols: %w", err)
		}
		if _, flat := probe["location"]; flat {
			for _, r0 := range raw {
				var si symbolInformation
				if err := json.Unmarshal(r0, &si); err != nil {
					return fmt.Errorf("codeintel: decode symbol: %w", err)
				}
				var loc lspLocation
				if err := json.Unmarshal(si.Location, &loc); err != nil {
					continue
				}
				l, ok := r.location(loc.URI, loc.Range)
				if !ok {
					continue
				}
				out = append(out, Symbol{Name: si.Name, Kind: symbolKindName(si.Kind), Detail: si.ContainerName, Range: l})
			}
			return nil
		}
		syms := make([]documentSymbol, 0, len(raw))
		for _, r0 := range raw {
			var ds documentSymbol
			if err := json.Unmarshal(r0, &ds); err != nil {
				return fmt.Errorf("codeintel: decode symbol: %w", err)
			}
			syms = append(syms, ds)
		}
		out = r.documentSymbols(ss.doc.uri, syms)
		return nil
	})
	return out, err
}

// resolver converts LSP positions in any file to Locations.
type resolver struct {
	ss    *session
	cache map[string]*textIndex
}

func (ss *session) resolver() *resolver { return &resolver{ss: ss, cache: map[string]*textIndex{}} }

func (r *resolver) index(path string) *textIndex {
	key := pathKey(path)
	if idx, ok := r.cache[key]; ok {
		return idx
	}
	var idx *textIndex
	if text, ok := r.ss.s.docText(r.ss.in, path); ok {
		idx = newTextIndex(text)
	} else if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && fi.Size() <= r.ss.p.t.maxDocBytes {
		if data, err := os.ReadFile(path); err == nil {
			idx = newTextIndex(data)
		}
	}
	r.cache[key] = idx
	return idx
}

func (r *resolver) location(uri string, rng lspRange) (Location, bool) {
	path, err := URIToPath(uri)
	if err != nil {
		return Location{}, false
	}
	loc := Location{Path: r.ss.t.outPath(path)}
	idx := r.index(path)
	if idx == nil {
		// Unreadable file: report the server's coordinates 1-based.
		loc.Line, loc.Column = rng.Start.Line+1, rng.Start.Character+1
		loc.EndLine, loc.EndColumn = rng.End.Line+1, rng.End.Character+1
		return loc, true
	}
	enc := r.ss.in.enc
	loc.Line, loc.Column = idx.userPos(idx.offsetOf(rng.Start.Line, rng.Start.Character, enc))
	loc.EndLine, loc.EndColumn = idx.userPos(idx.offsetOf(rng.End.Line, rng.End.Character, enc))
	return loc, true
}

func (r *resolver) documentSymbols(uri string, syms []documentSymbol) []Symbol {
	if len(syms) == 0 {
		return nil
	}
	out := make([]Symbol, 0, len(syms))
	for _, ds := range syms {
		l, ok := r.location(uri, ds.Range)
		if !ok {
			continue
		}
		out = append(out, Symbol{Name: ds.Name, Kind: symbolKindName(ds.Kind), Detail: ds.Detail,
			Range: l, Children: r.documentSymbols(uri, ds.Children)})
	}
	return out
}

// locations decodes `Location | Location[] | LocationLink[] | null`.
func (r *resolver) locations(raw json.RawMessage) ([]Location, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var items []json.RawMessage
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("codeintel: decode locations: %w", err)
		}
	} else {
		items = []json.RawMessage{raw}
	}
	var out []Location
	for _, it := range items {
		var probe struct {
			URI       string `json:"uri"`
			TargetURI string `json:"targetUri"`
		}
		if err := json.Unmarshal(it, &probe); err != nil {
			return nil, fmt.Errorf("codeintel: decode location: %w", err)
		}
		if probe.TargetURI != "" {
			var ll lspLocationLink
			if err := json.Unmarshal(it, &ll); err != nil {
				return nil, err
			}
			rng := ll.TargetSelectionRange
			if rng == (lspRange{}) {
				rng = ll.TargetRange
			}
			if l, ok := r.location(ll.TargetURI, rng); ok {
				out = append(out, l)
			}
			continue
		}
		var loc lspLocation
		if err := json.Unmarshal(it, &loc); err != nil {
			return nil, err
		}
		if l, ok := r.location(loc.URI, loc.Range); ok {
			out = append(out, l)
		}
	}
	return sortLocations(out), nil
}

func sortLocations(ls []Location) []Location {
	sort.Slice(ls, func(i, j int) bool {
		a, b := ls[i], ls[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})
	out := ls[:0]
	for i, l := range ls {
		if i > 0 && l == ls[i-1] {
			continue
		}
		out = append(out, l)
	}
	return out
}

// Definition returns the definition location(s) of the symbol at q.
func (p *Pool) Definition(ctx context.Context, ws string, q Query) ([]Location, error) {
	var out []Location
	err := p.positional(ctx, ws, q, func(ss *session, pos lspPosition) error {
		if !capEnabled(ss.in.caps.DefinitionProvider) {
			return fmt.Errorf("codeintel: %s does not provide definitions", ss.t.lang)
		}
		var raw json.RawMessage
		if err := ss.call(ctx, "textDocument/definition", textDocumentPositionParams{
			TextDocument: textDocumentIdentifier{URI: ss.doc.uri}, Position: pos,
		}, &raw); err != nil {
			return err
		}
		var err error
		out, err = ss.resolver().locations(raw)
		return err
	})
	return out, err
}

// References returns every reference to the symbol at q.
func (p *Pool) References(ctx context.Context, ws string, q Query, includeDecl bool) ([]Location, error) {
	var out []Location
	err := p.positional(ctx, ws, q, func(ss *session, pos lspPosition) error {
		if !capEnabled(ss.in.caps.ReferencesProvider) {
			return fmt.Errorf("codeintel: %s does not provide references", ss.t.lang)
		}
		params := referenceParams{TextDocument: textDocumentIdentifier{URI: ss.doc.uri}, Position: pos}
		params.Context.IncludeDeclaration = includeDecl
		var raw json.RawMessage
		if err := ss.call(ctx, "textDocument/references", params, &raw); err != nil {
			return err
		}
		var err error
		out, err = ss.resolver().locations(raw)
		return err
	})
	return out, err
}

// Rename returns a unified diff (git-style, a/ b/ prefixes,
// workspace-relative) for the WorkspaceEdit; the daemon applies it through
// internal/patcher. No file is written here.
func (p *Pool) Rename(ctx context.Context, ws string, q Query, newName string) (diff string, files int, err error) {
	newName = strings.TrimSpace(newName)
	if newName == "" || strings.ContainsAny(newName, "\r\n") {
		return "", 0, errors.New("codeintel: invalid new name")
	}
	err = p.positional(ctx, ws, q, func(ss *session, pos lspPosition) error {
		if !capEnabled(ss.in.caps.RenameProvider) {
			return fmt.Errorf("codeintel: %s does not support rename", ss.t.lang)
		}
		tdp := textDocumentPositionParams{TextDocument: textDocumentIdentifier{URI: ss.doc.uri}, Position: pos}
		if renamePrepare(ss.in.caps.RenameProvider) {
			var raw json.RawMessage
			if err := ss.call(ctx, "textDocument/prepareRename", tdp, &raw); err != nil {
				return fmt.Errorf("codeintel: cannot rename here: %w", err)
			}
			if r := bytes.TrimSpace(raw); len(r) == 0 || string(r) == "null" {
				return errors.New("codeintel: the symbol at this position cannot be renamed")
			}
		}
		var we workspaceEdit
		var raw json.RawMessage
		if err := ss.call(ctx, "textDocument/rename", renameParams{
			TextDocument: tdp.TextDocument, Position: pos, NewName: newName,
		}, &raw); err != nil {
			return err
		}
		if r := bytes.TrimSpace(raw); len(r) == 0 || string(r) == "null" {
			return errors.New("codeintel: rename produced no edits")
		}
		if err := json.Unmarshal(raw, &we); err != nil {
			return fmt.Errorf("codeintel: decode rename edit: %w", err)
		}
		maxBytes := ss.p.t.maxDocBytes
		efs := newEditFS(ss.t.wsCanon, ss.in.enc, func(path string) ([]byte, error) {
			fi, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if fi.Size() > maxBytes {
				return nil, fmt.Errorf("codeintel: %s is too large to edit", path)
			}
			return os.ReadFile(path)
		}, func(path string) (int32, bool) { return ss.s.docVersion(ss.in, path) })
		if err := efs.apply(&we); err != nil {
			return err
		}
		var err error
		diff, files, err = efs.diff()
		if err == nil && files == 0 {
			return errors.New("codeintel: rename produced no changes")
		}
		return err
	})
	return diff, files, err
}

// positional resolves q to a document position and runs fn on a session for
// that document.
func (p *Pool) positional(ctx context.Context, ws string, q Query, fn func(*session, lspPosition) error) error {
	if p.isClosed() {
		return ErrClosed
	}
	if !p.cfg.Enabled {
		return ErrDisabled
	}
	t, err := p.resolveTarget(ws, q.Path)
	if err != nil {
		return err
	}
	if t.lang == "" {
		return fmt.Errorf("%w: %s", ErrNoServer, filepath.Base(t.path))
	}
	src, err := os.ReadFile(t.path)
	if err != nil {
		return err
	}
	off, found, err := p.queryOffset(ctx, t, src, q)
	if err != nil {
		return err
	}
	if !found {
		// workspace/symbol through the server for t.
		var (
			wsPath string
			wsOff  int
		)
		if err := p.withSession(ctx, t, func(ss *session) error {
			var e error
			wsPath, wsOff, e = ss.workspaceSymbol(ctx, q.Symbol)
			return e
		}); err != nil {
			return err
		}
		if t, err = p.resolveTarget(ws, wsPath); err != nil {
			return err
		}
		off = wsOff
	}
	return p.withSession(ctx, t, func(ss *session) error {
		text, ok := ss.s.docText(ss.in, t.path)
		if !ok {
			var err error
			if text, err = os.ReadFile(t.path); err != nil {
				return err
			}
		}
		idx := newTextIndex(text)
		l, c := idx.positionOf(off, ss.in.enc)
		return fn(ss, lspPosition{Line: l, Character: c})
	})
}

// queryOffset resolves q against src. found is false when only a
// workspace-wide symbol search can locate it.
func (p *Pool) queryOffset(ctx context.Context, t *target, src []byte, q Query) (int, bool, error) {
	idx := newTextIndex(src)
	if q.Line > 0 {
		if q.Line > idx.lineCount() {
			return 0, false, fmt.Errorf("codeintel: line %d is past the end of %s (%d lines)", q.Line, filepath.Base(t.path), idx.lineCount())
		}
		start, _ := idx.lineBounds(q.Line - 1)
		line := idx.lineText(q.Line - 1)
		switch {
		case q.Column > 0:
			off, _ := idx.userOffset(q.Line, q.Column)
			return off, true, nil
		case q.Symbol != "":
			name := q.Symbol
			if i := strings.LastIndexByte(name, '.'); i >= 0 && i < len(name)-1 {
				if findWord(line, name, 0) < 0 {
					name = name[i+1:]
				}
			}
			i := findWord(line, name, 0)
			if i < 0 {
				return 0, false, fmt.Errorf("%w: %q does not occur on line %d of %s", ErrNotFound, q.Symbol, q.Line, filepath.Base(t.path))
			}
			return start + i, true, nil
		default:
			i := 0
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			return start + i, true, nil
		}
	}
	if q.Symbol == "" {
		return 0, false, errors.New("codeintel: a line or a symbol name is required")
	}
	if t.grammar != tsNone {
		syms, err := p.ts.outline(ctx, t.grammar, src)
		if err == nil {
			if s, ok := findSymbol(syms, q.Symbol); ok {
				return s.nameStart, true, nil
			}
		} else if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
	}
	return 0, false, nil
}

// workspaceSymbol finds the declaration of name through workspace/symbol and
// returns its file and the byte offset of the name.
func (ss *session) workspaceSymbol(ctx context.Context, name string) (string, int, error) {
	if !capEnabled(ss.in.caps.WorkspaceSymbolProvider) {
		return "", 0, fmt.Errorf("%w: %q is not declared in %s and %s has no workspace symbol search",
			ErrNotFound, name, filepath.Base(ss.t.path), ss.t.lang)
	}
	short := name
	container := ""
	if i := strings.LastIndexByte(name, '.'); i > 0 && i < len(name)-1 {
		container, short = name[:i], name[i+1:]
	}
	var raw []symbolInformation
	if err := ss.call(ctx, "workspace/symbol", map[string]any{"query": short}, &raw); err != nil {
		return "", 0, err
	}
	type cand struct {
		path  string
		rng   lspRange
		score int
	}
	var best *cand
	for _, si := range raw {
		if si.Name != short && si.Name != name && !strings.HasSuffix(si.Name, "."+short) {
			continue
		}
		var loc lspLocation
		if err := json.Unmarshal(si.Location, &loc); err != nil || loc.URI == "" {
			continue
		}
		path, err := URIToPath(loc.URI)
		if err != nil {
			continue
		}
		if !paths.IsWithin(ss.t.wsCanon, path) {
			if path = canonicalPath(path); !paths.IsWithin(ss.t.wsCanon, path) {
				continue
			}
		}
		score := 0
		if si.Name == name || si.Name == short {
			score += 4
		}
		if container != "" && (si.ContainerName == container || strings.HasSuffix(si.ContainerName, "."+container) ||
			strings.Contains(si.Name, container)) {
			score += 2
		}
		if samePath(path, ss.t.path) {
			score++
		}
		if best == nil || score > best.score {
			best = &cand{path: path, rng: loc.Range, score: score}
		}
	}
	if best == nil {
		return "", 0, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	data, err := os.ReadFile(best.path)
	if err != nil {
		return "", 0, err
	}
	idx := newTextIndex(data)
	start := idx.offsetOf(best.rng.Start.Line, best.rng.Start.Character, ss.in.enc)
	end := idx.offsetOf(best.rng.End.Line, best.rng.End.Character, ss.in.enc)
	if end > start {
		if i := findWord(data[start:end], short, 0); i >= 0 {
			start += i
		}
	}
	return best.path, start, nil
}

// Diagnostics returns diagnostics for paths. Each file is opened (or
// re-synchronised) in its server, then the call waits until every file has
// diagnostics newer than its current content and none arrived for settle
// (the quiet window). settle <= 0 returns the cache without waiting. With no
// paths, every cached diagnostic under ws is returned immediately. When ctx
// ends first, ctx.Err() is returned and cold servers keep starting in the
// background.
// ErrDiagnosticsPending reports that the language server had not published
// diagnostics for the current content of some files within the wait. Their
// earlier diagnostics describe other content and are left out; the error is a
// *PendingDiagnosticsError naming the files, returned with the diagnostics of
// every other file.
var ErrDiagnosticsPending = errors.New("codeintel: diagnostics still being computed")

// PendingDiagnosticsError lists the files whose diagnostics were not ready.
type PendingDiagnosticsError struct{ Paths []string }

func (e *PendingDiagnosticsError) Error() string {
	return fmt.Sprintf("%v for %s", ErrDiagnosticsPending, strings.Join(e.Paths, ", "))
}

// Is makes errors.Is(err, ErrDiagnosticsPending) hold.
func (e *PendingDiagnosticsError) Is(target error) bool { return target == ErrDiagnosticsPending }

func (p *Pool) Diagnostics(ctx context.Context, ws string, paths []string, settle time.Duration) ([]Diagnostic, error) {
	if p.isClosed() {
		return nil, ErrClosed
	}
	if !p.cfg.Enabled {
		return nil, ErrDisabled
	}
	if len(paths) == 0 {
		return p.cachedDiagnostics(ws)
	}
	groups := map[*server][]*target{}
	var order []*server
	for _, path := range paths {
		t, err := p.resolveTarget(ws, path)
		if err != nil {
			return nil, err
		}
		if t.lang == "" {
			continue
		}
		s, err := p.serverFor(t)
		if err != nil {
			return nil, err
		}
		if _, ok := groups[s]; !ok {
			order = append(order, s)
		}
		groups[s] = append(groups[s], t)
	}
	var (
		mu      sync.Mutex
		all     []Diagnostic
		pending []string
		first   error
		wg      sync.WaitGroup
	)
	for _, s := range order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ds, stale, err := p.serverDiagnostics(ctx, s, groups[s], settle)
			mu.Lock()
			defer mu.Unlock()
			pending = append(pending, stale...)
			if err != nil {
				if first == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					first = err
				}
				return
			}
			all = append(all, ds...)
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if first != nil {
		return nil, first
	}
	sortDiagnostics(all)
	if len(pending) > 0 {
		sort.Strings(pending)
		return all, &PendingDiagnosticsError{Paths: pending}
	}
	return all, nil
}

func sortDiagnostics(ds []Diagnostic) {
	sort.SliceStable(ds, func(i, j int) bool {
		a, b := ds[i], ds[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Range.Line != b.Range.Line {
			return a.Range.Line < b.Range.Line
		}
		return a.Range.Column < b.Range.Column
	})
}

type diagWait struct {
	t         *target
	doc       *document
	version   int32
	needFresh bool
	baseSeq   uint64
}

// fresh reports whether e describes the content w waits for.
func (w diagWait) fresh(e *diagEntry) bool {
	if e == nil {
		return false
	}
	if !w.needFresh {
		return true
	}
	return e.seq > w.baseSeq && (e.version == nil || *e.version >= w.version)
}

// serverDiagnostics returns the diagnostics of the targets whose current
// content the server has published for, and the (output-form) paths of
// those it has not.
func (p *Pool) serverDiagnostics(ctx context.Context, s *server, targets []*target, settle time.Duration) ([]Diagnostic, []string, error) {
	in, err := s.acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.release()
	waits := make([]diagWait, 0, len(targets))
	s.mu.Lock()
	for _, t := range targets {
		d, changed, err := s.syncDocLocked(in, t.path, false)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, err
		}
		in.diagMu.Lock()
		e := in.diags[pathKey(t.path)]
		w := diagWait{t: t, doc: d, version: d.version, needFresh: changed || e == nil}
		if e != nil {
			w.baseSeq = e.seq
			if !changed && e.version != nil && *e.version < d.version {
				w.needFresh = true
			}
		}
		in.diagMu.Unlock()
		waits = append(waits, w)
	}
	s.mu.Unlock()
	if err := in.waitQuiescent(ctx, p.t.quiescentWait, p.t.progressWait); err != nil {
		return nil, nil, err
	}
	if capEnabled(in.caps.DiagnosticProvider) {
		ds, err := p.pullDiagnostics(ctx, s, in, waits)
		return ds, nil, err
	}
	if settle > 0 {
		if err := waitDiagnostics(ctx, in, waits, settle); err != nil {
			return nil, nil, err
		}
	}
	var out []Diagnostic
	var stale []string
	in.diagMu.Lock()
	entries := make([]*diagEntry, len(waits))
	for i, w := range waits {
		if e := in.diags[pathKey(w.t.path)]; w.fresh(e) {
			entries[i] = e
		}
	}
	in.diagMu.Unlock()
	for i, w := range waits {
		if entries[i] == nil {
			stale = append(stale, w.t.outPath(w.t.path))
			continue
		}
		out = append(out, convertDiagnostics(w.t, w.doc.text, entries[i].items, in.enc)...)
	}
	return out, stale, nil
}

// waitDiagnostics blocks until every waited document has a publication
// newer than its content (or the freshness cap expires) and no publication
// for them arrived during the last settle.
func waitDiagnostics(ctx context.Context, in *instance, waits []diagWait, settle time.Duration) error {
	freshCap := 4*settle + time.Second
	freshDeadline := time.Now().Add(freshCap)
	for {
		in.diagMu.Lock()
		allFresh := true
		var last time.Time
		for _, w := range waits {
			e := in.diags[pathKey(w.t.path)]
			if !w.fresh(e) {
				allFresh = false
				continue
			}
			if e.at.After(last) {
				last = e.at
			}
		}
		wake := in.diagWake
		in.diagMu.Unlock()
		now := time.Now()
		var wait time.Duration
		if allFresh || !now.Before(freshDeadline) {
			quietUntil := last.Add(settle)
			if !now.Before(quietUntil) {
				return nil
			}
			wait = quietUntil.Sub(now)
		} else {
			wait = freshDeadline.Sub(now)
		}
		t := time.NewTimer(wait)
		select {
		case <-wake:
		case <-t.C:
		case <-in.exited:
			t.Stop()
			return fmt.Errorf("%w: language server exited while computing diagnostics", ErrConnClosed)
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		t.Stop()
	}
}

// pullDiagnostics uses textDocument/diagnostic (LSP 3.17 pull model).
func (p *Pool) pullDiagnostics(ctx context.Context, s *server, in *instance, waits []diagWait) ([]Diagnostic, error) {
	var out []Diagnostic
	for _, w := range waits {
		var rep documentDiagnosticReport
		var err error
		for attempt := 0; attempt < 4; attempt++ {
			err = in.conn.Call(ctx, "textDocument/diagnostic", map[string]any{
				"textDocument": textDocumentIdentifier{URI: w.doc.uri},
			}, &rep)
			if err == nil || !isRetryable(err) {
				break
			}
			select {
			case <-time.After(time.Duration(attempt+1) * 200 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err != nil {
			return nil, err
		}
		key := pathKey(w.t.path)
		in.diagMu.Lock()
		if in.pullReports == nil {
			in.pullReports = map[string][]lspDiagnostic{}
		}
		items := rep.Items
		if rep.Kind == "unchanged" {
			items = in.pullReports[key]
		} else {
			in.pullReports[key] = items
		}
		in.seq++
		in.diags[key] = &diagEntry{path: w.t.path, version: &w.version, items: items, at: time.Now(), tick: in.tick, seq: in.seq}
		in.diagMu.Unlock()
		out = append(out, convertDiagnostics(w.t, w.doc.text, items, in.enc)...)
	}
	return out, nil
}

func convertDiagnostics(t *target, text []byte, items []lspDiagnostic, enc posEncoding) []Diagnostic {
	if len(items) == 0 {
		return nil
	}
	idx := newTextIndex(text)
	path := t.outPath(t.path)
	out := make([]Diagnostic, 0, len(items))
	for _, it := range items {
		l, c := idx.userPos(idx.offsetOf(it.Range.Start.Line, it.Range.Start.Character, enc))
		el, ec := idx.userPos(idx.offsetOf(it.Range.End.Line, it.Range.End.Character, enc))
		out = append(out, Diagnostic{
			Path:     path,
			Range:    Location{Path: path, Line: l, Column: c, EndLine: el, EndColumn: ec},
			Severity: severityName(it.Severity),
			Source:   it.Source,
			Code:     diagCode(it.Code),
			Message:  it.Message,
		})
	}
	return out
}

// cachedDiagnostics returns every cached diagnostic for files under ws.
func (p *Pool) cachedDiagnostics(ws string) ([]Diagnostic, error) {
	if ws == "" || !filepath.IsAbs(ws) {
		return nil, fmt.Errorf("codeintel: workspace %q must be an absolute path", ws)
	}
	ws = filepath.Clean(ws)
	wsCanon := canonicalPath(ws)
	var out []Diagnostic
	for _, s := range p.serversUnder(wsCanon) {
		s.mu.Lock()
		in := s.inst
		s.mu.Unlock()
		if in == nil {
			continue
		}
		in.diagMu.Lock()
		entries := make([]*diagEntry, 0, len(in.diags))
		for _, e := range in.diags {
			if len(e.items) > 0 && paths.IsWithin(wsCanon, e.path) {
				entries = append(entries, e)
			}
		}
		in.diagMu.Unlock()
		for _, e := range entries {
			text, ok := s.docText(in, e.path)
			if !ok {
				data, err := os.ReadFile(e.path)
				if err != nil {
					continue
				}
				text = data
			}
			t := &target{ws: ws, wsCanon: wsCanon, path: e.path}
			out = append(out, convertDiagnostics(t, text, e.items, in.enc)...)
		}
	}
	sortDiagnostics(out)
	return out, nil
}

// NotifyChanged tells the servers that files changed on disk (after a patch
// or rewind). Open documents are re-synchronised with an incremental
// didChange (minimal line-range edit) or closed when deleted; every server
// under ws also receives workspace/didChangeWatchedFiles for the paths. With
// no paths, every open document under ws is re-checked (stat first, so this
// is cheap when nothing changed).
func (p *Pool) NotifyChanged(ws string, paths []string) {
	if ws == "" || !filepath.IsAbs(ws) || p.isClosed() {
		return
	}
	ws = filepath.Clean(ws)
	wsCanon := canonicalPath(ws)
	servers := p.serversUnder(wsCanon)
	if len(servers) == 0 {
		return
	}
	var changed []string
	for _, path := range paths {
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(ws, path)
		}
		c := canonicalPath(filepath.Clean(path))
		if withinWS(wsCanon, c) {
			changed = append(changed, c)
		}
	}
	for _, s := range servers {
		s.mu.Lock()
		in := s.inst
		if in == nil {
			s.mu.Unlock()
			continue
		}
		if len(paths) == 0 {
			for _, d := range s.docsByUseLocked() {
				if d.inst == in && withinWS(wsCanon, d.path) {
					if _, _, err := s.syncDocLocked(in, d.path, false); err != nil && !errors.Is(err, os.ErrNotExist) {
						p.log.Debug("codeintel: resync document", "path", d.path, "err", err)
					}
				}
			}
			s.mu.Unlock()
			continue
		}
		events := make([]fileEvent, 0, len(changed))
		for _, c := range changed {
			_, statErr := os.Stat(c)
			if d := s.docs[pathKey(c)]; d != nil && d.inst == in {
				if _, _, err := s.syncDocLocked(in, c, true); err != nil && !errors.Is(err, os.ErrNotExist) {
					p.log.Debug("codeintel: resync document", "path", c, "err", err)
				}
			}
			typ := fileChanged
			if statErr != nil {
				typ = fileDeleted
			}
			events = append(events, fileEvent{URI: PathToURI(c), Type: typ})
		}
		if len(events) > 0 {
			_ = in.conn.Notify("workspace/didChangeWatchedFiles", map[string]any{"changes": events})
			in.bumpTick()
		}
		s.mu.Unlock()
	}
}

func withinWS(wsCanon, p string) bool { return paths.IsWithin(wsCanon, p) }
