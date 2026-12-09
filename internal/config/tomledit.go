package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// The TOML editor performs targeted, comment-preserving edits: it locates the
// exact byte span of a key's value (handling multi-line arrays and strings)
// and replaces only that span. Structural edits on arrays of tables
// ([[rules]], [[gate.checks]]) add or remove whole blocks and edit keys inside
// a block in place, so comments on untouched rules survive.

// ErrNotFound is returned when an edit targets a missing key or block.
var ErrNotFound = errors.New("tomledit: not found")

type tomlTable struct {
	path       []string
	isArray    bool
	headerLine int // -1 for the root table
	endLine    int // exclusive
}

type tomlKV struct {
	table    int // index into doc.tables
	key      []string
	line     int // line of the key
	endLine  int // line where the value ends
	valStart int // byte offset in lines[line] where the value starts
	valEnd   int // byte offset in lines[endLine] where the value ends
}

type tomlDoc struct {
	lines  []string
	tables []tomlTable
	kvs    []tomlKV
}

func parseDoc(src string) (*tomlDoc, error) {
	d := &tomlDoc{lines: strings.Split(src, "\n")}
	d.tables = append(d.tables, tomlTable{headerLine: -1})
	cur := 0
	for i := 0; i < len(d.lines); i++ {
		line := d.lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			isArray := strings.HasPrefix(trimmed, "[[")
			inner := trimmed
			if isArray {
				end := strings.Index(inner, "]]")
				if end < 0 {
					return nil, fmt.Errorf("tomledit: line %d: unterminated table header", i+1)
				}
				inner = inner[2:end]
			} else {
				end := closingBracket(inner)
				if end < 0 {
					return nil, fmt.Errorf("tomledit: line %d: unterminated table header", i+1)
				}
				inner = inner[1:end]
			}
			p, err := splitKey(inner)
			if err != nil {
				return nil, fmt.Errorf("tomledit: line %d: %w", i+1, err)
			}
			d.tables[cur].endLine = i
			d.tables = append(d.tables, tomlTable{path: p, isArray: isArray, headerLine: i})
			cur = len(d.tables) - 1
			continue
		}
		eq := keyValueSplit(line)
		if eq < 0 {
			return nil, fmt.Errorf("tomledit: line %d: expected key = value", i+1)
		}
		key, err := splitKey(line[:eq])
		if err != nil {
			return nil, fmt.Errorf("tomledit: line %d: %w", i+1, err)
		}
		start := eq + 1
		for start < len(line) && (line[start] == ' ' || line[start] == '\t') {
			start++
		}
		endLine, endCol, err := scanValue(d.lines, i, start)
		if err != nil {
			return nil, fmt.Errorf("tomledit: line %d: %w", i+1, err)
		}
		d.kvs = append(d.kvs, tomlKV{table: cur, key: key, line: i, endLine: endLine, valStart: start, valEnd: endCol})
		i = endLine
	}
	d.tables[cur].endLine = len(d.lines)
	return d, nil
}

func closingBracket(s string) int {
	inStr := byte(0)
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr != 0:
			if c == '\\' && inStr == '"' {
				i++
			} else if c == inStr {
				inStr = 0
			}
		case c == '"' || c == '\'':
			inStr = c
		case c == ']':
			return i
		}
	}
	return -1
}

// keyValueSplit returns the index of the '=' separating key and value, honoring quoted keys.
func keyValueSplit(line string) int {
	inStr := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inStr != 0:
			if c == '\\' && inStr == '"' {
				i++
			} else if c == inStr {
				inStr = 0
			}
		case c == '"' || c == '\'':
			inStr = c
		case c == '#':
			return -1
		case c == '=':
			return i
		}
	}
	return -1
}

