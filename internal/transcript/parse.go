package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ErrNotStep is returned by ParseLine for well-formed JSON that is not a
// transcript step (no step_index or no type).
var ErrNotStep = errors.New("transcript: line is not a step (missing step_index or type)")

// rawStep mirrors one transcript line. String fields are plain strings: a
// value of another JSON type yields a field-level UnmarshalTypeError, which
// ParseLine tolerates (the field stays empty) so one odd field never hides
// a tool output.
type rawStep struct {
	StepIndex       flexIndex     `json:"step_index"`
	Source          string        `json:"source"`
	Type            string        `json:"type"`
	Status          string        `json:"status"`
	CreatedAt       flexTime      `json:"created_at"`
	Content         string        `json:"content"`
	Model           string        `json:"model"`
	InputTokens     flexInt       `json:"input_tokens"`
	CacheReadTokens flexInt       `json:"cache_read_tokens"`
	OutputTokens    flexInt       `json:"output_tokens"`
	ToolCalls       []rawToolCall `json:"tool_calls"`
	Thinking        string        `json:"thinking"`
	TruncatedFields []string      `json:"truncated_fields"`
	Media           []rawMedia    `json:"media"`
	Error           flexText      `json:"error"`
}

type rawToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type rawMedia struct {
	MimeType string `json:"mime_type"`
	URI      string `json:"uri"`
}

// ParseLine decodes one transcript line (unknown fields ignored, numeric
// fields accepted as numbers or numeric strings, timestamps RFC3339/epoch).
// Tool-call argument values stored as JSON-encoded strings are decoded to
// their natural types; a value the host truncated keeps its decoded head
// followed by "\n<truncated N bytes>".
func ParseLine(b []byte) (Step, error) {
	raw := len(b)
	b = trimLine(b)
	if len(b) == 0 {
		return Step{}, fmt.Errorf("transcript: empty line: %w", ErrNotStep)
	}
	var r rawStep
	if err := json.Unmarshal(b, &r); err != nil {
		var te *json.UnmarshalTypeError
		if !errors.As(err, &te) || te.Field == "" {
			return Step{}, fmt.Errorf("transcript: decode line: %w", err)
		}
	}
	if !r.StepIndex.set || r.Type == "" {
		return Step{}, ErrNotStep
	}
	s := Step{
		Index:           r.StepIndex.v,
		Source:          r.Source,
		Type:            r.Type,
		Status:          r.Status,
		CreatedAt:       r.CreatedAt.t,
		Content:         r.Content,
		Model:           r.Model,
		InputTokens:     int(r.InputTokens),
		CacheReadTokens: int(r.CacheReadTokens),
		OutputTokens:    int(r.OutputTokens),
		Thinking:        r.Thinking,
		TruncatedFields: r.TruncatedFields,
		Error:           string(r.Error),
		RawBytes:        raw,
	}
	if s.Truncated("content") {
		s.ContentElided = elidedBytes(s.Content)
	}
	if s.Truncated("thinking") {
		s.ThinkingElided = elidedBytes(s.Thinking)
	}
	if len(r.ToolCalls) > 0 {
		argsTruncated := s.Truncated("tool_calls")
		s.ToolCalls = make([]ToolCall, 0, len(r.ToolCalls))
		for _, tc := range r.ToolCalls {
			args, elided := decodeArgs(tc.Args, argsTruncated)
			s.ArgsElided += elided
			s.ToolCalls = append(s.ToolCalls, ToolCall{Name: tc.Name, Args: args})
		}
	}
	for _, m := range r.Media {
		if m.MimeType != "" || m.URI != "" {
			s.Media = append(s.Media, Media(m))
		}
	}
	return s, nil
}

// trimLine strips a UTF-8 BOM, the line terminator and surrounding blanks.
func trimLine(b []byte) []byte {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	return bytes.TrimSpace(b)
}

// --- tolerant scalar decoders -------------------------------------------

// flexIndex is an integer that remembers whether it was present.
type flexIndex struct {
	v   int
	set bool
}

func (f *flexIndex) UnmarshalJSON(b []byte) error {
	v, ok := parseFlexInt(b)
	f.v, f.set = v, ok
	return nil
}

// flexInt accepts integers, integral floats and numeric strings; anything
// else decodes to 0.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	v, _ := parseFlexInt(b)
	*f = flexInt(v)
	return nil
}

func parseFlexInt(b []byte) (int, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return 0, false
	}
	s := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return 0, false
		}
		s = strings.TrimSpace(s)
	}
	if s == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > math.MaxInt || n < math.MinInt {
			return 0, false
		}
		return int(n), true
	}
	x, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x > float64(math.MaxInt) || x < float64(math.MinInt) {
		return 0, false
	}
	return int(x), true
}

// flexText accepts a string, or any other JSON value as its compact text.
type flexText string

func (f *flexText) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) == 0 || string(b) == "null":
		*f = ""
	case b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			*f = flexText(b)
			return nil
		}
		*f = flexText(s)
	case b[0] == '{' || b[0] == '[':
		var buf bytes.Buffer
		if err := json.Compact(&buf, b); err != nil {
			*f = flexText(b)
			return nil
		}
		*f = flexText(buf.String())
	default:
		*f = flexText(b)
	}
	return nil
}

