package memory

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// Stable project commands: successful build/test/lint/format/typecheck
// invocations. One success in a batch is weak evidence (the candidate stays
// pending until a later turn or conversation corroborates it); repeated
// successes are promoted directly.

var (
	wsRunRE    = lazyre.New(`\s+`)
	cdPrefixRE = lazyre.New(`^cd\s+("[^"]+"|'[^']+'|[^\s;&|]+)\s*(?:&&|;)\s*`)
	envAssignR = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=\S*$`)
	outFilters = map[string]bool{"tail": true, "head": true, "cat": true, "less": true, "more": true, "tee": true, "grep": true, "rg": true, "sort": true, "uniq": true, "wc": true, "cut": true, "awk": true, "sed": true, "column": true, "xcpretty": true, "jq": true}
)

// normalizeCommand canonicalises a command line for matching and display:
// whitespace collapsed, a trailing "2>&1" and pure output-shaping pipeline
// stages (| tail, | head, | grep …) removed.
func normalizeCommand(cmd string) string {
	cmd = strings.TrimSpace(wsRunRE.ReplaceAllString(cmd, " "))
	if cmd == "" {
		return ""
	}
	segs := splitTopLevelPipes(cmd)
	if len(segs) > 1 {
		filtersOnly := true
		for _, s := range segs[1:] {
			f := strings.Fields(s)
			if len(f) == 0 || !outFilters[path.Base(f[0])] {
				filtersOnly = false
				break
			}
		}
		if filtersOnly {
			cmd = strings.TrimSpace(segs[0])
		}
	}
	for {
		trimmed := strings.TrimSpace(strings.TrimSuffix(cmd, "2>&1"))
		if trimmed == cmd {
			break
		}
		cmd = trimmed
	}
	return cmd
}

// splitTopLevelPipes splits on '|' outside quotes ('||' is not a pipe).
func splitTopLevelPipes(s string) []string {
	var out []string
	var q byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			} else if c == '\\' && q == '"' {
				i++
			}
		case c == '\'' || c == '"':
			q = c
		case c == '\\':
			i++
		case c == '|':
			if i+1 < len(s) && s[i+1] == '|' {
				i++
				continue
			}
			if i > 0 && s[i-1] == '|' {
				continue
			}
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// splitCd peels a leading "cd DIR &&" and returns DIR and the rest.
func splitCd(cmd string) (dir, rest string) {
	m := cdPrefixRE.FindStringSubmatchIndex(cmd)
	if m == nil {
		return "", cmd
	}
	dir = strings.Trim(cmd[m[2]:m[3]], `"'`)
	return dir, strings.TrimSpace(cmd[m[1]:])
}

// stableCommand rejects command lines that are not a single reproducible
// invocation (lists, substitutions, redirections, background jobs, absolute
// or temporary paths).
func stableCommand(cmd string) bool {
	if cmd == "" || len(cmd) > 200 {
		return false
	}
	for _, bad := range []string{"&&", "||", ";", "`", "$(", "<(", ">", "<", "|", " &", "\n", "/tmp/", "/var/folders/", "$TMPDIR"} {
		if strings.Contains(cmd, bad) {
			return false
		}
	}
	for _, f := range strings.Fields(cmd) {
		if strings.HasPrefix(f, "/") || strings.HasPrefix(f, "~") || isWindowsAbs(f) {
			return false
		}
	}
	return true
}

var categoryWords = []struct{ word, cat string }{
	{"typecheck", "typecheck"}, {"type-check", "typecheck"}, {"tsc", "typecheck"}, {"types", "typecheck"},
	{"test", "test"}, {"spec", "test"}, {"e2e", "test"},
	{"lint", "lint"}, {"vet", "lint"}, {"clippy", "lint"},
	{"fmt", "format"}, {"format", "format"}, {"prettier", "format"},
	{"check", "check"}, {"verify", "check"}, {"ci", "check"}, {"validate", "check"},
	{"build", "build"}, {"compile", "build"}, {"all", "build"}, {"dist", "build"}, {"bundle", "build"},
}

func categoryOfWord(w string) string {
	w = strings.ToLower(w)
	for _, c := range categoryWords {
		if w == c.word || strings.HasPrefix(w, c.word+":") || strings.HasPrefix(w, c.word+"-") || strings.HasSuffix(w, ":"+c.word) || strings.HasSuffix(w, "-"+c.word) {
			return c.cat
		}
	}
	return ""
}