// splitKey parses a dotted TOML key (bare, "basic" or 'literal' segments).
func splitKey(s string) ([]string, error) {
	var out []string
	s = strings.TrimSpace(s)
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t")
		var seg string
		switch s[0] {
		case '"':
			end := 1
			var b strings.Builder
			for ; end < len(s) && s[end] != '"'; end++ {
				if s[end] == '\\' && end+1 < len(s) {
					end++
					switch s[end] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					default:
						b.WriteByte(s[end])
					}
					continue
				}
				b.WriteByte(s[end])
			}
			if end >= len(s) {
				return nil, errors.New("unterminated quoted key")
			}
			seg = b.String()
			s = s[end+1:]
		case '\'':
			end := strings.IndexByte(s[1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated literal key")
			}
			seg = s[1 : end+1]
			s = s[end+2:]
		default:
			end := strings.IndexAny(s, ". \t")
			if end < 0 {
				end = len(s)
			}
			seg = s[:end]
			s = s[end:]
			if seg == "" {
				return nil, errors.New("empty key segment")
			}
		}
		out = append(out, seg)
		s = strings.TrimLeft(s, " \t")
		if strings.HasPrefix(s, ".") {
			s = s[1:]
			continue
		}
		if s != "" {
			return nil, fmt.Errorf("unexpected %q in key", s)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("empty key")
	}
	return out, nil
}

// scanValue finds where a value starting at lines[line][col] ends.
func scanValue(lines []string, line, col int) (int, int, error) {
	depth := 0
	inStr := ""
	lastSignificant := col
	for l := line; l < len(lines); l++ {
		s := lines[l]
		start := 0
		if l == line {
			start = col
		}
		for i := start; i < len(s); i++ {
			c := s[i]
			if inStr != "" {
				if inStr == `"` || inStr == `"""` {
					if c == '\\' {
						i++
						continue
					}
				}
				if strings.HasPrefix(s[i:], inStr) {
					i += len(inStr) - 1
					inStr = ""
					lastSignificant = i + 1
				}
				continue
			}
			switch {
			case strings.HasPrefix(s[i:], `"""`) || strings.HasPrefix(s[i:], `'''`):
				inStr = s[i : i+3]
				i += 2
			case c == '"' || c == '\'':
				inStr = string(c)
			case c == '[' || c == '{':
				depth++
				lastSignificant = i + 1
			case c == ']' || c == '}':
				depth--
				lastSignificant = i + 1
			case c == '#':
				i = len(s)
				continue
			case c == ' ' || c == '\t' || c == '\r':
			default:
				lastSignificant = i + 1
			}
		}
		if inStr == `"` || inStr == `'` {
			return 0, 0, errors.New("unterminated string")
		}
		if depth == 0 && inStr == "" {
			return l, lastSignificant, nil
		}
		lastSignificant = 0
	}
	return 0, 0, errors.New("unterminated value")
}

func eqPath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// findKV locates the kv for a full path outside arrays of tables.
func (d *tomlDoc) findKV(path []string) int {
	for i, kv := range d.kvs {
		t := d.tables[kv.table]
		if t.isArray {
			continue
		}
		full := append(append([]string{}, t.path...), kv.key...)
		if eqPath(full, path) {
			return i
		}
	}
	return -1
}

func (d *tomlDoc) render() string { return strings.Join(d.lines, "\n") }

func (d *tomlDoc) replaceValue(kv tomlKV, text string) {
	first := d.lines[kv.line][:kv.valStart]
	last := d.lines[kv.endLine][kv.valEnd:]
	repl := strings.Split(first+text+last, "\n")
	out := append([]string{}, d.lines[:kv.line]...)
	out = append(out, repl...)
	out = append(out, d.lines[kv.endLine+1:]...)
	d.lines = out
}

// lastContentLine returns the last key/value line inside a table (or its header).
func (d *tomlDoc) lastContentLine(ti int) int {
	t := d.tables[ti]
	last := t.headerLine
	for _, kv := range d.kvs {
		if kv.table == ti && kv.endLine > last {
			last = kv.endLine
		}
	}
	return last
}

