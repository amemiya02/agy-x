package transcript

import (
	"fmt"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"
)

// Config tunes Ledger thresholds. Zero fields take the package defaults.
type Config struct {
	ContextWindow      int // default 1_000_000 tokens
	LargeReadBytes     int // default 16 KiB
	VerboseOutputBytes int // default 8 KiB
}

// ToolClass groups Antigravity tool names by what they affect.
type ToolClass string

const (
	ClassRead    ToolClass = "read"
	ClassWrite   ToolClass = "write"
	ClassCommand ToolClass = "command"
	ClassMCP     ToolClass = "mcp"
	ClassBrowser ToolClass = "browser"
	ClassNetwork ToolClass = "network"
	ClassOther   ToolClass = "other"
)

var toolClasses = map[string]ToolClass{
	// read
	"view_file": ClassRead, "read_file": ClassRead, "view_file_outline": ClassRead, "view_code_item": ClassRead,
	"view_content_chunk": ClassRead, "grep_search": ClassRead, "find": ClassRead, "find_by_name": ClassRead,
	"list_directory": ClassRead, "list_dir": ClassRead, "codebase_search": ClassRead, "search_files": ClassRead,
	"file_search": ClassRead, "glob": ClassRead, "grep": ClassRead, "read_many_files": ClassRead, "ls": ClassRead,
	"read_terminal": ClassRead, "command_status": ClassRead, "read_resource": ClassRead, "list_resources": ClassRead,
	"view": ClassRead, "read": ClassRead, "search": ClassRead,
	// write
	"write_file": ClassWrite, "write_to_file": ClassWrite, "edit_file": ClassWrite, "replace_file_content": ClassWrite,
	"multi_replace_file_content": ClassWrite, "multi_edit": ClassWrite, "multiedit": ClassWrite, "edit": ClassWrite,
	"write": ClassWrite, "create_file": ClassWrite, "delete_file": ClassWrite, "delete_directory": ClassWrite,
	"delete": ClassWrite, "move": ClassWrite, "move_file": ClassWrite, "rename": ClassWrite, "rename_file": ClassWrite,
	"copy_file": ClassWrite, "create_directory": ClassWrite, "make_directory": ClassWrite, "mkdir": ClassWrite,
	"code_action": ClassWrite, "apply_patch": ClassWrite, "apply_diff": ClassWrite, "notebook_edit": ClassWrite,
	"insert_code": ClassWrite, "str_replace_editor": ClassWrite,
	// command
	"run_command": ClassCommand, "shell_exec": ClassCommand, "send_command_input": ClassCommand,
	"execute_command": ClassCommand, "run_shell_command": ClassCommand, "bash": ClassCommand, "shell": ClassCommand,
	"exec": ClassCommand, "run_terminal_command": ClassCommand, "terminal": ClassCommand, "powershell": ClassCommand,
	// network
	"read_url_content": ClassNetwork, "search_web": ClassNetwork, "web_search": ClassNetwork, "fetch": ClassNetwork,
	"fetch_url": ClassNetwork, "web_fetch": ClassNetwork, "webfetch": ClassNetwork, "websearch": ClassNetwork,
	"view_web_document_content_chunk": ClassNetwork, "http_request": ClassNetwork, "download_file": ClassNetwork,
	// mcp
	"mcp_tool": ClassMCP,
}

func normClassifyToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexAny(n, ":/"); i >= 0 && i+1 < len(n) {
		n = n[i+1:]
	}
	return strings.ReplaceAll(n, "-", "_")
}

