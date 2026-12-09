package codeintel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/paths"
)

// editFS is an in-memory view of the files a WorkspaceEdit touches. Nothing
// is ever written to disk: the result is rendered as a unified diff.
type editFS struct {
	enc     posEncoding
	ws      string // canonical workspace root
	entries []*editFile
	read    func(path string) ([]byte, error)
	// versions reports the version the client holds for an open document.
	versions func(path string) (int32, bool)
}

type editFile struct {
	origPath  string // path on disk before the edit ("" for created files)
	path      string // current path ("" once deleted)
	origExist bool
	orig      []byte
	content   []byte
}

func newEditFS(ws string, enc posEncoding, read func(string) ([]byte, error), versions func(string) (int32, bool)) *editFS {
	return &editFS{enc: enc, ws: ws, read: read, versions: versions}
}

// lookup returns the file currently at p (following renames).
func (e *editFS) lookup(p string) *editFile {
	for _, f := range e.entries {
		if f.path != "" && samePath(f.path, p) {
			return f
		}
	}
	return nil
}

// original returns the entry loaded from disk path p, if any.
func (e *editFS) original(p string) *editFile {
	for _, f := range e.entries {
		if f.origExist && samePath(f.origPath, p) {
			return f
		}
	}
	return nil
}

// load returns the file currently at p, reading it from disk on first touch.
func (e *editFS) load(p string) (*editFile, error) {
	if f := e.lookup(p); f != nil {
		return f, nil
	}
	if e.original(p) != nil {
		return nil, fmt.Errorf("codeintel: workspace edit touches %s after moving or deleting it", p)
	}
	data, err := e.read(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("codeintel: workspace edit references missing file %s", p)
		}
		return nil, err
	}
	f := &editFile{origPath: p, path: p, origExist: true, orig: data, content: bytes.Clone(data)}
	e.entries = append(e.entries, f)
	return f, nil
}

// exists reports whether p exists in the edited view.
func (e *editFS) exists(p string) bool {
	if e.lookup(p) != nil {
		return true
	}
	if e.original(p) != nil {
		return false // moved or deleted earlier in this edit
	}
	_, err := os.Lstat(p)
	return err == nil
}

// resolve converts a URI from the server to a path. A path whose lexical
// form is outside the workspace is canonicalised first: servers may report
// files through another spelling of a symlinked directory (/var vs
// /private/var on macOS).
func (e *editFS) resolve(uri string) (string, error) {
	p, err := URIToPath(uri)
	if err != nil {
		return "", err
	}
	if !paths.IsWithin(e.ws, p) {
		p = canonicalPath(p)
	}
	return p, nil
}

func (e *editFS) checkInside(p string) error {
	if !paths.IsWithin(e.ws, p) {
		return fmt.Errorf("codeintel: workspace edit touches %s outside the workspace %s", p, e.ws)
	}
	return nil
}

// applyTextEdits applies LSP text edits (all relative to the content before
// this batch) to f.
func (e *editFS) applyTextEdits(f *editFile, edits []textEdit) error {
	if len(edits) == 0 {
		return nil
	}
	idx := newTextIndex(f.content)
	type span struct {
		start, end, order int
		text              string
	}
	spans := make([]span, 0, len(edits))
	for i, ed := range edits {
		s := idx.offsetOf(ed.Range.Start.Line, ed.Range.Start.Character, e.enc)
		t := idx.offsetOf(ed.Range.End.Line, ed.Range.End.Character, e.enc)
		if t < s {
			return fmt.Errorf("codeintel: inverted edit range in %s", f.path)
		}
		spans = append(spans, span{s, t, i, ed.NewText})
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].order < spans[j].order
	})
	var b bytes.Buffer
	b.Grow(len(f.content))
	pos := 0
	for _, sp := range spans {
		if sp.start < pos {
			return fmt.Errorf("codeintel: overlapping edits in %s", f.path)
		}
		b.Write(f.content[pos:sp.start])
		b.WriteString(sp.text)
		pos = sp.end
	}
	b.Write(f.content[pos:])
	f.content = b.Bytes()
	return nil
}