func (d *tomlDoc) insertAfter(line int, text ...string) {
	out := append([]string{}, d.lines[:line+1]...)
	out = append(out, text...)
	out = append(out, d.lines[line+1:]...)
	d.lines = out
}

// EncodeValue renders a Go value as a TOML value literal.
func EncodeValue(v any) (string, error) {
	switch t := v.(type) {
	case Duration:
		return quoteTOML(t.Duration.String()), nil
	case string:
		return quoteTOML(t), nil
	case []string:
		parts := make([]string, len(t))
		for i, s := range t {
			parts[i] = quoteTOML(s)
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case nil:
		return "", errors.New("tomledit: cannot encode nil")
	}
	b, err := toml.Marshal(map[string]any{"v": v})
	if err != nil {
		return "", fmt.Errorf("tomledit: encode: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if !strings.HasPrefix(s, "v = ") {
		// Tables render as sections; not supported as inline values here.
		return "", fmt.Errorf("tomledit: value of type %T cannot be inlined", v)
	}
	return s[len("v = "):], nil
}

// quoteTOML renders s as a TOML basic string.
func quoteTOML(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func formatKey(k string) string {
	for _, r := range k {
		if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return fmt.Sprintf("%q", k)
		}
	}
	if k == "" {
		return `""`
	}
	return k
}

func formatPath(p []string) string {
	parts := make([]string, len(p))
	for i, s := range p {
		parts[i] = formatKey(s)
	}
	return strings.Join(parts, ".")
}

// SetValue sets the value at a dotted path, preserving all comments.
func SetValue(src []byte, path []string, value any) ([]byte, error) {
	if len(path) == 0 {
		return nil, errors.New("tomledit: empty path")
	}
	text, err := EncodeValue(value)
	if err != nil {
		return nil, err
	}
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	if i := d.findKV(path); i >= 0 {
		d.replaceValue(d.kvs[i], text)
		return []byte(d.render()), nil
	}
	parent, key := path[:len(path)-1], path[len(path)-1]
	for ti, t := range d.tables {
		if !t.isArray && eqPath(t.path, parent) && (t.headerLine >= 0 || len(parent) == 0) {
			at := d.lastContentLine(ti)
			if ti == 0 && at < 0 {
				// Empty root: insert before the first header, after leading comments.
				at = -1
				for i, l := range d.lines {
					if tl := strings.TrimSpace(l); tl != "" && !strings.HasPrefix(tl, "#") {
						break
					}
					at = i
				}
				if len(d.tables) > 1 && at >= d.tables[1].headerLine {
					at = d.tables[1].headerLine - 1
				}
			}
			d.insertAfter(at, formatKey(key)+" = "+text)
			return []byte(d.render()), nil
		}
	}
	// No such table: append a new one.
	out := strings.TrimRight(d.render(), "\n")
	if len(parent) == 0 {
		out = formatKey(key) + " = " + text + "\n" + out
	} else {
		out += "\n\n[" + formatPath(parent) + "]\n" + formatKey(key) + " = " + text
	}
	return []byte(out + "\n"), nil
}

// DeleteKey removes a key (and its value lines) at a dotted path.
func DeleteKey(src []byte, path []string) ([]byte, error) {
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	i := d.findKV(path)
	if i < 0 {
		return nil, ErrNotFound
	}
	kv := d.kvs[i]
	d.lines = append(d.lines[:kv.line], d.lines[kv.endLine+1:]...)
	return []byte(d.render()), nil
}

// arrayBlock locates the [[name]] block whose matchKey equals matchVal.
func (d *tomlDoc) arrayBlock(name []string, matchKey, matchVal string) int {
	for ti, t := range d.tables {
		if !t.isArray || !eqPath(t.path, name) {
			continue
		}
		for _, kv := range d.kvs {
			if kv.table == ti && len(kv.key) == 1 && kv.key[0] == matchKey {
				raw := strings.TrimSpace(d.lines[kv.line][kv.valStart:])
				if kv.endLine == kv.line {
					raw = d.lines[kv.line][kv.valStart:kv.valEnd]
				}
				var v struct{ V string }
				if err := toml.Unmarshal([]byte("V = "+raw), &v); err == nil && v.V == matchVal {
					return ti
				}
			}
		}
	}
	return -1
}

// SetInArrayTable sets key=value inside the [[name]] block identified by
// matchKey=matchVal.
func SetInArrayTable(src []byte, name []string, matchKey, matchVal, key string, value any) ([]byte, error) {
	text, err := EncodeValue(value)
	if err != nil {
		return nil, err
	}
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	ti := d.arrayBlock(name, matchKey, matchVal)
	if ti < 0 {
		return nil, fmt.Errorf("%w: [[%s]] %s=%q", ErrNotFound, formatPath(name), matchKey, matchVal)
	}
	for _, kv := range d.kvs {
		if kv.table == ti && len(kv.key) == 1 && kv.key[0] == key {
			d.replaceValue(kv, text)
			return []byte(d.render()), nil
		}
	}
	d.insertAfter(d.lastContentLine(ti), formatKey(key)+" = "+text)
	return []byte(d.render()), nil
}

// DeleteInArrayTable removes key from the identified [[name]] block.
func DeleteInArrayTable(src []byte, name []string, matchKey, matchVal, key string) ([]byte, error) {
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	ti := d.arrayBlock(name, matchKey, matchVal)
	if ti < 0 {
		return nil, ErrNotFound
	}
	for _, kv := range d.kvs {
		if kv.table == ti && len(kv.key) == 1 && kv.key[0] == key {
			d.lines = append(d.lines[:kv.line], d.lines[kv.endLine+1:]...)
			return []byte(d.render()), nil
		}
	}
	return src, nil
}

// KV is an ordered key/value for appended blocks.
type KV struct {
	Key   string
	Value any
}

// AppendArrayTable appends a new [[name]] block after the last existing one
// (or at the end of the document).
func AppendArrayTable(src []byte, name []string, fields []KV) ([]byte, error) {
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	block := []string{"", "[[" + formatPath(name) + "]]"}
	for _, f := range fields {
		if f.Value == nil {
			continue
		}
		if s, ok := f.Value.([]string); ok && len(s) == 0 {
			continue
		}
		text, err := EncodeValue(f.Value)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", f.Key, err)
		}
		block = append(block, formatKey(f.Key)+" = "+text)
	}
	last := -1
	for ti, t := range d.tables {
		if t.isArray && eqPath(t.path, name) {
			last = ti
		}
	}
	if last >= 0 {
		d.insertAfter(d.lastContentLine(last), block...)
		return []byte(d.render()), nil
	}
	out := strings.TrimRight(d.render(), "\n") + "\n" + strings.Join(block, "\n") + "\n"
	return []byte(out), nil
}

// DeleteArrayTable removes the identified [[name]] block together with the
// comment lines directly attached above its header.
func DeleteArrayTable(src []byte, name []string, matchKey, matchVal string) ([]byte, error) {
	d, err := parseDoc(string(src))
	if err != nil {
		return nil, err
	}
	ti := d.arrayBlock(name, matchKey, matchVal)
	if ti < 0 {
		return nil, ErrNotFound
	}
	t := d.tables[ti]
	start := t.headerLine
	for start > 0 && strings.HasPrefix(strings.TrimSpace(d.lines[start-1]), "#") {
		start--
	}
	end := t.endLine
	// Keep the blank line separating the next block, drop our trailing blanks.
	for end > start && end-1 > t.headerLine && strings.TrimSpace(d.lines[end-1]) == "" && end < len(d.lines) {
		end--
	}
	d.lines = append(d.lines[:start], d.lines[end:]...)
	return []byte(d.render()), nil
}
