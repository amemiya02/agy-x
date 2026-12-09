package transcript

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/amemiya02/agy-x/internal/policy"
)

// Class returns the policy class of the call's tool: read, write, command,
// mcp, browser, network or other (policy.ClassifyTool).
func (c ToolCall) Class() string { return string(policy.ClassifyTool(c.Name)) }

// Arg returns the argument whose key matches name case-insensitively,
// ignoring '_' and '-'.
func (c ToolCall) Arg(name string) (any, bool) {
	if v, ok := c.Args[name]; ok {
		return v, true
	}
	for k, v := range c.Args {
		if sameKey(k, name) {
			return v, true
		}
	}
	return nil, false
}

// ArgString returns the first of keys present as a non-empty scalar,
// formatted as text.
func (c ToolCall) ArgString(keys ...string) string {
	for _, k := range keys {
		if v, ok := c.Arg(k); ok {
			if s := scalarString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

var (
	commandArgKeys = []string{"CommandLine", "Command", "Cmd"}
	pathArgKeys    = []string{"Path", "AbsolutePath", "TargetFile", "File", "FilePath", "Uri", "FileUri",
		"DirectoryPath", "Directory", "SearchPath", "SearchDirectory", "Source", "Destination", "From", "To", "Dir"}
	multiPathKeys = []string{"Paths", "Files", "TargetFiles", "AbsolutePaths", "FilePaths"}
	queryArgKeys  = []string{"Query", "Pattern", "SearchQuery", "Url", "URL", "Uri"}
	serverArgKeys = []string{"ServerName", "Server", "McpServer", "McpServerName"}
)

// Target is the call's primary subject for display and grouping: the
// command line for command tools, the first path for file tools, the query
// or URL for search/network tools, "server/tool" for MCP calls.
func (c ToolCall) Target() string {
	switch policy.ClassifyTool(c.Name) {
	case policy.ClassCommand:
		if s := c.ArgString(commandArgKeys...); s != "" {
			return s
		}
		return c.ArgString("Input", "Text")
	case policy.ClassNetwork, policy.ClassBrowser:
		if s := c.ArgString(queryArgKeys...); s != "" {
			return s
		}
	case policy.ClassMCP:
		tool := c.ArgString("ToolName", "Tool", "Name")
		if srv := c.Server(); srv != "" && tool != "" {
			return srv + "/" + tool
		}
		if tool != "" {
			return tool
		}
	}
	if p := c.ArgString(pathArgKeys...); p != "" {
		return cleanPath(p)
	}
	if ps := c.Paths(); len(ps) > 0 {
		return ps[0]
	}
	return c.ArgString(queryArgKeys...)
}

// Paths lists every file path the call names (single and list-valued path
// arguments plus Edits[].Path), cleaned, in argument order.
func (c ToolCall) Paths() []string {
	var out []string
	add := func(p string) {
		if p = cleanPath(p); p != "" {
			for _, q := range out {
				if q == p {
					return
				}
			}
			out = append(out, p)
		}
	}
	for _, k := range pathArgKeys {
		if v, ok := c.Arg(k); ok {
			add(scalarString(v))
		}
	}
	for _, k := range multiPathKeys {
		if v, ok := c.Arg(k); ok {
			for _, p := range stringList(v) {
				add(p)
			}
		}
	}
	if v, ok := c.Arg("Edits"); ok {
		if list, ok := v.([]any); ok {
			for _, e := range list {
				if m, ok := e.(map[string]any); ok {
					for k, pv := range m {
						if sameKey(k, "path") || sameKey(k, "filepath") || sameKey(k, "targetfile") {
							add(scalarString(pv))
						}
					}
				}
			}
		}
	}
	return out
}

// Server is the MCP server an MCP-class call targets: a ServerName-style
// argument, else the prefix of a "server/tool" or "server:tool" name.
func (c ToolCall) Server() string {
	if policy.ClassifyTool(c.Name) != policy.ClassMCP {
		return ""
	}
	if s := c.ArgString(serverArgKeys...); s != "" {
		return s
	}
	if i := strings.IndexAny(c.Name, "/:"); i > 0 {
		return c.Name[:i]
	}
	return ""
}

// readRange is "start-end" for ranged reads ("" when the whole file is read).
func (c ToolCall) readRange() string {
	start := c.ArgString("StartLine", "Offset", "LineStart")
	end := c.ArgString("EndLine", "Limit", "LineEnd")
	if start == "" && end == "" {
		return ""
	}
	return start + "-" + end
}

// sameKey reports normKey(a) == normKey(b), without allocating for ASCII keys.
func sameKey(a, b string) bool {
	i, j := 0, 0
	for {
		for i < len(a) && (a[i] == '_' || a[i] == '-' || a[i] == ' ') {
			i++
		}
		for j < len(b) && (b[j] == '_' || b[j] == '-' || b[j] == ' ') {
			j++
		}
		if i == len(a) || j == len(b) {
			return i == len(a) && j == len(b)
		}
		x, y := a[i], b[j]
		if x >= utf8.RuneSelf || y >= utf8.RuneSelf {
			return normKey(a) == normKey(b)
		}
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
		i, j = i+1, j+1
	}
}

func normKey(k string) string {
	k = strings.ToLower(k)
	if strings.ContainsAny(k, "_- ") {
		k = strings.NewReplacer("_", "", "-", "", " ", "").Replace(k)
	}
	return k
}

// cleanPath strips a file:// scheme and cleans the path lexically.
func cleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(p, "file://"); ok {
		p = after
		if len(p) > 2 && p[0] == '/' && p[2] == ':' {
			p = p[1:] // file:///C:/x
		}
	}
	if strings.Contains(p, markerOpen) {
		return p
	}
	return filepath.Clean(p)
}

// scalarString formats strings, numbers and booleans; other values yield "".
func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}

func stringList(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s := scalarString(e); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return x
	case string:
		if x != "" {
			return []string{x}
		}
	}
	return nil
}