type resourceOp struct {
	Kind         string                           `json:"kind"`
	URI          string                           `json:"uri"`
	OldURI       string                           `json:"oldUri"`
	NewURI       string                           `json:"newUri"`
	TextDocument *versionedTextDocumentIdentifier `json:"textDocument"`
	Edits        []textEdit                       `json:"edits"`
	Options      struct {
		Overwrite         bool `json:"overwrite"`
		IgnoreIfExists    bool `json:"ignoreIfExists"`
		IgnoreIfNotExists bool `json:"ignoreIfNotExists"`
		Recursive         bool `json:"recursive"`
	} `json:"options"`
}

// apply folds a WorkspaceEdit into the view. documentChanges (ordered, with
// resource operations) take precedence over changes, as the spec requires.
func (e *editFS) apply(we *workspaceEdit) error {
	if len(we.DocumentChanges) > 0 {
		for _, raw := range we.DocumentChanges {
			var op resourceOp
			if err := json.Unmarshal(raw, &op); err != nil {
				return fmt.Errorf("codeintel: decode workspace edit: %w", err)
			}
			if err := e.applyOp(&op); err != nil {
				return err
			}
		}
		return nil
	}
	uris := make([]string, 0, len(we.Changes))
	for u := range we.Changes {
		uris = append(uris, u)
	}
	sort.Strings(uris)
	for _, u := range uris {
		p, err := e.resolve(u)
		if err != nil {
			return err
		}
		if err := e.checkInside(p); err != nil {
			return err
		}
		f, err := e.load(p)
		if err != nil {
			return err
		}
		if err := e.applyTextEdits(f, we.Changes[u]); err != nil {
			return err
		}
	}
	return nil
}

func (e *editFS) applyOp(op *resourceOp) error {
	switch op.Kind {
	case "":
		if op.TextDocument == nil {
			return errors.New("codeintel: workspace edit entry without kind or textDocument")
		}
		p, err := e.resolve(op.TextDocument.URI)
		if err != nil {
			return err
		}
		if err := e.checkInside(p); err != nil {
			return err
		}
		if e.versions != nil && op.TextDocument.Version > 0 {
			if v, ok := e.versions(p); ok && v != op.TextDocument.Version {
				return fmt.Errorf("codeintel: workspace edit is for version %d of %s but version %d is current; retry",
					op.TextDocument.Version, p, v)
			}
		}
		f, err := e.load(p)
		if err != nil {
			return err
		}
		return e.applyTextEdits(f, op.Edits)
	case "create":
		p, err := e.resolve(op.URI)
		if err != nil {
			return err
		}
		if err := e.checkInside(p); err != nil {
			return err
		}
		if e.exists(p) {
			if op.Options.IgnoreIfExists && !op.Options.Overwrite {
				return nil
			}
			if !op.Options.Overwrite {
				return fmt.Errorf("codeintel: workspace edit creates existing file %s", p)
			}
			f, err := e.load(p)
			if err != nil {
				return err
			}
			f.content = nil
			return nil
		}
		e.entries = append(e.entries, &editFile{path: p})
		return nil
	case "rename":
		from, err := e.resolve(op.OldURI)
		if err != nil {
			return err
		}
		to, err := e.resolve(op.NewURI)
		if err != nil {
			return err
		}
		for _, p := range []string{from, to} {
			if err := e.checkInside(p); err != nil {
				return err
			}
		}
		if fi, err := os.Stat(from); err == nil && fi.IsDir() {
			return fmt.Errorf("codeintel: workspace edit renames directory %s; directory moves are not supported", from)
		}
		if !e.exists(from) {
			if op.Options.IgnoreIfNotExists {
				return nil
			}
			return fmt.Errorf("codeintel: workspace edit renames missing file %s", from)
		}
		if e.exists(to) && !samePath(from, to) {
			if op.Options.IgnoreIfExists && !op.Options.Overwrite {
				return nil
			}
			if !op.Options.Overwrite {
				return fmt.Errorf("codeintel: workspace edit renames %s onto existing %s", from, to)
			}
			dst, err := e.load(to)
			if err != nil {
				return err
			}
			dst.path = ""
		}
		f, err := e.load(from)
		if err != nil {
			return err
		}
		f.path = to
		return nil
	case "delete":
		p, err := e.resolve(op.URI)
		if err != nil {
			return err
		}
		if err := e.checkInside(p); err != nil {
			return err
		}
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return fmt.Errorf("codeintel: workspace edit deletes directory %s; directory deletion is not supported", p)
		}
		if !e.exists(p) {
			if op.Options.IgnoreIfNotExists {
				return nil
			}
			return fmt.Errorf("codeintel: workspace edit deletes missing file %s", p)
		}
		f, err := e.load(p)
		if err != nil {
			return err
		}
		f.path = ""
		return nil
	default:
		return fmt.Errorf("codeintel: unsupported workspace edit operation %q", op.Kind)
	}
}