// flexTime accepts RFC3339 (and common variants), epoch seconds,
// milliseconds, microseconds or nanoseconds (numbers or numeric strings),
// and {"seconds","nanos"} objects. Unparseable values decode to the zero
// time rather than failing the line.
type flexTime struct{ t time.Time }

func (f *flexTime) UnmarshalJSON(b []byte) error {
	f.t = time.Time{}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	switch b[0] {
	case '"':
		var s string
		if json.Unmarshal(b, &s) == nil {
			f.t = parseTimeString(s)
		}
	case '{':
		var o struct {
			Seconds flexInt `json:"seconds"`
			Nanos   flexInt `json:"nanos"`
		}
		if json.Unmarshal(b, &o) == nil && (o.Seconds != 0 || o.Nanos != 0) {
			f.t = time.Unix(int64(o.Seconds), int64(o.Nanos)).UTC()
		}
	default:
		f.t = parseEpoch(string(b))
	}
	return nil
}

var timeLayouts = [...]string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
}

// parseTimeString parses an RFC3339-like timestamp or a numeric epoch.
// Zone-less timestamps are taken as UTC. Returns the zero time on failure.
func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if c := s[0]; c == '-' || (c >= '0' && c <= '9') {
		if !strings.ContainsAny(s, "T:") {
			return parseEpoch(s)
		}
	}
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// parseEpoch interprets a number by magnitude: seconds (< 1e11), ms
// (< 1e14), µs (< 1e17) or ns.
func parseEpoch(s string) time.Time {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		a := n
		if a < 0 {
			a = -a
		}
		switch {
		case a < 1e11:
			return time.Unix(n, 0).UTC()
		case a < 1e14:
			return time.UnixMilli(n).UTC()
		case a < 1e17:
			return time.UnixMicro(n).UTC()
		default:
			return time.Unix(0, n).UTC()
		}
	}
	x, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
		return time.Time{}
	}
	a := math.Abs(x)
	switch {
	case a < 1e11:
		sec, frac := math.Modf(x)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC()
	case a < 1e14:
		return time.UnixMicro(int64(x * 1e3)).UTC()
	case a < 1e17:
		return time.Unix(0, int64(x*1e3)).UTC()
	default:
		return time.Unix(0, int64(x)).UTC()
	}
}

// --- truncation markers -------------------------------------------------

const markerOpen = "<truncated "

// elidedBytes sums the N of every "<truncated N bytes>" marker in s.
func elidedBytes(s string) int {
	total := 0
	for {
		i := strings.Index(s, markerOpen)
		if i < 0 {
			return total
		}
		s = s[i+len(markerOpen):]
		n, rest, ok := markerCount(s)
		if ok {
			total += n
			s = rest
		}
	}
}

// markerCount parses "N bytes>" at the start of s.
func markerCount(s string) (int, string, bool) {
	j := 0
	for j < len(s) && j < 12 && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j == 0 || !strings.HasPrefix(s[j:], " bytes>") {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:j])
	if err != nil {
		return 0, s, false
	}
	return n, s[j+len(" bytes>"):], true
}

// cutTrailingMarker splits "head\n<truncated N bytes>" (the host's format
// for truncated tool-call argument values).
func cutTrailingMarker(s string) (head string, n int, ok bool) {
	i := strings.LastIndex(s, "\n"+markerOpen)
	if i < 0 {
		return "", 0, false
	}
	n, rest, ok := markerCount(s[i+1+len(markerOpen):])
	if !ok || rest != "" {
		return "", 0, false
	}
	return s[:i], n, true
}

func truncMarker(n int) string { return "\n" + markerOpen + strconv.Itoa(n) + " bytes>" }

// --- tool-call arguments ------------------------------------------------

// decodeArgs decodes a tool call's args object. Antigravity stores each
// value as a JSON-encoded string; those are decoded to their natural type.
// An args value that is itself a JSON string holding an object is accepted.
func decodeArgs(raw json.RawMessage, truncated bool) (map[string]any, int) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, 0
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, 0
		}
		s = strings.TrimSpace(s)
		if !strings.HasPrefix(s, "{") {
			return nil, 0
		}
		raw = []byte(s)
	}
	if raw[0] != '{' {
		return nil, 0
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, 0
	}
	out := make(map[string]any, len(m))
	elided := 0
	for k, v := range m {
		val, n := decodeArgValue(v, truncated)
		out[k] = val
		elided += n
	}
	return out, elided
}

func decodeArgValue(v json.RawMessage, truncated bool) (any, int) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return nil, 0
	}
	if v[0] != '"' {
		var x any
		if json.Unmarshal(v, &x) != nil {
			return string(v), 0
		}
		return x, 0
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return string(v), 0
	}
	return decodeEncoded(s, truncated)
}