// --- canonical argument matching ----------------------------------------

// maxCanonValue bounds one retained canonical argument value.
const maxCanonValue = 8 << 10

// canonVal is a canonical argument value. prefix marks values whose tail is
// unknown (host truncation or the retention cap): they match any value
// that starts with s. skip marks values that cannot be compared (a
// truncated structured value).
type canonVal struct {
	s      string
	prefix bool
	skip   bool
}

// canonArgs maps normalized keys to canonical values.
type canonArgs map[string]canonVal

func makeCanonArgs(args map[string]any) canonArgs {
	if len(args) == 0 {
		return nil
	}
	out := make(canonArgs, len(args))
	for k, v := range args {
		cv := canonVal{s: canon(v)}
		if s, ok := v.(string); ok {
			if head, _, cut := cutTrailingMarker(s); cut {
				t := strings.TrimSpace(head)
				if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
					cv = canonVal{skip: true}
				} else {
					cv = canonVal{s: head, prefix: true}
				}
			}
		}
		if len(cv.s) > maxCanonValue {
			cv.s, cv.prefix = clipBytes(cv.s, maxCanonValue), true
		}
		out[normKey(k)] = cv
	}
	return out
}

// matchArgs reports whether a recorded call's arguments are consistent with
// a hook payload's: every key present on both sides must agree and, unless
// both sides are empty, at least one key must be compared.
func matchArgs(rec canonArgs, query map[string]any) bool {
	if len(rec) == 0 && len(query) == 0 {
		return true
	}
	compared := 0
	for k, v := range query {
		r, ok := rec[normKey(k)]
		if !ok || r.skip {
			continue
		}
		q := canon(v)
		if r.prefix {
			if !strings.HasPrefix(q, r.s) {
				return false
			}
		} else if q != r.s {
			return false
		}
		compared++
	}
	return compared > 0
}

// canon renders a value so that equivalent spellings compare equal:
// numbers and numeric strings, booleans and "true"/"false", JSON-encoded
// structures and the structures themselves, map key case and order.
func canon(v any) string {
	var b strings.Builder
	writeCanon(&b, v, true)
	return b.String()
}

func writeCanon(b *strings.Builder, v any, top bool) {
	switch x := v.(type) {
	case nil:
		if !top {
			b.WriteString("null")
		}
	case string:
		if t := strings.TrimSpace(x); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
			var dec any
			if json.Unmarshal([]byte(t), &dec) == nil {
				writeCanon(b, dec, top)
				return
			}
		}
		if top {
			b.WriteString(x)
		} else {
			b.WriteString(strconv.Quote(x))
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		byNorm := make(map[string]any, len(x))
		for k, e := range x {
			nk := normKey(k)
			if _, dup := byNorm[nk]; !dup {
				keys = append(keys, nk)
			}
			byNorm[nk] = e
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(k))
			b.WriteByte(':')
			writeCanon(b, byNorm[k], false)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanon(b, e, false)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(e))
		}
		b.WriteByte(']')
	default:
		if s := scalarString(x); s != "" {
			if !top {
				// Numbers and booleans compare equal to their string spelling.
				b.WriteString(strconv.Quote(s))
			} else {
				b.WriteString(s)
			}
			return
		}
		raw, err := json.Marshal(x)
		if err != nil {
			b.WriteString("?")
			return
		}
		var dec any
		if json.Unmarshal(raw, &dec) == nil {
			writeCanon(b, dec, top)
		}
	}
}
