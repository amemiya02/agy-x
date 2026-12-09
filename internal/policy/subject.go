package policy

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/fileuri"
)

// Subject is what a tool call touches, extracted from its args.
type Subject struct {
	Tool       string
	Class      Class
	Command    string   // raw command line for command tools
	Paths      []string // absolute, cleaned (relative args resolved against Cwd)
	WritePaths []string // subset of Paths that are created/modified/deleted/moved
	Bypass     bool     // BypassSandbox (or equivalent) requested by the agent
	Cwd        string
}

const maxSubjectPaths = 512

// normKey lowercases an argument key and removes '_' and '-'.
func normKey(k string) string {
	k = strings.ToLower(k)
	if strings.ContainsAny(k, "_-") {
		k = strings.NewReplacer("_", "", "-", "").Replace(k)
	}
	return k
}

var pathKeys = set("path", "absolutepath", "targetfile", "file", "filepath", "directory", "directorypath",
	"searchpath", "searchdirectory", "source", "destination", "from", "to", "paths", "files", "targetfiles",
	"absolutepaths", "filepaths", "directories", "sources", "targetpath", "targetdirectory", "dir", "uri", "fileuri")

var readOnlyKeysForCopy = set("source", "from", "sources")

var commandKeys = [...]string{"commandline", "command", "cmd"}

var bypassKeys = set("bypasssandbox", "dangerouslydisablesandbox", "disablesandbox", "unsandboxed", "nosandbox", "runoutsidesandbox")

// ExtractSubject reads known arg keys case-insensitively: CommandLine,
// Command, Cmd; Path, AbsolutePath, TargetFile, File, FilePath, Directory,
// DirectoryPath, SearchPath, SearchDirectory, Source, Destination, From, To,
// Cwd; Edits[].Path. Unknown args are ignored.
func ExtractSubject(tool string, args map[string]any, cwd string) Subject {
	s, _, _ := extractSubject(defaultAnalyzer(), tool, args, cwd)
	return s
}

// extractSubject also returns the analysis of command lines and, for every
// cleaned path, its raw (uncleaned) absolute spelling: ".." after a symlink
// must be resolved by the file system, not lexically.
func extractSubject(an *analyzer, tool string, args map[string]any, cwd string) (Subject, *analysis, map[string]string) {
	s := Subject{Tool: tool, Class: ClassifyTool(tool)}
	n := normToolName(tool)
	rawKeys := make([]string, 0, len(args))
	for k := range args {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)
	norm := make(map[string]any, len(args))
	var keys []string
	for _, k := range rawKeys {
		nk := normKey(k)
		if _, dup := norm[nk]; dup {
			continue
		}
		norm[nk] = args[k]
		keys = append(keys, nk)
	}
	base := cleanAbs("", cwd, an.home)
	if v, ok := norm["cwd"]; ok {
		if c := firstString(v); c != "" {
			base = cleanAbs(base, uriPath(c), an.home)
		}
	} else if v, ok := norm["workingdirectory"]; ok {
		if c := firstString(v); c != "" {
			base = cleanAbs(base, uriPath(c), an.home)
		}
	}
	s.Cwd = base
	for _, k := range keys {
		if v := norm[k]; bypassKeys[k] && truthy(v) {
			s.Bypass = true
		}
	}
	raws := map[string]string{}
	addPath := func(p string, write bool) {
		if len(s.Paths) >= maxSubjectPaths {
			return
		}
		p = uriPath(p)
		a := cleanAbs(base, p, an.home)
		if a == "" {
			return
		}
		if _, ok := raws[a]; !ok {
			raws[a] = rawAbs(base, p, an.home)
		}
		if !containsStr(s.Paths, a) {
			s.Paths = append(s.Paths, a)
		}
		if write && !containsStr(s.WritePaths, a) {
			s.WritePaths = append(s.WritePaths, a)
		}
	}
	if s.Class == ClassCommand {
		var line string
		for _, k := range commandKeys {
			if v, ok := norm[k]; ok {
				line = commandString(v)
				if line != "" {
					break
				}
			}
		}
		if line == "" && isInputTool(n) {
			for _, k := range [...]string{"input", "text", "data", "chars", "keys"} {
				if v, ok := norm[k]; ok {
					if line = commandString(v); line != "" {
						break
					}
				}
			}
		}
		s.Command = line
		a := an.analyze(line)
		cwds := commandCwds(base, a, an.home)
		for _, c := range a.cmds {
			if c.restrictOnly {
				continue
			}
			for _, op := range c.operands {
				for _, p := range operandPaths(op, cwds, an.home) {
					addPath(p, false)
				}
			}
		}
		for _, in := range a.inputs {
			for _, p := range operandPaths(in, cwds, an.home) {
				addPath(p, false)
			}
		}
		for _, o := range a.outs {
			if o.f.dyn() || isDeviceTarget(o.f.s) {
				continue
			}
			addPath(o.f.s, true)
		}
		for _, k := range keys {
			if pathKeys[k] {
				for _, p := range stringsOf(norm[k]) {
					addPath(p, false)
				}
			}
		}
		finishSubject(&s)
		return s, a, raws
	}
	write := s.Class == ClassWrite
	copyTool := isCopyTool(n)
	for _, k := range keys {
		if !pathKeys[k] {
			continue
		}
		w := write && !(copyTool && readOnlyKeysForCopy[k])
		for _, p := range stringsOf(norm[k]) {
			addPath(p, w)
		}
	}
	for _, k := range [...]string{"edits", "changes", "files", "replacementchunks", "operations"} {
		v, ok := norm[k]
		if !ok {
			continue
		}
		list, ok := v.([]any)
		if !ok {
			continue
		}
		for _, it := range list {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			for ek, ev := range m {
				if pathKeys[normKey(ek)] {
					for _, p := range stringsOf(ev) {
						addPath(p, write)
					}
				}
			}
		}
	}
	finishSubject(&s)
	return s, nil, raws
}