// ClassifyTool maps an Antigravity tool name to its class.
func ClassifyTool(name string) ToolClass {
	full := strings.ToLower(name)
	n := normClassifyToolName(name)
	if c, ok := toolClasses[n]; ok {
		return c
	}
	if strings.Contains(full, "mcp") {
		return ClassMCP
	}
	if strings.HasPrefix(n, "browser") {
		return ClassBrowser
	}
	for _, p := range [...]string{"delete", "remove", "move", "rename", "write", "edit", "create", "replace", "apply",
		"patch", "insert", "append", "update", "save", "modify", "copy", "mkdir", "rmdir", "truncate", "chmod", "set_"} {
		if strings.HasPrefix(n, p) || strings.Contains(n, "_"+p) {
			return ClassWrite
		}
	}
	for _, k := range [...]string{"command", "shell", "exec", "terminal", "bash", "powershell", "script", "spawn", "process"} {
		if strings.Contains(n, k) {
			return ClassCommand
		}
	}
	for _, k := range [...]string{"url", "web", "http", "fetch", "download", "browse", "internet", "online"} {
		if strings.Contains(n, k) {
			return ClassNetwork
		}
	}
	for _, p := range [...]string{"view", "read", "list", "grep", "find", "search", "get", "show", "glob", "outline", "stat", "lookup", "inspect", "query"} {
		if strings.HasPrefix(n, p) || strings.Contains(n, "_"+p) {
			return ClassRead
		}
	}
	return ClassOther
}

// modelCap matches agy-x's 32 KiB cap on model-facing text summaries.
const modelCap = 32 * 1024

// EstimateTokens is the coarse bytes→tokens estimate used when the host does
// not report token counts (≈4 bytes/token for code and English).
func EstimateTokens(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + 3) / 4
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func truncateText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	marker := fmt.Sprintf("\n…[%d bytes truncated]…\n", len(s)-max)
	if len(marker)+16 >= max {
		return validPrefix(s, max)
	}
	budget := max - len(marker)
	head := budget * 2 / 3
	tail := budget - head
	h := validPrefix(s, head)
	t := validSuffix(s, tail)
	elided := len(s) - len(h) - len(t)
	marker = fmt.Sprintf("\n…[%d bytes truncated]…\n", elided)
	out := h + marker + t
	for len(out) > max && len(t) > 0 {
		t = validSuffix(t, len(t)-(len(out)-max))
		out = h + marker + t
	}
	return out
}

func truncateHead(s string, max int) string {
	if len(s) <= max {
		return s
	}
	marker := fmt.Sprintf("\n…[%d more bytes]", len(s)-max)
	if len(marker) >= max {
		return validPrefix(s, max)
	}
	return validPrefix(s, max-len(marker)) + marker
}

func validPrefix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func validSuffix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// lazyRegexp compiles a regexp on first use so importing pkg/transcript adds
// zero init-time compilation cost on latency-critical binaries (e.g. hooks).
type lazyRegexp struct {
	pattern string
	once    sync.Once
	re      *regexp.Regexp
}

var (
	lazyREMu  sync.Mutex
	lazyREAll []*lazyRegexp
)

func newLazyRE(pattern string) *lazyRegexp {
	r := &lazyRegexp{pattern: pattern}
	lazyREMu.Lock()
	lazyREAll = append(lazyREAll, r)
	lazyREMu.Unlock()
	return r
}

func compileAllRegexps() error {
	lazyREMu.Lock()
	rs := append([]*lazyRegexp(nil), lazyREAll...)
	lazyREMu.Unlock()
	for _, r := range rs {
		if _, err := regexp.Compile(r.pattern); err != nil {
			return fmt.Errorf("transcript: regexp %q: %w", r.pattern, err)
		}
	}
	return nil
}

func (r *lazyRegexp) get() *regexp.Regexp {
	r.once.Do(func() { r.re = regexp.MustCompile(r.pattern) })
	return r.re
}

func (r *lazyRegexp) MatchString(s string) bool            { return r.get().MatchString(s) }
func (r *lazyRegexp) FindStringSubmatch(s string) []string { return r.get().FindStringSubmatch(s) }
func (r *lazyRegexp) FindAllStringSubmatch(s string, n int) [][]string {
	return r.get().FindAllStringSubmatch(s, n)
}
func (r *lazyRegexp) ReplaceAllString(s, repl string) string {
	return r.get().ReplaceAllString(s, repl)
}

