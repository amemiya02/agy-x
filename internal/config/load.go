package config

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/textutil"
)

//go:embed defaults.toml
var defaultsTOML []byte

// DefaultsTOML returns the commented default configuration (used by `ctl init`).
func DefaultsTOML() []byte { return bytes.Clone(defaultsTOML) }

// EnvConfig points at an explicit global config file.
const EnvConfig = "AGYX_CONFIG"

// Source describes one config layer.
type Source struct {
	Path    string    `json:"path"`
	Layer   string    `json:"layer"` // defaults | global | workspace
	Exists  bool      `json:"exists"`
	ModTime time.Time `json:"modTime"`
	Size    int64     `json:"size"`
	// Trusted is false for a workspace file whose exact content the user has
	// not trusted yet; its settings are then ignored (see trust.go).
	Trusted bool `json:"trusted"`
	// ContentHash is the file's trust fingerprint (workspace layer only).
	ContentHash string `json:"contentHash,omitempty"`
}

// Loaded is a merged configuration plus provenance and validation results.
type Loaded struct {
	Config  *Config  `json:"config"`
	Sources []Source `json:"sources"`
	Issues  []Issue  `json:"issues"`
	Hash    string   `json:"hash"`

	trust trustStamp
}

// Untrusted returns the workspace layer when it exists but is not trusted.
func (l *Loaded) Untrusted() (Source, bool) {
	for _, s := range l.Sources {
		if s.Layer == "workspace" && s.Exists && !s.Trusted {
			return s, true
		}
	}
	return Source{}, false
}

// HasErrors reports whether validation found errors.
func (l *Loaded) HasErrors() bool {
	for _, i := range l.Issues {
		if i.Severity == SeverityError {
			return true
		}
	}
	return false
}

// Defaults returns the built-in configuration (with managed rules).
func Defaults() *Config {
	l, err := loadLayers(nil)
	if err != nil {
		// The embedded defaults are covered by tests; failing here is a build bug.
		panic(fmt.Sprintf("config: embedded defaults invalid: %v", err))
	}
	return l.Config
}

// GlobalPaths lists candidate global config files in precedence order (the
// first existing one is used).
func GlobalPaths() []string {
	var out []string
	if p := os.Getenv(EnvConfig); p != "" {
		out = append(out, paths.ExpandHome(p))
	}
	// Resolved, not created: reading the config must not create the data
	// directory (doctor inspects an installation without changing it).
	if d, err := paths.DataDirPath(); err == nil {
		out = append(out, filepath.Join(d, paths.ConfigFileName))
	}
	if h, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(h, ".config", "agy-x", paths.ConfigFileName))
	}
	return out
}

// WorkspacePath returns the workspace config path (agy-x.toml at the root, or
// .agy-x/agy-x.toml if only that exists).
func WorkspacePath(root string) string {
	return workspacePathStat(root, os.Stat)
}

func workspacePathStat(root string, stat func(string) (os.FileInfo, error)) string {
	primary := filepath.Join(root, paths.ConfigFileName)
	if _, err := stat(primary); err == nil {
		return primary
	}
	alt := filepath.Join(root, paths.WorkspaceDirName, paths.ConfigFileName)
	if _, err := stat(alt); err == nil {
		return alt
	}
	return primary
}

type layer struct {
	src  Source
	data []byte
}

// Load merges defaults, the first existing global file and the workspace file.
func Load(workspace string) (*Loaded, error) {
	var layers []layer
	for _, p := range GlobalPaths() {
		if l, ok, err := readLayer(p, "global"); err != nil {
			return nil, err
		} else if ok {
			layers = append(layers, l)
			break
		}
	}
	if workspace != "" {
		p := WorkspacePath(workspace)
		l, ok, err := readLayer(p, "workspace")
		if err != nil {
			return nil, err
		}
		if ok {
			layers = append(layers, l)
		} else {
			layers = append(layers, layer{src: Source{Path: p, Layer: "workspace"}})
		}
	}
	return loadLayers(layers)
}

// LoadBytes merges defaults with one in-memory document (config viewer
// validation of unsaved edits).
func LoadBytes(path string, data []byte) (*Loaded, error) {
	return loadLayers([]layer{{src: Source{Path: path, Layer: "workspace", Exists: true, Size: int64(len(data)), Trusted: true, ContentHash: ContentHash(data)}, data: data}})
}

