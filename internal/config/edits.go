package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"

	"github.com/amemiya02/agy-x/internal/textutil"
)

// Edit is one structured change from the config viewer.
type Edit struct {
	Op    string          `json:"op"` // set | delete | rule.upsert | rule.delete | check.upsert | check.delete
	Path  []string        `json:"path,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
	Rule  *Rule           `json:"rule,omitempty"`
	Check *GateCheck      `json:"check,omitempty"`
	ID    string          `json:"id,omitempty"`
}

// ErrConflict means the file changed on disk since the editor loaded it.
var ErrConflict = errors.New("config: file changed on disk")

// ApplyEdits applies edits to src and returns the new document. The result is
// guaranteed to parse; semantic issues are returned for display.
func ApplyEdits(src []byte, edits []Edit) ([]byte, error) {
	out := src
	var err error
	for i, e := range edits {
		out, err = applyEdit(out, e)
		if err != nil {
			return nil, fmt.Errorf("edit %d (%s): %w", i, e.Op, err)
		}
	}
	var probe map[string]any
	if err := toml.Unmarshal(out, &probe); err != nil {
		return nil, fmt.Errorf("config: edits produced invalid TOML: %w", err)
	}
	return out, nil
}

func applyEdit(src []byte, e Edit) ([]byte, error) {
	switch e.Op {
	case "set":
		v, err := decodeScalar(e.Value)
		if err != nil {
			return nil, err
		}
		return SetValue(src, e.Path, v)
	case "delete":
		out, err := DeleteKey(src, e.Path)
		if errors.Is(err, ErrNotFound) {
			return src, nil
		}
		return out, err
	case "rule.upsert":
		if e.Rule == nil || e.Rule.ID == "" {
			return nil, errors.New("rule with id required")
		}
		return upsertBlock(src, []string{"rules"}, "id", e.Rule.ID, ruleFields(*e.Rule))
	case "rule.delete":
		out, err := DeleteArrayTable(src, []string{"rules"}, "id", e.ID)
		if errors.Is(err, ErrNotFound) {
			return src, nil
		}
		return out, err
	case "check.upsert":
		if e.Check == nil || e.Check.Name == "" {
			return nil, errors.New("check with name required")
		}
		return upsertBlock(src, []string{"gate", "checks"}, "name", e.Check.Name, checkFields(*e.Check))
	case "check.delete":
		out, err := DeleteArrayTable(src, []string{"gate", "checks"}, "name", e.ID)
		if errors.Is(err, ErrNotFound) {
			return src, nil
		}
		return out, err
	}
	return nil, fmt.Errorf("unknown op %q", e.Op)
}

func upsertBlock(src []byte, name []string, matchKey, matchVal string, fields []KV) ([]byte, error) {
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	if d.arrayBlock(name, matchKey, matchVal) < 0 {
		return AppendArrayTable(src, name, fields)
	}
	out := src
	for _, f := range fields {
		if f.Key == matchKey {
			continue
		}
		if isEmpty(f.Value) {
			out, err = DeleteInArrayTable(out, name, matchKey, matchVal, f.Key)
		} else {
			out, err = SetInArrayTable(out, name, matchKey, matchVal, f.Key, f.Value)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []string:
		return len(t) == 0
	case bool:
		return !t
	}
	return false
}

func ruleFields(r Rule) []KV {
	return []KV{
		{"id", r.ID}, {"description", r.Description}, {"decision", r.Decision}, {"reason", r.Reason},
		{"tools", r.Tools}, {"commands", r.Commands}, {"paths", r.Paths}, {"except_paths", r.ExceptPaths},
		{"profiles", r.Profiles}, {"disabled", r.Disabled},
	}
}

func checkFields(c GateCheck) []KV {
	fields := []KV{
		{"name", c.Name}, {"languages", c.Languages}, {"match", c.Match}, {"command", c.Command},
		{"require_file", c.RequireFile}, {"profiles", c.Profiles}, {"disabled", c.Disabled},
	}
	if c.Timeout.Duration > 0 {
		fields = append(fields, KV{"timeout", c.Timeout.Duration.String()})
	} else {
		fields = append(fields, KV{"timeout", ""})
	}
	return fields
}

func decodeScalar(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, errors.New("value required")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid value: %w", err)
	}
	return normalize(v)
}

func normalize(v any) (any, error) {
	switch t := v.(type) {
	case string, bool:
		return t, nil
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, nil
		}
		f, err := t.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("invalid number %s", t)
		}
		return f, nil
	case []any:
		strs := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, errors.New("only arrays of strings are supported")
			}
			strs = append(strs, s)
		}
		return strs, nil
	case nil:
		return nil, errors.New("null is not a TOML value")
	}
	return nil, fmt.Errorf("unsupported value type %T", v)
}

// FileState is the editor's view of a config file.
type FileState struct {
	Path    string  `json:"path"`
	Exists  bool    `json:"exists"`
	Content string  `json:"content"`
	Hash    string  `json:"hash"`
	Issues  []Issue `json:"issues"`
	Config  *Config `json:"config"`
}

// ReadFileState loads a config file for editing (defaults merged for display).
func ReadFileState(path string) (*FileState, error) {
	b, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !exists {
		b = nil
	}
	l, err := LoadBytes(path, b)
	if err != nil {
		return nil, err
	}
	return &FileState{Path: path, Exists: exists, Content: string(b), Hash: textutil.ShortHash(string(b)), Issues: l.Issues, Config: l.Config}, nil
}

// WriteEdits applies edits to the file at path with optimistic concurrency on
// baseHash (empty = skip check) and writes atomically.
func WriteEdits(path, baseHash string, edits []Edit) (*FileState, error) {
	cur, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if baseHash != "" && textutil.ShortHash(string(cur)) != baseHash {
		return nil, ErrConflict
	}
	if len(cur) == 0 {
		cur = []byte(NewFileHeader)
	}
	next, err := ApplyEdits(cur, edits)
	if err != nil {
		return nil, err
	}
	if err := atomicWrite(path, next); err != nil {
		return nil, err
	}
	return ReadFileState(path)
}

// NewFileHeader is the content a new config file starts from.
const NewFileHeader = "# agy-x workspace configuration. See `agy-x ctl init --print` for all options.\nversion = 1\n"

// WriteBytes atomically replaces the config file at path with data, provided
// its current content still hashes to baseHash (textutil.ShortHash); an
// empty baseHash requires that the file does not exist. Callers validate
// data first and, for trust, record data itself rather than a re-read.
func WriteBytes(path, baseHash string, data []byte) (*FileState, error) {
	cur, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if baseHash != "" {
			return nil, ErrConflict
		}
	case err != nil:
		return nil, err
	case baseHash == "" || textutil.ShortHash(string(cur)) != baseHash:
		return nil, ErrConflict
	}
	if err := atomicWrite(path, data); err != nil {
		return nil, err
	}
	return ReadFileState(path)
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(dir, ".agy-x-config-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