var directTools = map[string]string{
	"gofmt": "format", "goimports": "format", "staticcheck": "lint", "govulncheck": "check", "golint": "lint",
	"tsc": "typecheck", "vue-tsc": "typecheck", "eslint": "lint", "biome": "lint", "oxlint": "lint", "stylelint": "lint",
	"prettier": "format", "vitest": "test", "jest": "test", "mocha": "test", "ava": "test", "playwright": "test", "cypress": "test",
	"pytest": "test", "tox": "test", "nox": "test", "mypy": "typecheck", "pyright": "typecheck", "ruff": "lint", "black": "format",
	"flake8": "lint", "pylint": "lint", "isort": "format", "rspec": "test", "phpunit": "test", "pest": "test", "phpstan": "lint",
	"ctest": "test", "ninja": "build", "shellcheck": "lint", "hadolint": "lint", "tflint": "lint", "swiftlint": "lint",
	"ktlint": "lint", "detekt": "lint", "rubocop": "lint", "credo": "lint", "markdownlint": "lint", "actionlint": "lint",
}

// subcommandTools map a program to its build/test subcommands.
var subcommandTools = map[string]map[string]string{
	"go":     {"build": "build", "install": "build", "test": "test", "vet": "lint", "fmt": "format"},
	"cargo":  {"build": "build", "b": "build", "test": "test", "t": "test", "nextest": "test", "clippy": "lint", "check": "typecheck", "c": "typecheck", "fmt": "format"},
	"dotnet": {"build": "build", "test": "test", "format": "format"},
	"bazel":  {"build": "build", "test": "test"}, "bazelisk": {"build": "build", "test": "test"},
	"swift":   {"build": "build", "test": "test"},
	"deno":    {"test": "test", "lint": "lint", "fmt": "format", "check": "typecheck"},
	"mix":     {"test": "test", "compile": "build", "format": "format", "credo": "lint"},
	"zig":     {"build": "build", "test": "test"},
	"flutter": {"test": "test", "analyze": "lint", "build": "build"}, "dart": {"test": "test", "analyze": "lint", "format": "format"},
	"mvn":           {"test": "test", "verify": "check", "install": "build", "package": "build", "compile": "build"},
	"mvnw":          {"test": "test", "verify": "check", "install": "build", "package": "build", "compile": "build"},
	"gradle":        {"test": "test", "build": "build", "assemble": "build", "check": "check", "lint": "lint"},
	"gradlew":       {"test": "test", "build": "build", "assemble": "build", "check": "check", "lint": "lint"},
	"meson":         {"test": "test", "compile": "build"},
	"composer":      {"test": "test", "lint": "lint"},
	"rake":          {"test": "test", "spec": "test"},
	"golangci-lint": {"run": "lint"},
	"terraform":     {"validate": "check", "fmt": "format"},
	"turbo":         {"build": "build", "test": "test", "lint": "lint", "typecheck": "typecheck"},
	"nx":            {"build": "build", "test": "test", "lint": "lint"},
	"next":          {"build": "build", "lint": "lint"},
	"vite":          {"build": "build"},
}

var pkgManagers = map[string]bool{"npm": true, "pnpm": true, "yarn": true, "bun": true}
var runners = map[string]bool{"npx": true, "bunx": true, "pnpx": true}
var pyRunners = map[string]bool{"uv": true, "poetry": true, "pipenv": true, "hatch": true, "pdm": true, "rye": true}
var makeTools = map[string]bool{"make": true, "gmake": true, "just": true, "task": true, "mage": true}

// classifyCommand returns the command's category (build, test, lint,
// format, typecheck, check) or ok=false for anything else.
func classifyCommand(cmd string) (string, bool) {
	f := strings.Fields(cmd)
	for len(f) > 0 && envAssignR.MatchString(f[0]) {
		f = f[1:]
	}
	for len(f) > 1 && (f[0] == "time" || f[0] == "nice" || f[0] == "env") {
		f = f[1:]
		for len(f) > 0 && envAssignR.MatchString(f[0]) {
			f = f[1:]
		}
	}
	if len(f) == 0 {
		return "", false
	}
	return classifyArgv(f, 0)
}