// decodeEncoded decodes a JSON-encoded argument value; plain strings that
// are not JSON are returned unchanged.
func decodeEncoded(s string, truncated bool) (any, int) {
	if truncated {
		if head, n, ok := cutTrailingMarker(s); ok {
			return decodeHead(head) + truncMarker(n), n
		}
	}
	t := strings.TrimSpace(s)
	if t == "" {
		return s, 0
	}
	switch c := t[0]; {
	case c == '"' || c == '{' || c == '[' || c == '-' || (c >= '0' && c <= '9') || t == "true" || t == "false" || t == "null":
		var x any
		if json.Unmarshal([]byte(t), &x) == nil {
			return x, 0
		}
	}
	return s, 0
}

// decodeHead unquotes the head of a truncated JSON string literal. The cut
// may fall inside an escape sequence, so a few trailing bytes are dropped
// until the literal closes cleanly.
func decodeHead(head string) string {
	if !strings.HasPrefix(head, `"`) {
		return head
	}
	for cut := 0; cut <= 6 && cut < len(head); cut++ {
		var out string
		if json.Unmarshal([]byte(head[:len(head)-cut]+`"`), &out) == nil {
			return out
		}
	}
	return head[1:]
}

// --- GENERIC tool output ------------------------------------------------

// ToolOutput is a GENERIC step's content split into the host's timing
// header and the tool's own output.
type ToolOutput struct {
	CreatedAt   time.Time
	CompletedAt time.Time
	ExitCode    *int   // from "Command exited with code N" (run_command)
	Body        string // content without the header lines
}

// Duration is CompletedAt-CreatedAt, or 0 when either is unknown.
func (o ToolOutput) Duration() time.Duration {
	if o.CreatedAt.IsZero() || o.CompletedAt.IsZero() || o.CompletedAt.Before(o.CreatedAt) {
		return 0
	}
	return o.CompletedAt.Sub(o.CreatedAt)
}

// ParseToolOutput splits a GENERIC step's content into its "Created At:" /
// "Completed At:" header and body, and extracts a command exit code.
func ParseToolOutput(content string) ToolOutput {
	var out ToolOutput
	rest := content
	for rest != "" {
		line, tail, found := strings.Cut(rest, "\n")
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Created At:"):
			if out.CreatedAt.IsZero() {
				out.CreatedAt = parseTimeString(t[len("Created At:"):])
			}
		case strings.HasPrefix(t, "Completed At:"):
			if ts := parseTimeString(t[len("Completed At:"):]); !ts.IsZero() {
				out.CompletedAt = ts
			}
		default:
			out.Body = strings.TrimLeft(rest, "\r\n")
			out.ExitCode = exitCode(out.Body)
			return out
		}
		if !found {
			break
		}
		rest = tail
	}
	return out
}

var exitPrefixes = [...]string{"Command exited with code ", "Exit code: ", "exit code: ", "Exit status: "}

// exitCode finds a command exit code near the start of a tool output.
func exitCode(body string) *int {
	head := body
	if len(head) > 2048 {
		head = head[:2048]
	}
	for _, p := range exitPrefixes {
		i := strings.Index(head, p)
		if i < 0 || (i > 0 && head[i-1] != '\n') {
			continue
		}
		s := head[i+len(p):]
		j := 0
		if j < len(s) && s[j] == '-' {
			j++
		}
		for j < len(s) && j < 12 && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if n, err := strconv.Atoi(s[:j]); err == nil {
			return &n
		}
	}
	return nil
}

// --- USER_INPUT ---------------------------------------------------------

// metadataTags are host blocks wrapped around the user's words.
var metadataTags = [...]string{"ADDITIONAL_METADATA", "USER_SETTINGS_CHANGE", "EPHEMERAL_MESSAGE", "SKILL"}

// UserText extracts what the user typed from a USER_INPUT step's content:
// the <USER_REQUEST> body when present, otherwise the content without the
// host's metadata blocks.
func UserText(content string) string {
	if body, ok := tagBody(content, "USER_REQUEST"); ok {
		return strings.TrimSpace(body)
	}
	s := content
	for _, tag := range metadataTags {
		s = stripTag(s, tag)
	}
	return strings.TrimSpace(s)
}

func tagBody(s, tag string) (string, bool) {
	open := "<" + tag + ">"
	i := strings.Index(s, open)
	if i < 0 {
		return "", false
	}
	body := s[i+len(open):]
	if j := strings.Index(body, "</"+tag+">"); j >= 0 {
		body = body[:j]
	}
	return body, true
}

// stripTag removes every <tag ...>...</tag> block (an unclosed block runs to
// the end of s).
func stripTag(s, tag string) string {
	open, closing := "<"+tag, "</"+tag+">"
	from := 0
	for from < len(s) {
		i := strings.Index(s[from:], open)
		if i < 0 {
			return s
		}
		i += from
		if k := i + len(open); k < len(s) && s[k] != '>' && s[k] != ' ' && s[k] != '\n' {
			from = k // a longer tag name sharing the prefix
			continue
		}
		j := strings.Index(s[i:], closing)
		if j < 0 {
			return s[:i]
		}
		s = s[:i] + s[i+j+len(closing):]
		from = i
	}
	return s
}