func readLayer(path, name string) (layer, bool, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return layer{}, false, nil
	}
	if err != nil {
		return layer{}, false, fmt.Errorf("config: stat %s: %w", path, err)
	}
	if fi.Size() > 1<<20 {
		return layer{}, false, fmt.Errorf("config: %s exceeds 1 MiB", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return layer{}, false, fmt.Errorf("config: read %s: %w", path, err)
	}
	src := Source{Path: path, Layer: name, Exists: true, ModTime: fi.ModTime(), Size: fi.Size(), Trusted: true}
	if name == "workspace" {
		src.ContentHash = ContentHash(b)
		src.Trusted = IsTrusted(path, b)
	}
	return layer{src: src, data: b}, true, nil
}

func loadLayers(layers []layer) (*Loaded, error) {
	base, err := parseMap(defaultsTOML)
	if err != nil {
		return nil, fmt.Errorf("config: defaults: %w", err)
	}
	out := &Loaded{Sources: []Source{{Path: "<builtin>", Layer: "defaults", Exists: true, Trusted: true}}, trust: currentTrustStamp()}
	h := textutil.Hash(string(defaultsTOML))
	for _, l := range layers {
		out.Sources = append(out.Sources, l.src)
		if !l.src.Exists {
			continue
		}
		if !l.src.Trusted {
			out.Issues = append(out.Issues, Issue{Severity: SeverityWarning, Path: l.src.Path,
				Message: "workspace config is new or changed since it was last trusted, so its settings are ignored; review it and run `agy-x ctl trust` (or save it from the agy-x policy editor) to apply it"})
			h = textutil.Hash(h + "untrusted:" + l.src.Path + l.src.ContentHash)
			continue
		}
		m, err := parseMap(l.data)
		if err != nil {
			out.Issues = append(out.Issues, Issue{Severity: SeverityError, Path: l.src.Path, Message: err.Error()})
			continue
		}
		out.Issues = append(out.Issues, strictIssues(l.src.Path, l.data)...)
		base = mergeMaps(base, m)
		h = textutil.Hash(h + l.src.Path + string(l.data))
	}
	cfg, err := fromMap(base)
	if err != nil {
		out.Issues = append(out.Issues, Issue{Severity: SeverityError, Path: "", Message: err.Error()})
		// Fall back to pure defaults so callers always get a usable config.
		def, _ := parseMap(defaultsTOML)
		cfg, err = fromMap(def)
		if err != nil {
			return nil, err
		}
	}
	out.Issues = append(out.Issues, applyManaged(cfg)...)
	out.Issues = append(out.Issues, Validate(cfg)...)
	out.Config = cfg
	out.Hash = h[:16]
	return out, nil
}

func parseMap(b []byte) (map[string]any, error) {
	m := map[string]any{}
	if len(bytes.TrimSpace(b)) == 0 {
		return m, nil
	}
	if err := toml.Unmarshal(b, &m); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return nil, fmt.Errorf("line %d col %d: %s", row, col, de.Error())
		}
		return nil, err
	}
	return m, nil
}

func strictIssues(path string, b []byte) []Issue {
	dec := toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields()
	var c Config
	err := dec.Decode(&c)
	var sme *toml.StrictMissingError
	if errors.As(err, &sme) {
		var out []Issue
		for _, e := range sme.Errors {
			out = append(out, Issue{Severity: SeverityWarning, Path: strings.Join(e.Key(), "."), Message: fmt.Sprintf("%s: unknown key (ignored)", path)})
		}
		return out
	}
	return nil
}

// keyedArrays merge element-wise by a key instead of replacing.
var keyedArrays = map[string]string{"rules": "id", "gate.checks": "name"}

func mergeMaps(dst, src map[string]any) map[string]any { return mergeAt("", dst, src) }

func mergeAt(prefix string, dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, sv := range src {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if key, ok := keyedArrays[path]; ok {
			dst[k] = mergeKeyed(asSlice(dst[k]), asSlice(sv), key)
			continue
		}
		sm, sIsMap := sv.(map[string]any)
		dm, dIsMap := dst[k].(map[string]any)
		if sIsMap && dIsMap {
			dst[k] = mergeAt(path, dm, sm)
			continue
		}
		dst[k] = sv
	}
	return dst
}