func progName(s string) string {
	b := strings.ToLower(path.Base(strings.ReplaceAll(s, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".sh"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}

// firstArg returns the first non-flag argument after skipping flags (flags
// that take a value, like --filter x, are skipped with their value).
func firstArg(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return a, args[i+1:]
		}
		if !strings.Contains(a, "=") && (a == "--filter" || a == "-F" || a == "-C" || a == "--prefix" || a == "-w" || a == "--workspace" || a == "--cwd" || a == "--dir" || a == "-p" || a == "--package" || a == "-f" || a == "--project") {
			i++
		}
	}
	return "", nil
}

func classifyArgv(f []string, depth int) (string, bool) {
	if len(f) == 0 || depth > 3 {
		return "", false
	}
	prog := progName(f[0])
	args := f[1:]
	if cat, ok := directTools[prog]; ok {
		return cat, true
	}
	switch {
	case prog == "python" || prog == "python3" || prog == "py":
		for i, a := range args {
			if a == "-m" && i+1 < len(args) {
				mod := args[i+1]
				if mod == "unittest" {
					return "test", true
				}
				if cat, ok := directTools[mod]; ok {
					return cat, true
				}
				if mod == "build" || mod == "compileall" {
					return "build", true
				}
				return "", false
			}
		}
		return "", false
	case pyRunners[prog]:
		if sub, rest := firstArg(args); sub == "run" {
			return classifyArgv(rest, depth+1)
		}
		return "", false
	case prog == "bundle":
		if sub, rest := firstArg(args); sub == "exec" {
			return classifyArgv(rest, depth+1)
		}
		return "", false
	case runners[prog]:
		sub, rest := firstArg(args)
		if sub == "" {
			return "", false
		}
		return classifyArgv(append([]string{sub}, rest...), depth+1)
	case pkgManagers[prog]:
		sub, rest := firstArg(args)
		switch sub {
		case "":
			return "", false
		case "test", "t", "tst":
			return "test", true
		case "run", "run-script":
			script, _ := firstArg(rest)
			if cat := categoryOfWord(script); cat != "" {
				return cat, true
			}
			return "", false
		case "exec", "dlx", "x":
			s2, r2 := firstArg(rest)
			if s2 == "" {
				return "", false
			}
			return classifyArgv(append([]string{s2}, r2...), depth+1)
		case "install", "i", "add", "remove", "rm", "uninstall", "update", "upgrade", "ci", "init", "create", "publish", "link", "dev", "start", "serve", "preview":
			return "", false
		}
		if cat := categoryOfWord(sub); cat != "" {
			return cat, true
		}
		return "", false
	case makeTools[prog]:
		target, _ := firstArg(args)
		if target == "" {
			return "build", true
		}
		if strings.Contains(target, "=") {
			return "", false
		}
		if cat := categoryOfWord(target); cat != "" {
			return cat, true
		}
		return "", false
	case prog == "cmake":
		for _, a := range args {
			if a == "--build" {
				return "build", true
			}
		}
		return "", false
	case prog == "xcodebuild":
		for _, a := range args {
			switch a {
			case "test", "test-without-building":
				return "test", true
			case "build", "build-for-testing":
				return "build", true
			}
		}
		return "", false
	}
	if subs, ok := subcommandTools[prog]; ok {
		sub, _ := firstArg(args)
		if cat, ok := subs[sub]; ok {
			return cat, true
		}
	}
	return "", false
}

type cmdStat struct {
	display, scope, category string
	successes, failures      int
	steps                    []int
	first                    int
}

var categoryLabel = map[string]string{
	"build": "Build", "test": "Test", "lint": "Lint", "format": "Format", "typecheck": "Type-check", "check": "Check",
}

func extractCommands(ws string, acts []action) []Candidate {
	stats := make(map[string]*cmdStat)
	for i := range acts {
		a := &acts[i]
		if !isCommandTool(a.name) {
			continue
		}
		o, _ := a.result()
		if o == outUnknown {
			continue
		}
		norm := normalizeCommand(argString(a.args, "commandline", "command", "cmd", "script"))
		dir, rest := splitCd(norm)
		if !stableCommand(rest) {
			continue
		}
		cat, ok := classifyCommand(rest)
		if !ok {
			continue
		}
		scope := ""
		if dir == "" {
			dir = argString(a.args, "cwd", "directory", "workingdirectory")
		}
		if dir != "" {
			r, ok := relPath(ws, dir)
			if !ok {
				continue // ran outside the workspace
			}
			scope = r
		}
		key := scope + "\x00" + rest
		st := stats[key]
		if st == nil {
			st = &cmdStat{display: rest, scope: scope, category: cat, first: a.callStep}
			stats[key] = st
		}
		if o == outSuccess {
			st.successes++
			st.steps = append(st.steps, a.steps()...)
		} else {
			st.failures++
		}
	}
	keys := make([]string, 0, len(stats))
	for k := range stats {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return stats[keys[i]].first < stats[keys[j]].first || (stats[keys[i]].first == stats[keys[j]].first && keys[i] < keys[j])
	})
	var out []Candidate
	for _, k := range keys {
		st := stats[k]
		if st.successes == 0 {
			continue
		}
		conf := 0.3
		if st.successes >= 2 {
			conf = 0.6
		}
		content := fmt.Sprintf("%s command: `%s`", categoryLabel[st.category], st.display)
		if st.scope != "" {
			content += fmt.Sprintf(" (run in %s)", st.scope)
		}
		out = append(out, Candidate{
			Kind:       string(KindCommand),
			Content:    content + ".",
			ScopePath:  st.scope,
			Confidence: conf,
			Evidence:   Evidence{Steps: st.steps, Commands: []string{st.display}, Source: SourceCommand},
		})
	}
	return out
}