// diff renders the accumulated changes as a git-style unified diff with
// a/ b/ prefixes and workspace-relative, slash-separated names.
func (e *editFS) diff() (string, int, error) {
	var sb strings.Builder
	files := 0
	for _, f := range e.entries {
		rel := func(p string) (string, error) {
			r, err := filepath.Rel(e.ws, p)
			if err != nil {
				return "", err
			}
			return filepath.ToSlash(r), nil
		}
		switch {
		case !f.origExist && f.path == "":
			continue // created and deleted again
		case !f.origExist:
			name, err := rel(f.path)
			if err != nil {
				return "", 0, err
			}
			a, b := prefixedPath("a/", name), prefixedPath("b/", name)
			sb.WriteString("diff --git " + a + " " + b + "\nnew file mode 100644\n")
			if len(f.content) > 0 {
				sb.WriteString("--- /dev/null\n+++ " + b + "\n")
				sb.WriteString(unifiedHunks("", string(f.content)))
			}
			files++
		case f.path == "":
			name, err := rel(f.origPath)
			if err != nil {
				return "", 0, err
			}
			a, b := prefixedPath("a/", name), prefixedPath("b/", name)
			sb.WriteString("diff --git " + a + " " + b + "\ndeleted file mode 100644\n")
			if len(f.orig) > 0 {
				sb.WriteString("--- " + a + "\n+++ /dev/null\n")
				sb.WriteString(unifiedHunks(string(f.orig), ""))
			}
			files++
		default:
			from, err := rel(f.origPath)
			if err != nil {
				return "", 0, err
			}
			to, err := rel(f.path)
			if err != nil {
				return "", 0, err
			}
			hunks := unifiedHunks(string(f.orig), string(f.content))
			moved := !samePath(f.origPath, f.path)
			if !moved && hunks == "" {
				continue
			}
			a, b := prefixedPath("a/", from), prefixedPath("b/", to)
			sb.WriteString("diff --git " + a + " " + b + "\n")
			if moved {
				sb.WriteString(fmt.Sprintf("similarity index %d%%\n", similarity(f.orig, f.content)))
				sb.WriteString("rename from " + quoteDiffPath(from) + "\nrename to " + quoteDiffPath(to) + "\n")
			}
			if hunks != "" {
				sb.WriteString("--- " + a + "\n+++ " + b + "\n" + hunks)
			}
			files++
		}
	}
	return sb.String(), files, nil
}

// similarity approximates git's similarity index (percentage of unchanged lines).
func similarity(a, b []byte) int {
	la, lb := splitDiffLines(string(a)), splitDiffLines(string(b))
	if len(la) == 0 && len(lb) == 0 {
		return 100
	}
	same := 0
	for _, op := range diffLineOps(la, lb) {
		if op.kind == ' ' {
			same++
		}
	}
	total := len(la)
	if len(lb) > total {
		total = len(lb)
	}
	return same * 100 / total
}