func asSlice(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case []map[string]any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = t[i]
		}
		return out
	}
	return nil
}

func mergeKeyed(dst, src []any, key string) []any {
	out := append([]any(nil), dst...)
	index := map[string]int{}
	for i, v := range out {
		if m, ok := v.(map[string]any); ok {
			if id, ok := m[key].(string); ok {
				index[id] = i
			}
		}
	}
	for _, v := range src {
		m, ok := v.(map[string]any)
		if !ok {
			out = append(out, v)
			continue
		}
		if id, ok := m[key].(string); ok {
			if i, exists := index[id]; exists {
				if dm, ok := out[i].(map[string]any); ok {
					out[i] = mergeAt("", cloneMap(dm), m)
					continue
				}
			}
			index[id] = len(out)
		}
		out = append(out, v)
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	c := make(map[string]any, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func fromMap(m map[string]any) (*Config, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("config: encode: %w", err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

// applyManaged strips user rules that collide with managed ids and appends the
// managed set.
func applyManaged(c *Config) []Issue {
	managed := ManagedRules()
	ids := map[string]bool{}
	for _, r := range managed {
		ids[r.ID] = true
	}
	var issues []Issue
	kept := c.Rules[:0]
	for _, r := range c.Rules {
		if ids[r.ID] || strings.HasPrefix(r.ID, "managed.") {
			issues = append(issues, Issue{Severity: SeverityWarning, Path: "rules." + r.ID, Message: "rule ids starting with 'managed.' are reserved; user rule ignored"})
			continue
		}
		r.Managed = false
		kept = append(kept, r)
	}
	c.Rules = append(kept, managed...)
	return issues
}

// Cache memoizes Load per workspace and revalidates by stat (cheap enough for
// the PreToolUse hot path).
type Cache struct {
	mu      sync.Mutex
	entries map[string]*Loaded
}

// NewCache creates an empty cache.
func NewCache() *Cache { return &Cache{entries: map[string]*Loaded{}} }

// Get returns the merged config for workspace, reloading when any layer's
// existence, mtime or size changed.
func (c *Cache) Get(workspace string) (*Loaded, error) {
	c.mu.Lock()
	cached := c.entries[workspace]
	c.mu.Unlock()
	if cached != nil && fresh(cached, workspace) {
		return cached, nil
	}
	l, err := Load(workspace)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.entries[workspace] = l
	c.mu.Unlock()
	return l, nil
}

// Invalidate drops a cached workspace (after write-back).
func (c *Cache) Invalidate(workspace string) {
	c.mu.Lock()
	delete(c.entries, workspace)
	c.mu.Unlock()
}

type statEntry struct {
	fi  os.FileInfo
	err error
}

type statCache map[string]statEntry

func (c statCache) stat(p string) (os.FileInfo, error) {
	if e, ok := c[p]; ok {
		return e.fi, e.err
	}
	fi, err := os.Stat(p)
	c[p] = statEntry{fi: fi, err: err}
	return fi, err
}

func fresh(l *Loaded, workspace string) bool {
	if currentTrustStamp() != l.trust {
		return false
	}
	sc := make(statCache, 4)
	// A newly created global or workspace file must also invalidate.
	want := map[string]bool{}
	for _, p := range GlobalPaths() {
		if _, err := sc.stat(p); err == nil {
			want[p] = true
			break
		}
	}
	if workspace != "" {
		want[workspacePathStat(workspace, sc.stat)] = true
	}
	seen := 0
	for _, s := range l.Sources {
		if s.Layer == "defaults" {
			continue
		}
		fi, err := sc.stat(s.Path)
		exists := err == nil
		if exists != s.Exists {
			return false
		}
		if exists && (!fi.ModTime().Equal(s.ModTime) || fi.Size() != s.Size) {
			return false
		}
		if want[s.Path] {
			seen++
		}
	}
	return seen == len(want)
}

// SortedRuleIDs is a helper for stable output.
func SortedRuleIDs(rules []Rule) []string {
	ids := make([]string, 0, len(rules))
	for _, r := range rules {
		ids = append(ids, r.ID)
	}
	sort.Strings(ids)
	return ids
}
