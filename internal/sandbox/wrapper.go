package sandbox

import (
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// WrapParams/WrapperCommandLine produce the deterministic, side-effect-free
// command line injected by PreToolUse overwrite.
type WrapParams struct {
	Exe            string // absolute path to agy-x
	Profile        string
	Workspace      string
	Worktree       string
	Cwd            string
	ConversationID string
	CommandHash    string
	Command        string // original command line
	GOOS           string // target OS (runtime.GOOS in production)
	WindowsShell   string
}

// Flag names shared by WrapperCommandLine, ParseWrapper and Main. Every value
// flag also has a "-b64" variant carrying base64(UTF-8 value), used when a
// value cannot be expressed safely in the target shell's quoting.
const (
	flagProfile = "profile"
	flagWS      = "ws"
	flagWT      = "wt"
	flagCwd     = "cwd"
	flagConv    = "conv"
	flagHash    = "hash"
	flagShell   = "shell"
	flagCmdB64  = "cmd-b64"
)

var valueFlags = map[string]bool{
	flagProfile: true, flagWS: true, flagWT: true, flagCwd: true,
	flagConv: true, flagHash: true, flagShell: true,
}

// WrapperCommandLine renders the wrapper:
//
// POSIX: '<exe>' sbx --profile P --ws '<ws>' [--wt '<wt>'] [--cwd '<cwd>'] --conv C --hash H -c '<command>'
// (single-quoted; each embedded ' becomes \' between quoted segments; exe and
// paths are quoted the same way). Empty
// optional values are omitted. Values containing NUL use the -b64 flag form.
//
// Windows PowerShell/pwsh: & '<exe>' sbx ... --shell <shell> --cmd-b64 <base64(UTF-8 command)>
// Windows cmd: "<exe>" sbx ... --shell cmd --cmd-b64 <base64(UTF-8 command)>
// Values that the Windows shell cannot carry verbatim use the -b64 flag form.
//
// The result round-trips exactly through ParseWrapper.
func WrapperCommandLine(p WrapParams) string {
	if targetGOOS(p.GOOS) == "windows" {
		return windowsWrapper(p)
	}
	return posixWrapper(p)
}

func targetGOOS(goos string) string {
	if goos == "" {
		return runtime.GOOS
	}
	return goos
}

// hostPosixGOOS is the GOOS ParseWrapper reports for POSIX-form lines: the
// line does not say which POSIX system it targets, so the host's is assumed.
func hostPosixGOOS() string {
	if runtime.GOOS == "windows" {
		return "linux"
	}
	return runtime.GOOS
}

// canonicalWrapParams is what ParseWrapper(WrapperCommandLine(p)) returns:
// GOOS collapses to the line family and WindowsShell is meaningful only for
// Windows lines.
func canonicalWrapParams(p WrapParams) WrapParams {
	if targetGOOS(p.GOOS) == "windows" {
		p.GOOS = "windows"
		p.WindowsShell = canonicalWindowsShell(p.WindowsShell)
	} else {
		p.GOOS = hostPosixGOOS()
		p.WindowsShell = ""
	}
	return p
}

type wrapField struct {
	flag, value string
	path        bool // always quoted (paths)
}

func wrapFields(p WrapParams) []wrapField {
	return []wrapField{
		{flagProfile, p.Profile, false},
		{flagWS, p.Workspace, true},
		{flagWT, p.Worktree, true},
		{flagCwd, p.Cwd, true},
		{flagConv, p.ConversationID, false},
		{flagHash, p.CommandHash, false},
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// --- POSIX ---------------------------------------------------------------

// shQuote single-quotes s for sh/bash/zsh/dash/ksh. Embedded single quotes
// become \' between quoted segments and no empty quote pair is ever
// produced, so zsh's RC_QUOTES option cannot change the meaning.
func shQuote(s string) string {
	if s == "" {
		return "''"
	}
	parts := strings.Split(s, "'")
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteString(`\'`)
		}
		if part != "" {
			b.WriteByte('\'')
			b.WriteString(part)
			b.WriteByte('\'')
		}
	}
	return b.String()
}

// shBare reports whether s can appear unquoted in every supported POSIX shell
// without expansion (no globbing, tilde, brace, parameter, history or zsh
// EQUALS expansion).
func shBare(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_.:@+,/-", r):
		default:
			return false
		}
	}
	return true
}

func posixWrapper(p WrapParams) string {
	words := []string{shQuote(p.Exe), "sbx"}
	for _, f := range wrapFields(p) {
		switch {
		case f.value == "":
		case strings.ContainsRune(f.value, 0):
			words = append(words, "--"+f.flag+"-b64", b64(f.value))
		case f.path || !shBare(f.value):
			words = append(words, "--"+f.flag, shQuote(f.value))
		default:
			words = append(words, "--"+f.flag, f.value)
		}
	}
	if strings.ContainsRune(p.Command, 0) {
		words = append(words, "--"+flagCmdB64, b64(p.Command))
	} else {
		words = append(words, "-c", shQuote(p.Command))
	}
	return strings.Join(words, " ")
}

// splitPOSIX tokenizes exactly the subset of POSIX shell syntax that
// posixWrapper emits: words of single-quoted segments, backslash escapes and
// bare characters. Anything else (expansions, operators, double quotes) is
// rejected so ParseWrapper never misreads an arbitrary command.
func splitPOSIX(line string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == ' ':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
			i++
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, false
			}
			cur.WriteString(line[i+1 : i+1+end])
			inWord = true
			i += end + 2
		case c == '\\':
			if i+1 >= len(line) || line[i+1] != '\'' {
				return nil, false
			}
			cur.WriteByte('\'')
			inWord = true
			i += 2
		default:
			r, size := utf8.DecodeRuneInString(line[i:])
			if r == utf8.RuneError || !shBare(string(r)) && r != '=' {
				return nil, false
			}
			cur.WriteString(line[i : i+size])
			inWord = true
			i += size
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, true
}

// --- Windows -------------------------------------------------------------

// psQuoteChars are the characters PowerShell treats as single quotes.
const psQuoteChars = "'‘’‚‛"

func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		if strings.ContainsRune(psQuoteChars, r) {
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	b.WriteByte('\'')
	return b.String()
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return true
		}
	}
	return !utf8.ValidString(s)
}

// psSafe reports whether s survives PowerShell single quoting and native
// argument passing (Windows PowerShell 5.1 wraps arguments containing spaces
// in double quotes without escaping, so embedded double quotes and a trailing
// backslash after whitespace would be mangled).
func psSafe(s string) bool {
	if hasControl(s) || strings.ContainsAny(s, "\"‘’‚‛") {
		return false
	}
	if strings.ContainsAny(s, " \t") && strings.HasSuffix(s, `\`) {
		return false
	}
	return true
}

func winBare(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && strings.ContainsRune("_.:+/\\-", r):
		default:
			return false
		}
	}
	return true
}

// cmdSafe reports whether s survives cmd.exe double quoting: no quotes,
// no %VAR% or !VAR! expansion, no control characters and no trailing
// backslash that would escape the closing quote.
func cmdSafe(s string) bool {
	return !hasControl(s) && !strings.ContainsAny(s, `"%!`) && !strings.HasSuffix(s, `\`)
}

func windowsWrapper(p WrapParams) string {
	shell := canonicalWindowsShell(p.WindowsShell)
	var words []string
	if shell == "cmd" {
		words = []string{`"` + p.Exe + `"`, "sbx"}
	} else {
		words = []string{"&", psQuote(p.Exe), "sbx"}
	}
	for _, f := range wrapFields(p) {
		if f.value == "" {
			continue
		}
		switch {
		case winBare(f.value) && !f.path:
			words = append(words, "--"+f.flag, f.value)
		case shell == "cmd" && cmdSafe(f.value):
			words = append(words, "--"+f.flag, `"`+f.value+`"`)
		case shell != "cmd" && psSafe(f.value):
			words = append(words, "--"+f.flag, psQuote(f.value))
		default:
			words = append(words, "--"+f.flag+"-b64", b64(f.value))
		}
	}
	cmdTok := b64(p.Command)
	if cmdTok == "" {
		// An empty command still needs an explicit (empty) argument.
		cmdTok = "''"
		if shell == "cmd" {
			cmdTok = `""`
		}
	}
	words = append(words, "--"+flagShell, shell, "--"+flagCmdB64, cmdTok)
	return strings.Join(words, " ")
}

func splitPowerShell(line string) ([]string, bool) {
	var words []string
	for i := 0; i < len(line); {
		switch {
		case line[i] == ' ':
			i++
		default:
			r, size := utf8.DecodeRuneInString(line[i:])
			if strings.ContainsRune(psQuoteChars, r) {
				var b strings.Builder
				j := i + size
				closed := false
				for j < len(line) {
					q, qs := utf8.DecodeRuneInString(line[j:])
					if strings.ContainsRune(psQuoteChars, q) {
						if n, ns := utf8.DecodeRuneInString(line[j+qs:]); j+qs < len(line) && n == q {
							b.WriteRune(q)
							j += qs + ns
							continue
						}
						j += qs
						closed = true
						break
					}
					b.WriteRune(q)
					j += qs
				}
				if !closed || (j < len(line) && line[j] != ' ') {
					return nil, false
				}
				words = append(words, b.String())
				i = j
				continue
			}
			end := strings.IndexByte(line[i:], ' ')
			if end < 0 {
				end = len(line) - i
			}
			tok := line[i : i+end]
			if tok != "&" && !winBare(tok) && !strings.HasPrefix(tok, "--") && !b64Token(tok) {
				return nil, false
			}
			words = append(words, tok)
			i += end
		}
	}
	return words, true
}

func splitCmd(line string) ([]string, bool) {
	var words []string
	for i := 0; i < len(line); {
		switch {
		case line[i] == ' ':
			i++
		case line[i] == '"':
			end := strings.IndexByte(line[i+1:], '"')
			if end < 0 {
				return nil, false
			}
			next := i + 1 + end + 1
			if next < len(line) && line[next] != ' ' {
				return nil, false
			}
			words = append(words, line[i+1:i+1+end])
			i = next
		default:
			end := strings.IndexByte(line[i:], ' ')
			if end < 0 {
				end = len(line) - i
			}
			tok := line[i : i+end]
			if !winBare(tok) && !strings.HasPrefix(tok, "--") && !b64Token(tok) {
				return nil, false
			}
			words = append(words, tok)
			i += end
		}
	}
	return words, true
}

func b64Token(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=') {
			return false
		}
	}
	return true
}

// --- parsing ---------------------------------------------------------------

// ParseWrapper is the inverse (used by tests and PostToolUse to recover the
// original). It accepts only lines WrapperCommandLine produces: the parsed
// parameters must render back to exactly the same line.
func ParseWrapper(line string) (WrapParams, bool) {
	var (
		words []string
		ok    bool
		goos  string
	)
	switch {
	case strings.HasPrefix(line, "& "):
		words, ok = splitPowerShell(line)
		if ok && (len(words) == 0 || words[0] != "&") {
			ok = false
		}
		if ok {
			words = words[1:]
		}
		goos = "windows"
	case strings.HasPrefix(line, `"`):
		words, ok = splitCmd(line)
		goos = "windows"
	default:
		words, ok = splitPOSIX(line)
		goos = hostPosixGOOS()
	}
	if !ok || len(words) < 2 || words[0] == "" || words[1] != "sbx" {
		return WrapParams{}, false
	}
	o, err := parseSbxArgs(words[2:])
	if err != nil {
		return WrapParams{}, false
	}
	p := WrapParams{
		Exe:            words[0],
		Profile:        o.Profile,
		Workspace:      o.Workspace,
		Worktree:       o.Worktree,
		Cwd:            o.Cwd,
		ConversationID: o.ConversationID,
		CommandHash:    o.CommandHash,
		Command:        o.Command,
		GOOS:           goos,
	}
	if goos == "windows" {
		if o.Shell == "" {
			return WrapParams{}, false
		}
		p.WindowsShell = o.Shell
	} else if o.Shell != "" {
		return WrapParams{}, false
	}
	if WrapperCommandLine(p) != line {
		return WrapParams{}, false
	}
	return p, true
}

// sbxOptions are the parsed `agy-x sbx` flags.
type sbxOptions struct {
	Profile, Workspace, Worktree, Cwd string
	ConversationID, CommandHash       string
	Shell                             string
	Command                           string
}

var errNoCommand = errors.New("missing -c <command> or --cmd-b64 <base64>")

// parseSbxArgs parses `sbx` flags. Every value flag appears at most once and
// the command (-c or --cmd-b64) must be the final argument pair.
func parseSbxArgs(args []string) (sbxOptions, error) {
	var o sbxOptions
	seen := map[string]bool{}
	haveCmd := false
	for i := 0; i < len(args); i++ {
		if haveCmd {
			return o, fmt.Errorf("unexpected argument %q after the command", args[i])
		}
		a := args[i]
		name, val, inline := a, "", false
		if strings.HasPrefix(a, "--") {
			if eq := strings.IndexByte(a, '='); eq > 0 {
				name, val, inline = a[:eq], a[eq+1:], true
			}
		}
		var field string
		decode := false
		switch {
		case name == "-c":
			field = "cmd"
		case name == "--"+flagCmdB64:
			field, decode = "cmd", true
		case strings.HasPrefix(name, "--") && valueFlags[strings.TrimSuffix(strings.TrimPrefix(name, "--"), "-b64")]:
			field = strings.TrimPrefix(name, "--")
			if strings.HasSuffix(field, "-b64") {
				field, decode = strings.TrimSuffix(field, "-b64"), true
			}
		default:
			return o, fmt.Errorf("unknown flag %q", a)
		}
		if !inline {
			if i+1 >= len(args) {
				return o, fmt.Errorf("flag %s needs a value", name)
			}
			i++
			val = args[i]
		}
		if seen[field] {
			return o, fmt.Errorf("flag %s given more than once", name)
		}
		seen[field] = true
		if decode {
			b, err := base64.StdEncoding.DecodeString(val)
			if err != nil {
				return o, fmt.Errorf("flag %s: invalid base64: %v", name, err)
			}
			val = string(b)
		}
		switch field {
		case "cmd":
			o.Command, haveCmd = val, true
		case flagProfile:
			o.Profile = val
		case flagWS:
			o.Workspace = val
		case flagWT:
			o.Worktree = val
		case flagCwd:
			o.Cwd = val
		case flagConv:
			o.ConversationID = val
		case flagHash:
			o.CommandHash = val
		case flagShell:
			o.Shell = val
		}
	}
	if !haveCmd {
		return o, errNoCommand
	}
	return o, nil
}