func finishSubject(s *Subject) {
	sort.Strings(s.Paths)
	sort.Strings(s.WritePaths)
}

// rawAbs joins a path to its base without lexical cleaning.
func rawAbs(base, p, home string) string {
	if p == "" {
		return ""
	}
	if home != "" && (p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)) {
		p = home + p[1:]
	}
	if runtime.GOOS == "windows" {
		p = filepath.FromSlash(p)
	}
	if filepath.IsAbs(p) {
		return p
	}
	if base == "" {
		return ""
	}
	if driveRooted(p) {
		return filepath.VolumeName(base) + p
	}
	return strings.TrimRight(base, `/\`) + string(filepath.Separator) + p
}

// commandCwds returns the working directories a command line may operate
// in: the initial one plus every cd/pushd target.
func commandCwds(base string, a *analysis, home string) []string {
	cwds := []string{base}
	cur := base
	for _, t := range a.cdTargets {
		if len(cwds) >= 8 {
			break
		}
		v := t.s
		if t.dyn {
			continue
		}
		d := cleanAbs(cur, v, home)
		if d == "" || containsStr(cwds, d) {
			continue
		}
		cwds = append(cwds, d)
		cur = d
	}
	return cwds
}

// operandPaths resolves a command operand to absolute paths against every
// candidate working directory, expanding globs with dotglob off.
func operandPaths(op operand, cwds []string, home string) []string {
	var out []string
	vals := []string{op.s}
	if op.worst != "" && op.worst != op.s {
		vals = append(vals, op.worst)
	}
	for _, v := range vals {
		if v == "" || v == "-" || strings.Contains(v, "://") && !strings.HasPrefix(strings.ToLower(v), "file://") {
			continue
		}
		v = uriPath(v)
		for _, c := range cwds {
			a := rawAbs(c, v, home)
			if a == "" {
				continue
			}
			if op.glob {
				out = append(out, expandGlobOperand(a)...)
				continue
			}
			out = append(out, a)
			if filepath.IsAbs(v) || strings.HasPrefix(v, "~") {
				break // independent of the working directory
			}
		}
	}
	return out
}

// uriPath reads a file:// URI as the tools do (fileuri.Path): on Windows a
// drive spelled as the host is that drive and another host is a UNC path.
// Elsewhere a URI that names another host, or a drive, is read by its path
// alone, absolute, which keeps it out of the workspace.
func uriPath(p string) string {
	if len(p) <= 7 || !strings.EqualFold(p[:7], "file://") {
		return p
	}
	if lp, ok := fileuri.Path(p); ok && (runtime.GOOS == "windows" || strings.HasPrefix(lp, "/")) {
		return filepath.FromSlash(lp)
	}
	if u, err := url.Parse(p); err == nil && u.Path != "" {
		return filepath.FromSlash(u.Path)
	}
	return p
}

func firstString(v any) string {
	for _, s := range stringsOf(v) {
		if s != "" {
			return s
		}
	}
	return ""
}

func stringsOf(v any) []string {
	switch x := v.(type) {
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	case []string:
		return x
	case []any:
		var out []string
		for _, e := range x {
			switch y := e.(type) {
			case string:
				out = append(out, y)
			case map[string]any:
				for k, vv := range y {
					if pathKeys[normKey(k)] {
						out = append(out, stringsOf(vv)...)
					}
				}
			}
		}
		return out
	case map[string]any:
		var out []string
		for k, vv := range x {
			if pathKeys[normKey(k)] {
				out = append(out, stringsOf(vv)...)
			}
		}
		return out
	}
	return nil
}

func commandString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []string:
		return quoteArgv(x)
	case []any:
		var parts []string
		for _, e := range x {
			parts = append(parts, fmt.Sprint(e))
		}
		return quoteArgv(parts)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func quoteArgv(a []string) string {
	parts := make([]string, len(a))
	for i, s := range a {
		parts[i] = shQuote(s)
	}
	return strings.Join(parts, " ")
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "on":
			return true
		}
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	}
	return false
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// osHome returns the user's home directory or "".
func osHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(h)
}
