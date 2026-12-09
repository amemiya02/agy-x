package policy

import (
	"encoding/base64"
	"net/url"
	"path"
	"strings"
	"unicode/utf16"

	"mvdan.cc/sh/v3/syntax"
)

var shellProgs = set("sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "csh", "tcsh", "yash", "posh", "rbash", "oksh", "loksh", "pdksh", "elvish", "nu", "xonsh")

var downloaderProgs = set("curl", "wget", "fetch", "aria2c", "http", "https", "xh", "httpie", "lwp-download", "lwp-request",
	"invoke-webrequest", "iwr", "invoke-restmethod", "irm", "certutil", "bitsadmin", "start-bitstransfer", "nc", "ncat",
	"socat", "tftp", "ftp", "scp", "sftp", "rsync", "gsutil", "s3cmd", "rclone")

// runnerProgs run another program given in their arguments (package
// runners, container/remote execution, environment injectors). Their
// arguments are additionally matched as commands by restrictive rules.
var runnerProgs = set("npx", "pnpx", "bunx", "uvx", "pipx", "yarn", "pnpm", "npm", "bun", "deno", "uv", "poetry", "pipenv",
	"pdm", "hatch", "rye", "conda", "mamba", "micromamba", "pixi", "bundle", "mise", "rtx", "asdf", "direnv", "dotenv",
	"dotenvx", "op", "doppler", "aws-vault", "infisical", "chamber", "env-cmd", "cross-env", "nix", "nix-shell", "devbox",
	"docker", "podman", "nerdctl", "docker-compose", "kubectl", "oc", "heroku", "fly", "flyctl", "gcloud", "vagrant",
	"multipass", "lima", "limactl", "toolbox", "distrobox", "devcontainer", "systemd-run", "tmux", "screen", "strace",
	"ltrace", "valgrind", "gdb", "lldb", "sg", "concurrently", "nodemon", "start-process", "saps", "start", "torsocks",
	"proxychains", "proxychains4", "tsocks", "firejail", "bwrap", "sandbox-exec", "nsenter", "unshare", "ip", "chronic",
	"entr", "hyperfine", "invoke-command", "icm", "launchctl", "ssh", "mosh", "kubectl-exec", "dbus-run-session",
	"xvfb-run", "catchsegv", "faketime", "fakeroot", "eatmydata", "uvicorn", "grc", "rlwrap", "with-contenv", "s6-setuidgid")

type wrapSpec struct {
	shortVal   string
	longVal    map[string]bool
	positional int
	privileged bool
	unsafe     string
}

var simpleWrappers = map[string]wrapSpec{
	"nohup":      {},
	"builtin":    {},
	"exec":       {shortVal: "a"},
	"nice":       {shortVal: "n", longVal: set("--adjustment")},
	"ionice":     {shortVal: "cnpPu", longVal: set("--class", "--classdata", "--pid", "--pgid", "--uid")},
	"timeout":    {shortVal: "sk", longVal: set("--signal", "--kill-after"), positional: 1},
	"gtimeout":   {shortVal: "sk", longVal: set("--signal", "--kill-after"), positional: 1},
	"stdbuf":     {shortVal: "ioe", longVal: set("--input", "--output", "--error")},
	"gstdbuf":    {shortVal: "ioe", longVal: set("--input", "--output", "--error")},
	"unbuffer":   {},
	"setsid":     {},
	"caffeinate": {shortVal: "tw"},
	"chrt":       {shortVal: "TPD", positional: 1},
	"taskset":    {positional: 1},
	"chroot":     {longVal: set("--userspec", "--groups"), positional: 1, privileged: true},
	"time":       {shortVal: "fo", longVal: set("--format", "--output")},
	"gtime":      {shortVal: "fo", longVal: set("--format", "--output")},
	"busybox":    {},
	"toybox":     {},
	"arch":       {shortVal: "d", longVal: set("-arch")},
	"pkexec":     {longVal: set("--user"), privileged: true},
	"doas":       {shortVal: "uCa", privileged: true},
	"run0":       {shortVal: "uDg", longVal: set("--user", "--group", "--unit", "--description", "--property", "--chdir", "--setenv", "--nice", "--slice", "--machine", "--background"), privileged: true},
	"sudoedit":   {shortVal: "ugpCDrthTUR", privileged: true},
}

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[it] = true
	}
	return m
}

// skipOptions returns the index of the first operand at or after i.
func skipOptions(args []string, i int, shortVal string, longVal map[string]bool) int {
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return i + 1
		}
		if !isFlagWord(a) {
			return i
		}
		if strings.HasPrefix(a, "--") {
			if !strings.Contains(a, "=") && longVal[a] {
				i += 2
			} else {
				i++
			}
			continue
		}
		if longVal[a] { // single-dash long options (-arch)
			i += 2
			continue
		}
		consumed := false
		for k := 1; k < len(a); k++ {
			if strings.IndexByte(shortVal, a[k]) >= 0 {
				consumed = k == len(a)-1
				break
			}
		}
		i++
		if consumed {
			i++
		}
	}
	return i
}

func clampIdx(i, n int) int {
	if i > n {
		return n
	}
	return i
}

// emit unwraps wrappers and records the resulting simple command(s).
func (w *walker) emit(fs []wfield, c ctx, env []envAssign) {
	if len(fs) == 0 || len(w.a.cmds) >= maxCommands {
		if len(w.a.cmds) >= maxCommands {
			w.a.unparseable = true
		}
		return
	}
	wr := append([]string(nil), c.wrappers...)
	privileged := false
	var unsafe []unsafeMark
	dynArgs := false
outer:
	for iter := 0; iter < 32 && len(fs) > 0; iter++ {
		if fs[0].dyn() || fs[0].hasGlob() {
			break
		}
		raw := fs[0].s
		if c.dialect == dialectPOSIX {
			if v, ok := w.aliases[raw]; ok && !inStack(w.callStack, "alias:"+raw) {
				w.expandAlias(raw, v, fs[1:], c.withWrapper(wr[len(c.wrappers):]...))
				return
			}
			if body, ok := w.funcs[raw]; ok {
				w.callFunc(raw, body, fs[1:], c)
				return
			}
		}
		prog := w.an.norm(raw)
		args := fieldStrings(fs)
		cw := c
		cw.wrappers = wr
		if spec, ok := simpleWrappers[prog]; ok {
			i := skipOptions(args, 1, spec.shortVal, spec.longVal)
			i = clampIdx(i+spec.positional, len(fs))
			if i >= len(fs) {
				break
			}
			if spec.privileged {
				privileged = true
			}
			wr = append(wr, prog)
			fs = fs[i:]
			continue
		}
		switch prog {
		case "sudo", "sudo-rs":
			privileged = true
			i, shellMode, editMode := sudoOptions(args)
			for i < len(fs) {
				if n, _, ok := splitAssign(fs[i].s); ok {
					env = append(env, envAssign{name: n, value: strings.SplitN(fs[i].s, "=", 2)[1], dyn: fs[i].dyn()})
					w.checkExecEnv(n, valueField(fs[i]), cw)
					i++
					continue
				}
				break
			}
			wr = append(wr, prog)
			if editMode {
				fs = append([]wfield{litf("sudoedit")}, fs[i:]...)
				goto final
			}
			if shellMode {
				if i < len(fs) {
					w.nestedCode(joinFields(fs[i:]), cw.withWrapper(prog).child(), dialectPOSIX)
					return
				}
				fs = []wfield{litf("sh")}
				goto final
			}
			if i >= len(fs) {
				fs = []wfield{litf(prog)}
				goto final
			}
			fs = fs[i:]
			continue
		case "env":
			i := 1
			for i < len(fs) {
				a := fs[i].s
				switch {
				case a == "--":
					i++
				case a == "-S" || a == "--split-string":
					if i+1 < len(fs) {
						split := w.splitWords(fs[i+1])
						fs = append(append(append([]wfield(nil), fs[:i]...), split...), fs[i+2:]...)
						continue
					}
					i++
				case strings.HasPrefix(a, "--split-string="), strings.HasPrefix(a, "-S") && len(a) > 2:
					v := strings.TrimPrefix(strings.TrimPrefix(a, "--split-string="), "-S")
					split := w.splitWords(qf(v))
					fs = append(append(append([]wfield(nil), fs[:i]...), split...), fs[i+1:]...)
					continue
				case a == "-u" || a == "-C" || a == "-P" || a == "--unset" || a == "--chdir":
					i += 2
					continue
				case isFlagWord(a):
					i++
					continue
				default:
					if n, v, ok := splitAssign(a); ok {
						env = append(env, envAssign{name: n, value: v, dyn: fs[i].dyn()})
						w.checkExecEnv(n, valueField(fs[i]), cw)
						i++
						continue
					}
				}
				break
			}
			if i >= len(fs) {
				break
			}
			wr = append(wr, "env")
			fs = fs[i:]
			continue
		case "command":
			i, lookup := 1, false
			for i < len(fs) && isFlagWord(fs[i].s) {
				if fs[i].s == "--" {
					i++
					break
				}
				if strings.ContainsAny(fs[i].s[1:], "vV") {
					lookup = true
				}
				i++
			}
			if lookup || i >= len(fs) {
				goto final
			}
			wr = append(wr, "command")
			fs = fs[i:]
			continue
		case "xargs":
			i := skipOptions(args, 1, "nLPsIEda", set("--max-args", "--max-lines", "--max-procs", "--max-chars", "--delimiter", "--arg-file", "--process-slot-var"))
			unsafe = append(unsafe, unsafeMark{token: "xargs", why: "xargs runs a command with arguments read from stdin"})
			w.a.xargs = true
			dynArgs = true
			wr = append(wr, "xargs")
			if i >= len(fs) {
				fs = []wfield{litf("echo")}
				goto final
			}
			fs = fs[i:]
			continue
		case "parallel", "sem":
			w.a.xargs = true
			i := skipOptions(args, 1, "jSaIdELnN", set("--jobs", "--sshlogin", "--arg-file", "--colsep", "--tmpdir", "--joblog", "--results", "--delay", "--timeout", "--retries", "--halt", "--delimiter"))
			end := i
			for end < len(fs) && !strings.HasPrefix(fs[end].s, ":::") {
				end++
			}
			if end > i {
				w.nestedCode(joinFields(fs[i:end]), cw.withWrapper(prog).child(), dialectPOSIX)
			}
			w.a.cmds = append(w.a.cmds, &cmdInfo{argv: args, fields: fs, rawProg: raw, wrappers: wr, pipeIn: c.pipeIn,
				restrictOnly: c.restrictOnly, dialect: c.dialect, dynamic: true,
				unsafe: []unsafeMark{{token: prog, why: prog + " runs commands built from its input"}}})
			return
		case "watch":
			execMode := false
			i := 1
			for i < len(fs) && isFlagWord(fs[i].s) {
				a := fs[i].s
				if a == "--" {
					i++
					break
				}
				if a == "-x" || a == "--exec" {
					execMode = true
				}
				if a == "-n" || a == "--interval" || a == "-q" || a == "--equexit" {
					i++
				}
				i++
			}
			if i >= len(fs) {
				goto final
			}
			if execMode {
				wr = append(wr, "watch")
				fs = fs[i:]
				continue
			}
			w.nestedCode(joinFields(fs[i:]), cw.withWrapper("watch").child(), dialectPOSIX)
			return
		case "flock":
			i := skipOptions(args, 1, "wE", set("--timeout", "--conflict-exit-code"))
			if i < len(fs) {
				i++ // lock file or descriptor
			}
			if i < len(fs) && (fs[i].s == "-c" || fs[i].s == "--command") {
				if i+1 < len(fs) {
					w.nestedCode(fs[i+1], cw.withWrapper("flock").child(), dialectPOSIX)
				}
				return
			}
			if i >= len(fs) {
				goto final
			}
			wr = append(wr, "flock")
			fs = fs[i:]
			continue
		case "script":
			for i := 1; i < len(fs); i++ {
				a := fs[i].s
				if (a == "-c" || a == "--command") && i+1 < len(fs) {
					w.nestedCode(fs[i+1], cw.withWrapper("script").child(), dialectPOSIX)
					return
				}
				if strings.HasPrefix(a, "--command=") {
					w.nestedCode(qf(strings.TrimPrefix(a, "--command=")), cw.withWrapper("script").child(), dialectPOSIX)
					return
				}
			}
			i := skipOptions(args, 1, "FtT", nil)
			if i < len(fs) {
				i++ // typescript file
			}
			if i >= len(fs) {
				goto final
			}
			wr = append(wr, "script")
			fs = fs[i:]
			continue
		case "su", "runuser":
			privileged = true
			for i := 1; i < len(fs); i++ {
				a := fs[i].s
				if (a == "-c" || a == "--command" || a == "--session-command") && i+1 < len(fs) {
					w.nestedCode(fs[i+1], cw.withWrapper(prog).child(), dialectPOSIX)
					return
				}
				if v, ok := cutPrefixAny(a, "--command=", "--session-command="); ok {
					w.nestedCode(qf(v), cw.withWrapper(prog).child(), dialectPOSIX)
					return
				}
				if a == "--" && i+1 < len(fs) {
					wr = append(wr, prog)
					fs = fs[i+1:]
					continue outer
				}
			}
			fs = []wfield{litf(prog)}
			goto final
		case "eval":
			if len(fs) == 1 {
				goto final
			}
			w.nestedCode(joinFields(fs[1:]), cw.withWrapper("eval").child(), dialectPOSIX)
			return
		case "trap":
			if len(fs) >= 3 && !isFlagWord(fs[1].s) && fs[1].s != "-" {
				w.nestedCode(fs[1], cw.withWrapper("trap").child(), dialectPOSIX)
			}
			goto final
		case "alias":
			for _, f := range fs[1:] {
				if n, v, ok := strings.Cut(f.s, "="); ok && n != "" {
					w.aliases[n] = v
				}
			}
			w.a.hasFuncs = true
			w.a.addScan(w.a.line)
			goto final
		case "cmd":
			for i := 1; i < len(fs); i++ {
				a := strings.ToLower(fs[i].s)
				if a == "/c" || a == "/k" || a == "/r" || a == "-c" {
					w.nestedCode(joinFields(fs[i+1:]), cw.withWrapper("cmd").child(), dialectCmd)
					return
				}
				if (strings.HasPrefix(a, "/c") || strings.HasPrefix(a, "/k")) && len(a) > 2 && !strings.HasPrefix(a, "/c:") {
					rest := append([]wfield{qf(fs[i].s[2:])}, fs[i+1:]...)
					w.nestedCode(joinFields(rest), cw.withWrapper("cmd").child(), dialectCmd)
					return
				}
			}
			goto final
		case "powershell", "pwsh", "powershell_ise", "pwsh-preview":
			if w.powershell(fs, cw, prog) {
				return
			}
			goto final
		case "invoke-expression", "iex":
			if len(fs) == 1 {
				goto final
			}
			code := joinFields(stripPSParam(fs[1:], "command"))
			if psDownloadText(code.s) {
				w.a.markPTS("Invoke-Expression evaluates code downloaded from the network")
			}
			w.nestedCode(code, cw.withWrapper("iex").child(), dialectPowerShell)
			return
		case "wsl", "bash.exe":
			i, execMode := 1, false
			for i < len(fs) {
				a := fs[i].s
				if a == "-d" || a == "--distribution" || a == "-u" || a == "--user" || a == "--cd" || a == "--shell-type" {
					i += 2
					continue
				}
				if a == "-e" || a == "--exec" {
					execMode = true
					i++
					continue
				}
				if a == "--" {
					i++
					break
				}
				if isFlagWord(a) {
					i++
					continue
				}
				break
			}
			if i >= len(fs) {
				goto final
			}
			if execMode {
				wr = append(wr, "wsl")
				fs = fs[i:]
				continue
			}
			w.nestedCode(joinFields(fs[i:]), cw.withWrapper("wsl").child(), dialectPOSIX)
			return
		}
		if shellProgs[prog] {
			if w.shell(fs, cw, prog) {
				return
			}
		}
		break
	}
final:
	w.finalCmd(fs, c, wr, env, privileged, unsafe, dynArgs)
}

func cutPrefixAny(s string, prefixes ...string) (string, bool) {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return s[len(p):], true
		}
	}
	return "", false
}

func valueField(f wfield) wfield {
	i := strings.IndexByte(f.s, '=')
	if i < 0 {
		return wfield{}
	}
	return wfield{s: f.s[i+1:], mask: f.mask[i+1:], quoted: f.quoted, download: f.download}
}

func inStack(stack []string, name string) bool {
	for _, s := range stack {
		if s == name {
			return true
		}
	}
	return false
}

func sudoOptions(args []string) (i int, shellMode, editMode bool) {
	i = 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return i + 1, shellMode, editMode
		}
		if !isFlagWord(a) {
			return i, shellMode, editMode
		}
		if strings.HasPrefix(a, "--") {
			name, _, hasEq := strings.Cut(a, "=")
			switch name {
			case "--shell", "--login":
				shellMode = true
			case "--edit":
				editMode = true
			case "--user", "--group", "--host", "--prompt", "--close-from", "--chdir", "--role", "--type",
				"--command-timeout", "--other-user", "--chroot":
				if !hasEq {
					i++
				}
			}
			i++
			continue
		}
		consumed := false
		for k := 1; k < len(a); k++ {
			ch := a[k]
			switch ch {
			case 's', 'i':
				shellMode = true
			case 'e':
				editMode = true
			}
			if strings.IndexByte("ugpCDrhTUR", ch) >= 0 {
				consumed = k == len(a)-1
				break
			}
		}
		i++
		if consumed {
			i++
		}
	}
	return i, shellMode, editMode
}

// splitWords splits a string into shell words (env -S, git aliases).
func (w *walker) splitWords(f wfield) []wfield {
	stmts, _ := tokenizeLine(f.s, dialectPOSIX, w.an)
	var out []wfield
	for _, st := range stmts {
		for _, tw := range st.words {
			out = append(out, tw.f)
		}
	}
	if f.download {
		for i := range out {
			out[i].download = true
		}
	}
	return out
}

func (w *walker) expandAlias(name, value string, rest []wfield, c ctx) {
	w.a.hasFuncs = true
	w.a.addScan(w.a.line)
	if w.depth >= maxNestDepth {
		w.a.unparseable = true
		return
	}
	code := value
	if len(rest) > 0 {
		code += " " + quoteFields(rest)
	}
	s := w.sub()
	s.callStack = append(append([]string(nil), w.callStack...), "alias:"+name)
	s.parseAndWalk(code, c, dialectPOSIX)
}

// callFunc re-analyzes a shell function body for one call with the call's
// arguments bound to the positional parameters ($1, "$@").
func (w *walker) callFunc(name string, body *syntax.Stmt, rest []wfield, c ctx) {
	w.a.hasFuncs = true
	w.a.addScan(w.a.line)
	if inStack(w.callStack, name) {
		// Recursive call. A function that pipes into or backgrounds itself
		// is a fork bomb (:(){ :|:& };:).
		if c.inPipe || c.background {
			w.a.forkBomb = true
		}
		return
	}
	if w.depth >= maxNestDepth {
		w.a.unparseable = true
		return
	}
	s := w.sub()
	s.callStack = append(append([]string(nil), w.callStack...), name)
	s.posArgs = fieldStrings(rest)
	s.posKnown = !anyDyn(rest)
	s.scope = w.scope + 1
	s.stmt(body, c)
}

// shell handles sh/bash/zsh/... invocations. It returns true when the
// invocation was fully handled (code analyzed as nested commands).
func (w *walker) shell(fs []wfield, c ctx, prog string) bool {
	i, hasC, readsStdin := 1, false, false
	for i < len(fs) {
		a := fs[i].s
		if a == "-" {
			readsStdin = true
			i++
			break
		}
		if a == "--" {
			i++
			break
		}
		if strings.HasPrefix(a, "--") {
			switch a {
			case "--rcfile", "--init-file", "--init-command":
				i += 2
			default:
				if a == "--command" {
					hasC = true
				}
				i++
			}
			continue
		}
		if len(a) > 1 && (a[0] == '-' || a[0] == '+') {
			consume := false
			for _, ch := range a[1:] {
				switch ch {
				case 'c':
					hasC = true
				case 's':
					readsStdin = true
				case 'o', 'O':
					consume = true
				}
			}
			i++
			if consume {
				i++
			}
			continue
		}
		break
	}
	cs := c.withWrapper(prog)
	if hasC {
		if i < len(fs) {
			code := fs[i]
			w.nestedCode(code, cs.child(), dialectPOSIX)
			if !code.dyn() && !c.restrictOnly {
				return true
			}
		}
		// Code missing (supplied by xargs) or dynamic: keep the shell itself.
		return false
	}
	if i < len(fs) && !readsStdin {
		return false // script file: handled by finalCmd (interpreter with script)
	}
	if c.hasStdinText {
		w.nestedCode(qf(c.stdinText), cs.child(), dialectPOSIX)
	}
	return false
}

// powershell handles powershell/pwsh command-line parameters.
func (w *walker) powershell(fs []wfield, c ctx, prog string) bool {
	cs := c.withWrapper(prog)
	i := 1
	for i < len(fs) {
		a := fs[i].s
		if !(strings.HasPrefix(a, "-") || strings.HasPrefix(a, "/")) || len(a) < 2 {
			break
		}
		name := strings.ToLower(strings.TrimLeft(a, "-/"))
		val, hasVal := "", false
		if k, v, ok := strings.Cut(name, ":"); ok {
			name, val, hasVal = k, v, true
			val = a[len(a)-len(v):]
		}
		switch {
		case name == "c" || name == "cwa" || name == "commandwithargs" || (len(name) >= 2 && strings.HasPrefix("command", name)):
			rest := fs[i+1:]
			if hasVal {
				rest = append([]wfield{qf(val)}, rest...)
			}
			if len(rest) == 1 && rest[0].s == "-" {
				return false
			}
			w.nestedCode(joinFields(rest), cs.child(), dialectPowerShell)
			return true
		case name == "e" || name == "ec" || (len(name) >= 2 && strings.HasPrefix("encodedcommand", name) && !strings.HasPrefix(name, "ex")):
			v := val
			if !hasVal && i+1 < len(fs) {
				v = fs[i+1].s
			}
			code, ok := decodePSEncoded(v)
			if !ok {
				w.a.unparseable = true
				return false
			}
			w.a.hasSubst = true
			w.nestedCode(qf(code), cs.child(), dialectPowerShell)
			return true
		case name == "f" || (len(name) >= 2 && strings.HasPrefix("file", name)):
			return false
		case name == "ep" || name == "ex" || strings.HasPrefix("executionpolicy", name) && len(name) >= 2,
			name == "w" || strings.HasPrefix("windowstyle", name) && len(name) >= 2,
			name == "v" || strings.HasPrefix("version", name) && len(name) >= 2,
			strings.HasPrefix("configurationname", name) && len(name) >= 3,
			name == "o" || name == "of" || strings.HasPrefix("outputformat", name) && len(name) >= 2,
			name == "if" || strings.HasPrefix("inputformat", name) && len(name) >= 2,
			name == "wd" || strings.HasPrefix("workingdirectory", name) && len(name) >= 2,
			strings.HasPrefix("settingsfile", name) && len(name) >= 2,
			strings.HasPrefix("psconsolefile", name) && len(name) >= 2,
			strings.HasPrefix("custompipename", name) && len(name) >= 2,
			name == "ea" || strings.HasPrefix("encodedarguments", name) && len(name) >= 9:
			if hasVal {
				i++
			} else {
				i += 2
			}
		default:
			i++
		}
	}
	if i < len(fs) && fs[i].s == "-" {
		return false // reads commands from stdin
	}
	if i < len(fs) {
		// Windows PowerShell treats the remaining arguments as -Command.
		w.nestedCode(joinFields(fs[i:]), cs.child(), dialectPowerShell)
		return true
	}
	return false
}

func decodePSEncoded(s string) (string, bool) {
	s = strings.TrimSpace(s)
	var b []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err = enc.DecodeString(s); err == nil {
			break
		}
	}
	if err != nil {
		return "", false
	}
	if len(b)%2 == 0 && len(b) > 0 {
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
		}
		return string(utf16.Decode(u)), true
	}
	return string(b), true
}

func stripPSParam(fs []wfield, name string) []wfield {
	if len(fs) > 0 && strings.HasPrefix(fs[0].s, "-") {
		p := strings.ToLower(strings.TrimLeft(fs[0].s, "-"))
		if p != "" && strings.HasPrefix(name, p) {
			return fs[1:]
		}
	}
	return fs
}

func psDownloadText(s string) bool {
	l := strings.ToLower(s)
	for _, k := range [...]string{"downloadstring", "downloadfile", "downloaddata", "invoke-webrequest", "invoke-restmethod",
		"net.webclient", "iwr ", "irm ", "curl ", "wget ", "start-bitstransfer", "http://", "https://"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

var nameOnlyProgs = set("ls", "dir", "vdir", "stat", "gstat", "du", "test", "[", "realpath", "readlink", "basename",
	"dirname", "echo", "printf", "which", "whereis", "file", "tree", "exa", "eza", "lsd", "test-path",
	"get-childitem", "gci", "resolve-path", "rvpa", "split-path", "write-host", "write-output", "get-item", "gi",
	"get-command", "gcm", "where", "cd", "pushd", "popd", "set-location", "sl", "chdir", "mkdir")

// interpreters that read program text from stdin when no script is given.
type interpSpec struct {
	code       string // short options whose value is inline program text
	codeLong   map[string]bool
	mod        string // short options that run a module (python -m)
	val        string // short options that take a separate non-code value
	attach     string // short options whose value is attached only
	valLong    map[string]bool
	stdinNoArg bool // reads stdin when no script operand is given
	progArg    bool // first operand is the program text (awk, sed)
	progFile   string
}

var interpreters = map[string]interpSpec{
	"python3": {code: "c", mod: "m", val: "WXQ", stdinNoArg: true}, "python2": {code: "c", mod: "m", val: "WXQ", stdinNoArg: true},
	"python": {code: "c", mod: "m", val: "WXQ", stdinNoArg: true}, "pypy": {code: "c", mod: "m", val: "WX", stdinNoArg: true},
	"pypy3": {code: "c", mod: "m", val: "WX", stdinNoArg: true},
	"node":  {code: "ep", val: "rC", codeLong: set("--eval", "--print"), valLong: set("--require", "--import", "--loader", "--experimental-loader", "--conditions", "--input-type", "--env-file"), stdinNoArg: true},
	"deno":  {code: "", codeLong: set("eval")},
	"bun":   {code: "e", codeLong: set("--eval", "--print")},
	"perl":  {code: "eE", attach: "IMmxCdDlio0", stdinNoArg: true},
	"ruby":  {code: "e", val: "rI", attach: "CEFTWx0", stdinNoArg: true},
	"php":   {code: "rRBE", val: "fcdz", stdinNoArg: true},
	"lua":   {code: "e", val: "l", stdinNoArg: true}, "luajit": {code: "e", val: "l", stdinNoArg: true},
	"rscript": {code: "e"}, "r": {code: "e"},
	"osascript": {code: "e", val: "ls", stdinNoArg: true},
	"tclsh":     {stdinNoArg: true}, "wish": {stdinNoArg: true},
	"awk": {code: "e", val: "vf", progArg: true, progFile: "f"}, "gawk": {code: "e", val: "vf", progArg: true, progFile: "f"},
	"mawk": {val: "vf", progArg: true, progFile: "f"}, "nawk": {val: "vf", progArg: true, progFile: "f"},
	"sed":    {code: "e", val: "fl", progArg: true, progFile: "f"},
	"gsed":   {code: "e", val: "fl", progArg: true, progFile: "f"},
	"expect": {code: "c", stdinNoArg: true},
	"groovy": {code: "e"},
	"jshell": {stdinNoArg: true},
	"at":     {val: "fqtm", stdinNoArg: true}, "batch": {val: "fqm", stdinNoArg: true},
	"source": {}, ".": {},
}

func isShellOrInterp(p string) bool { _, ok := interpreters[p]; return ok || shellProgs[p] }

// interp analyzes interpreter invocations: inline code, script operand,
// program text read from stdin.
func (w *walker) interp(cmd *cmdInfo, c ctx) {
	prog := cmd.prog()
	fs := cmd.fields
	if shellProgs[prog] {
		// Reached only for shells that run a script, read stdin, or got
		// their code from xargs (handled in shell()).
		i := 1
		for i < len(fs) && (isFlagWord(fs[i].s) || (len(fs[i].s) > 1 && fs[i].s[0] == '+')) {
			if fs[i].s == "--" {
				i++
				break
			}
			if strings.ContainsAny(fs[i].s, "oO") && !strings.HasPrefix(fs[i].s, "--") {
				i++
			}
			i++
		}
		hasC, hasS := false, false
		for _, f := range fs[1:clampIdx(i, len(fs))] {
			if !strings.HasPrefix(f.s, "--") && strings.ContainsRune(f.s, 'c') {
				hasC = true
			}
			if !strings.HasPrefix(f.s, "--") && strings.ContainsRune(f.s, 's') {
				hasS = true
			}
		}
		switch {
		case hasC:
			if i < len(fs) && fs[i].download {
				cmd.codeDL = true
			}
		case i < len(fs) && !hasS && fs[i].s != "-":
			cmd.script = fs[i].s
			cmd.scriptDL = fs[i].download
			if fs[i].s == "/dev/stdin" {
				cmd.readsStdin = true
			}
		default:
			cmd.readsStdin = true
		}
		cmd.addUnsafe(prog, "runs a shell")
		w.stdinDownload(cmd, c)
		return
	}
	spec, ok := interpreters[prog]
	if !ok {
		return
	}
	if prog == "source" || prog == "." {
		if len(fs) > 1 {
			cmd.script = fs[1].s
			cmd.scriptDL = fs[1].download
			if fs[1].s == "/dev/stdin" || fs[1].s == "-" {
				cmd.readsStdin = true
			}
		}
		w.stdinDownload(cmd, c)
		return
	}
	var codes []wfield
	hasModule, hasProgFile, stdinScript := false, false, false
	i := 1
	for i < len(fs) {
		a := fs[i].s
		if a == "--" {
			i++
			break
		}
		if a == "-" {
			stdinScript = true
			break
		}
		if !isFlagWord(a) {
			if prog == "deno" || prog == "bun" {
				if spec.codeLong[a] && i+1 < len(fs) { // deno eval 'code'
					codes = append(codes, fs[i+1])
					i += 2
					continue
				}
				if a == "run" || a == "x" {
					i++
					continue
				}
			}
			break
		}
		if strings.HasPrefix(a, "--") {
			name, v, hasEq := strings.Cut(a, "=")
			if spec.codeLong[name] {
				if hasEq {
					codes = append(codes, qf(v))
				} else if i+1 < len(fs) {
					codes = append(codes, fs[i+1])
					i++
				}
			} else if spec.valLong[name] && !hasEq {
				i++
			}
			i++
			continue
		}
		consumed := false
		for k := 1; k < len(a); k++ {
			ch := a[k]
			if strings.IndexByte(spec.code, ch) >= 0 {
				if k+1 < len(a) {
					codes = append(codes, qf(a[k+1:]))
				} else if i+1 < len(fs) {
					codes = append(codes, fs[i+1])
					consumed = true
				}
				break
			}
			if strings.IndexByte(spec.mod, ch) >= 0 {
				hasModule = true
				consumed = k == len(a)-1
				break
			}
			if spec.progFile != "" && strings.IndexByte(spec.progFile, ch) >= 0 {
				hasProgFile = true
			}
			if strings.IndexByte(spec.val, ch) >= 0 {
				consumed = k == len(a)-1
				break
			}
			if strings.IndexByte(spec.attach, ch) >= 0 {
				break
			}
		}
		i++
		if consumed {
			i++
		}
	}
	if spec.progArg && len(codes) == 0 && !hasProgFile && i < len(fs) {
		codes = append(codes, fs[i])
		i++
	}
	switch {
	case len(codes) > 0:
		for _, code := range codes {
			w.a.addScan(code.s)
			w.a.codeTexts = append(w.a.codeTexts, code.s)
			if code.download {
				cmd.codeDL = true
			}
		}
		if prog != "sed" && prog != "gsed" && prog != "awk" && prog != "gawk" && prog != "mawk" && prog != "nawk" {
			cmd.addUnsafe("-c", "runs inline "+prog+" code")
		}
	case hasModule:
	case stdinScript:
		cmd.readsStdin = true
	case i < len(fs) && !spec.progArg:
		cmd.script = fs[i].s
		cmd.scriptDL = fs[i].download
		if fs[i].s == "/dev/stdin" {
			cmd.readsStdin = true
		}
	case spec.stdinNoArg && !spec.progArg:
		cmd.readsStdin = true
	}
	if cmd.readsStdin && c.hasStdinText {
		w.a.addScan(c.stdinText)
		w.a.codeTexts = append(w.a.codeTexts, c.stdinText)
		if prog == "at" || prog == "batch" {
			w.nestedCode(qf(c.stdinText), c.child(), dialectPOSIX)
		}
	}
	w.stdinDownload(cmd, c)
}

func (w *walker) stdinDownload(cmd *cmdInfo, c ctx) {
	for _, f := range c.stdinFields {
		if f.download {
			cmd.stdinDL = true
		}
		if f.s != "" {
			cmd.stdinFile = append(cmd.stdinFile, f.s)
		}
	}
}

// finalCmd records a fully unwrapped simple command.
func (w *walker) finalCmd(fs []wfield, c ctx, wr []string, env []envAssign, privileged bool, unsafe []unsafeMark, dynArgs bool) {
	if len(fs) == 0 {
		return
	}
	cmd := &cmdInfo{
		fields:       fs,
		wrappers:     wr,
		env:          env,
		privileged:   privileged,
		unsafe:       unsafe,
		pipeIn:       c.pipeIn,
		restrictOnly: c.restrictOnly,
		dialect:      c.dialect,
		outTargets:   c.outTargets,
		rawProg:      fs[0].s,
	}
	cmd.argv = fieldStrings(fs)
	if fs[0].dyn() || fs[0].hasGlob() {
		cmd.dynProg = true
		pat := strings.ToLower(fs[0].pattern())
		if i := strings.LastIndexAny(pat, `/\`); i >= 0 {
			pat = pat[i+1:]
		}
		if pat == "" {
			pat = "*"
		}
		cmd.progPat = pat
		cmd.argv[0] = progBase(fs[0].s)
		w.a.addScan(w.a.line)
		// A dynamic program may be a shell or interpreter: analyze its
		// string arguments as code for restrictive rules.
		for _, f := range fs[1:] {
			if strings.ContainsAny(f.s, " \t;|&") {
				w.nestedCode(f, ctx{wrappers: wr, restrictOnly: true, dialect: c.dialect}, dialectPOSIX)
			}
		}
	} else {
		cmd.argv[0] = w.an.norm(fs[0].s)
	}
	cmd.dynamic = dynArgs || anyDyn(fs)
	if len(env) > 0 {
		for _, e := range env {
			if execEnvVar(strings.ToUpper(e.name)) {
				cmd.addUnsafe(e.name, "sets "+e.name+", which can make the program run other code")
			}
		}
	}
	prog := cmd.argv[0]
	switch {
	case prog == "git" && !cmd.dynProg:
		w.git(cmd, c)
	case prog == "find" && !cmd.dynProg:
		w.find(cmd, c)
	case (prog == "fd" || prog == "fdfind") && !cmd.dynProg:
		w.fdExec(cmd, c)
	case prog == "rg" && !cmd.dynProg:
		w.rgPre(cmd, c)
	case prog == "ssh" && !cmd.dynProg:
		w.ssh(cmd, c)
	case (prog == "cd" || prog == "pushd" || prog == "set-location" || prog == "sl" || prog == "chdir") && !cmd.dynProg:
		w.cd(cmd)
	case prog == "tee":
		for _, f := range fs[1:] {
			if !isFlagWord(f.s) {
				w.addOutput("tee", f)
				cmd.outTargets = append(cmd.outTargets, f.s)
			}
		}
	case prog == "dd":
		for _, f := range fs[1:] {
			if strings.HasPrefix(f.s, "of=") {
				t := valueField(f)
				w.addOutput("dd", t)
				cmd.outTargets = append(cmd.outTargets, t.s)
			}
		}
	case prog == "command" && len(fs) > 1:
		cmd.nameOnly = true
	}
	if !cmd.dynProg && isShellOrInterp(prog) {
		w.interp(cmd, c)
	}
	if !cmd.dynProg {
		switch prog {
		case "powershell", "pwsh", "powershell_ise", "pwsh-preview":
			// Reached only without -Command: -File runs a script, anything
			// else reads commands from stdin.
			cmd.readsStdin = true
			for k := 1; k < len(fs); k++ {
				if p := strings.ToLower(strings.TrimLeft(fs[k].s, "-/")); p != "" && strings.HasPrefix("file", p) && len(fs[k].s) > len(p) {
					cmd.readsStdin = false
					if k+1 < len(fs) {
						cmd.script = fs[k+1].s
						cmd.scriptDL = fs[k+1].download
					}
					break
				}
			}
			cmd.addUnsafe(prog, "runs a PowerShell")
		case "cmd":
			cmd.readsStdin = true
			cmd.addUnsafe("cmd", "runs cmd.exe")
		case "iex", "invoke-expression":
			cmd.readsStdin = len(fs) == 1
			cmd.addUnsafe(prog, "evaluates a string as code")
		}
	}
	if downloaderProgs[prog] {
		w.a.downloader = true
		w.downloads(cmd)
	}
	if nameOnlyProgs[prog] || (prog == "type" && c.dialect == dialectPOSIX) {
		cmd.nameOnly = true
	}
	if prog == "git" && len(cmd.argv) > 1 {
		switch cmd.argv[1] {
		case "status", "check-ignore", "ls-files", "rev-parse":
			cmd.nameOnly = true
		}
	}
	if !cmd.nameOnly {
		cmd.operands = operandsOf(cmd.fields[1:], c.dialect)
	}
	cmd.views = w.views(cmd, c)
	safetyMarks(cmd)
	w.a.cmds = append(w.a.cmds, cmd)
}

func operandsOf(fs []wfield, d dialect) []operand {
	var out []operand
	add := func(s string, f wfield) {
		if s == "" || len(out) >= maxOperands {
			return
		}
		op := operand{s: s, glob: f.hasGlob(), dyn: f.dyn()}
		if op.dyn && s == f.s {
			op.worst = f.worst()
		}
		out = append(out, op)
	}
	for _, f := range fs {
		s := f.s
		if s == "" {
			continue
		}
		if isFlagWord(s) {
			if i := strings.IndexByte(s, '='); i > 0 {
				for _, v := range operandVariants(s[i+1:]) {
					add(v, f)
				}
			}
			if d != dialectPOSIX {
				if i := strings.IndexByte(s, ':'); i > 0 {
					for _, v := range operandVariants(s[i+1:]) {
						add(v, f)
					}
				}
			}
			continue
		}
		for _, v := range operandVariants(s) {
			add(v, f)
		}
	}
	return out
}

// operandVariants derives the path-like spellings a single argument can
// carry: k=v values, @file and <file (curl), rev:path (git show HEAD:.env),
// host:path (scp), file:// URLs.
func operandVariants(s string) []string {
	out := []string{s}
	addOne := func(v string) {
		if v != "" && v != s {
			out = append(out, v)
		}
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			addOne(u.Path)
		}
		return out
	}
	if strings.Contains(s, "://") {
		return out
	}
	base := []string{s}
	if _, v, ok := splitAssign(s); ok {
		addOne(v)
		base = append(base, v)
	}
	for _, b := range base {
		if strings.HasPrefix(b, "@") || strings.HasPrefix(b, "<") {
			addOne(b[1:])
		}
	}
	if i := strings.IndexByte(s, ':'); i >= 0 && !isWinDrive(s) {
		addOne(s[i+1:])
		if j := strings.LastIndexByte(s, ':'); j != i {
			addOne(s[j+1:])
		}
	}
	return out
}

func isWinDrive(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
		(len(s) == 2 || s[2] == '\\' || s[2] == '/')
}

func (w *walker) cd(cmd *cmdInfo) {
	var target *wfield
	for i := 1; i < len(cmd.fields); i++ {
		f := cmd.fields[i]
		if isFlagWord(f.s) && cmd.dialect == dialectPOSIX {
			continue
		}
		if strings.EqualFold(f.s, "/d") && cmd.dialect == dialectCmd {
			continue
		}
		if isFlagWord(f.s) {
			continue
		}
		target = &cmd.fields[i]
		break
	}
	switch {
	case target == nil:
		if w.an.home != "" {
			w.a.cdTargets = append(w.a.cdTargets, operand{s: w.an.home})
		}
	case target.s == "-":
	default:
		w.a.cdTargets = append(w.a.cdTargets, operand{s: target.s, glob: target.hasGlob(), dyn: target.dyn()})
	}
}

func (w *walker) downloads(cmd *cmdInfo) {
	fs := cmd.fields
	var urls []string
	remoteName := false
	named := false
	prog := cmd.prog()
	for i := 1; i < len(fs); i++ {
		a := fs[i].s
		la := strings.ToLower(a)
		if strings.Contains(la, "://") && !isFlagWord(a) {
			urls = append(urls, a)
			continue
		}
		var target string
		switch prog {
		case "curl":
			switch {
			case a == "-o" || a == "--output":
				if i+1 < len(fs) {
					target = fs[i+1].s
					i++
				}
			case strings.HasPrefix(a, "--output="):
				target = strings.TrimPrefix(a, "--output=")
			case strings.HasPrefix(a, "-o") && len(a) > 2 && !strings.HasPrefix(a, "--"):
				target = a[2:]
			case a == "-O" || a == "--remote-name" || a == "--remote-name-all" || a == "-J" || a == "--remote-header-name":
				remoteName = true
			case !strings.HasPrefix(a, "--") && strings.HasPrefix(a, "-") && strings.ContainsRune(a, 'O'):
				remoteName = true
			}
		case "wget":
			switch {
			case a == "-O" || a == "--output-document":
				if i+1 < len(fs) {
					target = fs[i+1].s
					i++
				}
			case strings.HasPrefix(a, "--output-document="):
				target = strings.TrimPrefix(a, "--output-document=")
			case strings.HasPrefix(a, "-O") && len(a) > 2:
				target = a[2:]
			}
		case "aria2c":
			if (a == "-o" || a == "--out") && i+1 < len(fs) {
				target = fs[i+1].s
				i++
			}
		case "invoke-webrequest", "iwr", "invoke-restmethod", "irm", "start-bitstransfer":
			if p := strings.ToLower(strings.TrimLeft(a, "-")); strings.HasPrefix(a, "-") && (strings.HasPrefix("outfile", p) || strings.HasPrefix("destination", p)) && len(p) >= 1 && i+1 < len(fs) {
				target = fs[i+1].s
				i++
			}
		}
		if target != "" && target != "-" {
			named = true
			w.a.downloads[path.Base(strings.ReplaceAll(target, `\`, "/"))] = true
		}
	}
	for _, t := range cmd.outTargets {
		w.a.downloads[path.Base(strings.ReplaceAll(t, `\`, "/"))] = true
	}
	if prog == "certutil" || prog == "bitsadmin" {
		if n := len(fs); n > 1 && !strings.Contains(fs[n-1].s, "://") {
			w.a.downloads[path.Base(strings.ReplaceAll(fs[n-1].s, `\`, "/"))] = true
			named = true
		}
	}
	if remoteName || (prog == "wget" && !named) || (prog == "aria2c" && !named) {
		for _, u := range urls {
			if n := urlBase(u); n != "" {
				w.a.downloads[n] = true
			}
		}
	}
}

func urlBase(u string) string {
	if p, err := url.Parse(u); err == nil {
		b := path.Base(p.Path)
		if b == "/" || b == "." || b == "" {
			return "index.html"
		}
		return b
	}
	return ""
}

// views returns extra argv spellings for restrictive matching: the command
// a runner executes (npx X, docker exec C X, ssh host X, ...), and scripts
// run by their interpreter (./manage.py → python3 manage.py).
func (w *walker) views(cmd *cmdInfo, c ctx) [][]string {
	var views [][]string
	addScriptView := func(v []string) {
		if len(v) == 0 {
			return
		}
		switch ext := strings.ToLower(path.Ext(progBaseKeepExt(v[0]))); ext {
		case ".py":
			views = append(views, append([]string{w.an.norm("python3"), progBaseKeepExt(v[0])}, v[1:]...))
		case ".rb":
			views = append(views, append([]string{"ruby", progBaseKeepExt(v[0])}, v[1:]...))
		case ".js", ".mjs", ".cjs":
			views = append(views, append([]string{"node", progBaseKeepExt(v[0])}, v[1:]...))
		case ".sh", ".bash":
			views = append(views, append([]string{"sh", progBaseKeepExt(v[0])}, v[1:]...))
		case ".pl":
			views = append(views, append([]string{"perl", progBaseKeepExt(v[0])}, v[1:]...))
		case ".php":
			views = append(views, append([]string{"php", progBaseKeepExt(v[0])}, v[1:]...))
		}
	}
	addScriptView(append([]string{cmd.rawProg}, cmd.argv[1:]...))
	prog := cmd.prog()
	if !runnerProgs[prog] && !cmd.dynProg {
		return views
	}
	nested := 0
	for k := 1; k < len(cmd.fields) && len(views) < 32; k++ {
		f := cmd.fields[k]
		if isFlagWord(f.s) {
			if _, v, ok := strings.Cut(f.s, "="); ok && strings.ContainsAny(v, " \t") && nested < 8 {
				nested++
				w.nestedCode(qf(v), ctx{wrappers: append(cmd.wrappers, prog), restrictOnly: true, dialect: c.dialect}, dialectPOSIX)
			}
			continue
		}
		if strings.ContainsAny(f.s, " \t;|&") && nested < 8 {
			nested++
			w.nestedCode(f, ctx{wrappers: append(cmd.wrappers, prog), restrictOnly: true, dialect: c.dialect}, dialectPOSIX)
			continue
		}
		v := append([]string{w.an.norm(f.s)}, cmd.argv[k+1:]...)
		views = append(views, v)
		addScriptView(append([]string{f.s}, cmd.argv[k+1:]...))
	}
	return views
}

func progBaseKeepExt(s string) string {
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return strings.ToLower(s)
}

func (w *walker) find(cmd *cmdInfo, c ctx) {
	fs := cmd.fields
	acts := false
	for j := 1; j < len(fs); j++ {
		a := fs[j].s
		switch a {
		case "-exec", "-execdir", "-ok", "-okdir":
			k := j + 1
			for k < len(fs) && fs[k].s != ";" && fs[k].s != "+" {
				k++
			}
			if k > j+1 {
				cn := c.withWrapper(append(append([]string(nil), cmd.wrappers[len(c.wrappers):]...), "find")...)
				cn.pipeIn = false
				w.emit(fs[j+1:k], cn, nil)
			}
			cmd.addUnsafe(a, "find "+a+" runs a command for every match")
			acts = true
			j = k
		case "-delete":
			cmd.addUnsafe(a, "find -delete removes files")
			acts = true
		case "-fprint", "-fprint0", "-fprintf", "-fls":
			cmd.addUnsafe(a, "find "+a+" writes a file")
			if j+1 < len(fs) {
				w.addOutput("find "+a, fs[j+1])
				cmd.outTargets = append(cmd.outTargets, fs[j+1].s)
			}
			acts = true
		}
	}
	cmd.nameOnly = !acts
}

func (w *walker) fdExec(cmd *cmdInfo, c ctx) {
	fs := cmd.fields
	for j := 1; j < len(fs); j++ {
		a := fs[j].s
		if a == "-x" || a == "--exec" || a == "-X" || a == "--exec-batch" {
			k := j + 1
			for k < len(fs) && fs[k].s != ";" {
				k++
			}
			if k > j+1 {
				cn := c.withWrapper(append(append([]string(nil), cmd.wrappers[len(c.wrappers):]...), cmd.prog())...)
				cn.pipeIn = false
				w.emit(fs[j+1:k], cn, nil)
			}
			cmd.addUnsafe(a, "fd "+a+" runs a command for every match")
			return
		}
	}
	cmd.nameOnly = true
}

func (w *walker) rgPre(cmd *cmdInfo, c ctx) {
	fs := cmd.fields
	for j := 1; j < len(fs); j++ {
		a := fs[j].s
		var pre wfield
		switch {
		case a == "--pre" && j+1 < len(fs):
			pre = fs[j+1]
		case strings.HasPrefix(a, "--pre="):
			pre = valueField(fs[j])
		default:
			continue
		}
		if pre.s != "" {
			cn := c.withWrapper("rg")
			cn.pipeIn = false
			w.emit([]wfield{pre}, cn, nil)
		}
		cmd.addUnsafe("--pre", "rg --pre runs a preprocessor command for every file")
	}
}

func (w *walker) ssh(cmd *cmdInfo, c ctx) {
	fs := cmd.fields
	i := 1
	for i < len(fs) {
		a := fs[i].s
		if a == "--" {
			i++
			break
		}
		if !isFlagWord(a) {
			break
		}
		var opt string
		if a == "-o" && i+1 < len(fs) {
			opt = fs[i+1].s
		} else if strings.HasPrefix(a, "-o") && len(a) > 2 {
			opt = a[2:]
		}
		if opt != "" {
			k, v, ok := strings.Cut(opt, "=")
			if !ok {
				k, v, _ = strings.Cut(opt, " ")
			}
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "proxycommand", "localcommand", "knownhostscommand":
				cmd.addUnsafe("-o", "ssh "+k+" runs a local command")
				w.nestedCode(qf(v), c.withWrapper("ssh").child(), dialectPOSIX)
			case "remotecommand":
				w.nestedCode(qf(v), ctx{wrappers: []string{"ssh"}, restrictOnly: true}, dialectPOSIX)
			}
		}
		consumed := false
		for k := 1; k < len(a); k++ {
			if strings.IndexByte("BbcDEeFIiJLlmOoPpQRSWw", a[k]) >= 0 {
				consumed = k == len(a)-1
				break
			}
		}
		i++
		if consumed {
			i++
		}
	}
	if i+1 < len(fs) {
		w.nestedCode(joinFields(fs[i+1:]), ctx{wrappers: append(append([]string(nil), cmd.wrappers...), "ssh"), restrictOnly: true}, dialectPOSIX)
	}
}

// git normalizes a git invocation: strips global options, applies -c
// configuration (aliases, command-valued keys) and extracts the commands
// git itself would run.
func (w *walker) git(cmd *cmdInfo, c ctx) {
	fs := cmd.fields
	cfg := w.gitEnvConfig()
	cg := c.withWrapper(append(append([]string(nil), cmd.wrappers[len(c.wrappers):]...), "git")...)
	cg.pipeIn = false
	i := 1
	for i < len(fs) {
		a := fs[i].s
		if !isFlagWord(a) {
			break
		}
		name, val, hasEq := strings.Cut(a, "=")
		switch name {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix", "--attr-source":
			if !hasEq {
				if i+1 < len(fs) {
					val = fs[i+1].s
				}
				i++
			}
			switch name {
			case "-c":
				k, v, _ := strings.Cut(val, "=")
				cfg = append(cfg, gitKV{k: strings.ToLower(k), v: v})
				cmd.addUnsafe("-c", "git -c overrides repository configuration")
			case "--config-env":
				k, _, _ := strings.Cut(val, "=")
				cfg = append(cfg, gitKV{k: strings.ToLower(k), v: subPlaceholder})
				cmd.addUnsafe("--config-env", "git --config-env overrides repository configuration")
			case "--git-dir", "--work-tree", "-C":
				cmd.operands = append(cmd.operands, operand{s: val})
			}
		case "--exec-path":
			if hasEq {
				cmd.addUnsafe("--exec-path", "git --exec-path loads git commands from another directory")
			}
		}
		i++
	}
	sub := append([]wfield(nil), fs[i:]...)
	// -c alias.<name>=<value>
	if len(sub) > 0 {
		if v, ok := lastCfg(cfg, "alias."+strings.ToLower(sub[0].s)); ok {
			if strings.HasPrefix(v, "!") {
				code := strings.TrimPrefix(v, "!")
				if len(sub) > 1 {
					code += " " + quoteFields(sub[1:])
				}
				w.nestedCode(qf(code), cg.child(), dialectPOSIX)
			} else {
				sub = append(w.splitWords(qf(v)), sub[1:]...)
			}
		}
	}
	for _, kv := range cfg {
		if gitExecKey(kv.k) && kv.v != "" {
			w.nestedCode(qf(strings.TrimPrefix(kv.v, "!")), cg.child(), dialectPOSIX)
		}
		if strings.HasPrefix(kv.k, "remote.") && strings.HasSuffix(kv.k, ".push") && strings.HasPrefix(strings.TrimSpace(kv.v), "+") {
			cmd.gitForceCfg = kv.k + "=" + kv.v
		}
		if strings.HasPrefix(kv.k, "remote.") && strings.HasSuffix(kv.k, ".mirror") && gitTrue(kv.v) {
			cmd.gitForceCfg = kv.k + "=" + kv.v
		}
	}
	if len(sub) > 0 {
		w.gitSubcommand(cmd, sub, cg)
	}
	for _, f := range sub {
		if strings.HasPrefix(strings.ToLower(f.s), "ext::") {
			cmd.addUnsafe("ext::", "git ext:: transport runs a command")
			w.nestedCode(qf(strings.ReplaceAll(f.s[5:], "% ", " ")), cg.child(), dialectPOSIX)
		}
	}
	cmd.fields = append([]wfield{fs[0]}, sub...)
	cmd.argv = append([]string{"git"}, fieldStrings(sub)...)
}

func gitTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "true", "yes", "on", "1":
		return true
	}
	return false
}

func lastCfg(cfg []gitKV, key string) (string, bool) {
	for i := len(cfg) - 1; i >= 0; i-- {
		if cfg[i].k == key {
			return cfg[i].v, true
		}
	}
	return "", false
}

// gitEnvConfig pairs GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n and returns them
// with GIT_CONFIG_PARAMETERS entries.
func (w *walker) gitEnvConfig() []gitKV {
	var out []gitKV
	keys, vals := map[string]string{}, map[string]string{}
	for _, kv := range w.gitEnv {
		switch {
		case strings.HasPrefix(kv.k, "\x00key"):
			keys[strings.TrimPrefix(kv.k, "\x00key")] = strings.ToLower(kv.v)
		case strings.HasPrefix(kv.k, "\x00val"):
			vals[strings.TrimPrefix(kv.k, "\x00val")] = kv.v
		default:
			out = append(out, kv)
		}
	}
	for n, k := range keys {
		out = append(out, gitKV{k: k, v: vals[n]})
	}
	return out
}

func gitExecKey(k string) bool {
	switch k {
	case "core.sshcommand", "core.pager", "core.editor", "core.askpass", "core.fsmonitor", "core.gitproxy",
		"diff.external", "sequence.editor", "gpg.program", "credential.helper", "uploadpack.packobjectshook",
		"web.browser", "instaweb.httpd", "sendemail.smtpserver", "sendemail.tocmd", "sendemail.cccmd":
		return true
	}
	if strings.HasPrefix(k, "pager.") {
		return true
	}
	type pfx struct{ p, s string }
	for _, x := range [...]pfx{{"filter.", ".clean"}, {"filter.", ".smudge"}, {"filter.", ".process"}, {"diff.", ".textconv"},
		{"diff.", ".command"}, {"merge.", ".driver"}, {"credential.", ".helper"}, {"gpg.", ".program"},
		{"difftool.", ".cmd"}, {"mergetool.", ".cmd"}, {"man.", ".cmd"}, {"browser.", ".cmd"}} {
		if strings.HasPrefix(k, x.p) && strings.HasSuffix(k, x.s) {
			return true
		}
	}
	return false
}

func (w *walker) gitSubcommand(cmd *cmdInfo, sub []wfield, cg ctx) {
	args := sub[1:]
	switch sub[0].s {
	case "rebase":
		for j := 0; j < len(args); j++ {
			a := args[j].s
			if (a == "-x" || a == "--exec") && j+1 < len(args) {
				w.nestedCode(args[j+1], cg.child(), dialectPOSIX)
				cmd.addUnsafe(a, "git rebase --exec runs commands")
				j++
			} else if strings.HasPrefix(a, "--exec=") {
				w.nestedCode(valueField(args[j]), cg.child(), dialectPOSIX)
				cmd.addUnsafe("--exec", "git rebase --exec runs commands")
			} else if strings.HasPrefix(a, "-x") && len(a) > 2 {
				w.nestedCode(qf(a[2:]), cg.child(), dialectPOSIX)
				cmd.addUnsafe("-x", "git rebase --exec runs commands")
			}
		}
	case "bisect":
		if len(args) > 0 && args[0].s == "run" && len(args) > 1 {
			w.emit(args[1:], cg, nil)
			cmd.addUnsafe("run", "git bisect run runs commands")
		}
	case "submodule":
		for j := 0; j < len(args); j++ {
			if args[j].s == "foreach" {
				k := j + 1
				for k < len(args) && isFlagWord(args[k].s) {
					k++
				}
				if k < len(args) {
					w.nestedCode(joinFields(args[k:]), cg.child(), dialectPOSIX)
				}
				cmd.addUnsafe("foreach", "git submodule foreach runs commands")
				break
			}
		}
	case "filter-branch":
		for j := 0; j < len(args); j++ {
			a := args[j].s
			if strings.HasPrefix(a, "--") && strings.HasSuffix(a, "-filter") && j+1 < len(args) {
				w.nestedCode(args[j+1], cg.child(), dialectPOSIX)
				j++
			}
		}
		cmd.addUnsafe("filter-branch", "git filter-branch rewrites history and runs filters")
	case "difftool", "mergetool":
		for j := 0; j < len(args); j++ {
			a := args[j].s
			if (a == "-x" || a == "--extcmd") && j+1 < len(args) {
				w.nestedCode(args[j+1], cg.child(), dialectPOSIX)
				j++
			} else if strings.HasPrefix(a, "--extcmd=") {
				w.nestedCode(valueField(args[j]), cg.child(), dialectPOSIX)
			}
		}
	case "clone", "fetch", "pull", "ls-remote", "archive", "push", "send-pack", "fetch-pack":
		for j := 0; j < len(args); j++ {
			a := args[j].s
			name, _, hasEq := strings.Cut(a, "=")
			switch name {
			case "--upload-pack", "--receive-pack", "--exec":
				if hasEq {
					w.nestedCode(valueField(args[j]), cg.child(), dialectPOSIX)
				} else if j+1 < len(args) {
					w.nestedCode(args[j+1], cg.child(), dialectPOSIX)
					j++
				}
				cmd.addUnsafe(name, "git "+name+" runs a command")
			case "-u":
				if sub[0].s == "clone" && j+1 < len(args) {
					w.nestedCode(args[j+1], cg.child(), dialectPOSIX)
					cmd.addUnsafe("-u", "git clone -u runs a command")
					j++
				}
			}
		}
	case "config":
		w.gitConfigWrite(cmd, args, cg)
	}
}

// gitConfigWrite inspects `git config <key> <value>` writes that arm later
// commands: aliases, command-valued keys and forced push refspecs.
func (w *walker) gitConfigWrite(cmd *cmdInfo, args []wfield, cg ctx) {
	var pos []wfield
	for j := 0; j < len(args); j++ {
		a := args[j].s
		switch a {
		case "-f", "--file", "--blob", "--type", "--default", "--comment", "--value", "--fixed-value":
			j++
			continue
		}
		if isFlagWord(a) {
			if a == "--unset" || a == "--unset-all" || a == "--remove-section" || a == "--rename-section" || a == "-e" || a == "--edit" {
				cmd.addUnsafe(a, "git config "+a+" changes configuration")
			}
			continue
		}
		pos = append(pos, args[j])
	}
	if len(pos) > 0 {
		switch pos[0].s {
		case "set":
			pos = pos[1:]
		case "get", "list", "get-regexp":
			return
		case "unset", "rename-section", "remove-section", "edit":
			cmd.addUnsafe(pos[0].s, "git config "+pos[0].s+" changes configuration")
			return
		}
	}
	if len(pos) < 2 {
		return
	}
	cmd.addUnsafe("config", "git config writes configuration")
	key := strings.ToLower(pos[0].s)
	val := pos[1]
	ro := cg.child()
	ro.restrictOnly = true
	switch {
	case strings.HasPrefix(key, "alias."):
		if strings.HasPrefix(val.s, "!") {
			w.nestedCode(qf(strings.TrimPrefix(val.s, "!")), ro, dialectPOSIX)
		} else {
			w.emit(append([]wfield{litf("git")}, w.splitWords(val)...), ro, nil)
		}
	case gitExecKey(key):
		w.nestedCode(qf(strings.TrimPrefix(val.s, "!")), ro, dialectPOSIX)
	case strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".push") && strings.HasPrefix(strings.TrimSpace(val.s), "+"):
		cmd.gitForceCfg = key + "=" + val.s
	case strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".mirror") && gitTrue(val.s):
		cmd.gitForceCfg = key + "=" + val.s
	}
}