var (
	ansiRE   = newLazyRE(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)
	anchorRE = newLazyRE(`(?m)([A-Za-z]:)?[\w./\\@+-]+\.[A-Za-z0-9]+:\d+(:\d+)?`)
	signalRE = newLazyRE(`(?i)(\berror\b|\berr\b:|\bfail(ed|ure)?\b|panic:|fatal|exception|traceback|assert|expected|undefined|cannot|not found|unexpected|denied|✗|✘|\bE\d{3,5}\b|\bTS\d{3,5}\b|--- FAIL|^FAIL\b|\bwarning:)`)
	noiseRE  = newLazyRE(`(?i)^\s*(ok\s|pass\b|PASS\b|\d+ passing|=== RUN|--- PASS|downloading|compiling|building|info:)`)
)

func stripANSI(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\r", "")
}

func errorLines(output string, maxLines, maxBytes int) []string {
	output = stripANSI(output)
	lines := strings.Split(output, "\n")
	seen := make(map[string]bool)
	var out []string
	size := 0
	add := func(l string) bool {
		l = strings.TrimRight(l, " \t")
		if strings.TrimSpace(l) == "" || seen[l] {
			return true
		}
		if len(l) > 400 {
			l = validPrefix(l, 400) + "…"
		}
		if size+len(l)+1 > maxBytes || len(out) >= maxLines {
			return false
		}
		seen[l] = true
		out = append(out, l)
		size += len(l) + 1
		return true
	}
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if noiseRE.MatchString(l) {
			continue
		}
		if anchorRE.MatchString(l) || signalRE.MatchString(l) {
			if !add(l) {
				break
			}
			if i+1 < len(lines) && strings.HasPrefix(lines[i+1], " ") && !noiseRE.MatchString(lines[i+1]) {
				if !add(lines[i+1]) {
					break
				}
				i++
			}
		}
	}
	if len(out) == 0 {
		for i := len(lines) - 1; i >= 0 && len(out) < 8; i-- {
			if strings.TrimSpace(lines[i]) != "" {
				out = append([]string{strings.TrimRight(lines[i], " \t")}, out...)
			}
		}
	}
	return out
}

// fileURIPath decodes file:// URIs into local paths (mirroring internal/fileuri.Path).
func fileURIPath(p string) (string, bool) {
	if len(p) < 7 || !strings.EqualFold(p[:7], "file://") {
		return p, true
	}
	rest := p[7:]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	if u, err := url.PathUnescape(rest); err == nil {
		rest = u
	}
	if len(rest) >= 10 && strings.EqualFold(rest[:10], "localhost/") {
		rest = rest[9:]
	}
	dev := rest
	if len(dev) > 4 && dev[:2] == "//" && (dev[2] == '.' || dev[2] == '?') && dev[3] == '/' {
		dev = dev[2:]
	}
	if len(dev) > 2 && (dev[0] == '.' || dev[0] == '?') && dev[1] == '/' {
		if d := dev[2:]; isWinDrive(d) {
			return d, true
		} else if len(d) > 4 && strings.EqualFold(d[:4], "UNC/") {
			rest = d[4:]
		}
	}
	switch {
	case len(rest) > 2 && rest[0] == '/' && isWinDrive(rest[1:]):
		return rest[1:], true
	case isWinDrive(rest):
		return rest, true
	case rest == "" || rest[0] == '/':
		return rest, true
	case runtime.GOOS == "windows":
		return "//" + rest, true
	}
	return p, false
}

func isWinDrive(s string) bool {
	return len(s) > 1 && s[1] == ':' && isASCIILetter(s[0]) && (len(s) == 2 || s[2] == '/')
}

func isASCIILetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }
