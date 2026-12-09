package policy

import (
	"strings"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// finalize derives line-level facts once every simple command is known:
// pipe-to-shell, download-then-execute and the conservative token streams.
func (a *analysis) finalize(an *analyzer) {
	for _, c := range a.cmds {
		p := c.prog()
		switch {
		case c.pipeIn && c.readsStdin:
			a.markPTS("pipes data into " + p + ", which executes it as code")
		case c.pipeIn && hasWrapper(c, "xargs") && isShellOrInterp(p):
			a.markPTS("feeds piped data to " + p + " through xargs")
		case c.stdinDL && c.readsStdin:
			a.markPTS("feeds a network download into " + p)
		case c.codeDL:
			a.markPTS(p + " executes code produced by a network download")
		case c.script != "" && (c.scriptDL || a.downloads[baseKeepExt(c.script)]):
			a.markPTS(p + " runs a script downloaded in the same command line")
		case !c.dynProg && strings.ContainsAny(c.rawProg, `/\`) && a.downloads[baseKeepExt(c.rawProg)]:
			a.markPTS("runs a file downloaded in the same command line")
		}
		for _, f := range c.stdinFile {
			if a.downloads[baseKeepExt(f)] && c.readsStdin {
				a.markPTS(p + " reads a downloaded file as code")
			}
		}
	}
	if !a.scan {
		return
	}
	total := 0
	for _, t := range a.scanTexts {
		if total >= maxStreamTokens {
			break
		}
		s := streamShell(t)
		total += len(s)
		a.streams = append(a.streams, s)
	}
	for _, t := range a.codeTexts {
		if total >= maxStreamTokens {
			break
		}
		s := streamCode(t)
		total += len(s)
		a.streams = append(a.streams, s)
	}
}

func hasWrapper(c *cmdInfo, w string) bool {
	for _, x := range c.wrappers {
		if x == w {
			return true
		}
	}
	return false
}

func baseKeepExt(s string) string {
	s = strings.ReplaceAll(s, `\`, "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

var sedWriteCmd = lazyre.New(`(?:^|[;\n{}])\s*(?:[0-9]+|\$|/(?:\\.|[^/\\])*/)?(?:,(?:[0-9]+|\$|/(?:\\.|[^/\\])*/))?\s*!?\s*[wWe](?:\s|$)`)

// safetyMarks records flags that make an otherwise read-only command write
// files or run other programs. Such commands never count as safe.
func safetyMarks(c *cmdInfo) {
	if c.dynProg {
		return
	}
	args := c.argv[1:]
	switch c.prog() {
	case "sed", "gsed":
		for _, a := range args {
			if strings.HasPrefix(a, "--in-place") || (!strings.HasPrefix(a, "--") && isFlagWord(a) && strings.ContainsRune(a, 'i')) {
				c.addUnsafe(a, "sed -i edits files in place")
			}
		}
		for _, a := range args {
			if !isFlagWord(a) && (sedWriteCmd.MatchString(a) || sedSubstWrites(a)) {
				c.addUnsafe("w", "the sed program writes files or runs commands")
				break
			}
		}
	case "sort":
		for _, a := range args {
			if strings.HasPrefix(a, "--output") || (!strings.HasPrefix(a, "--") && isFlagWord(a) && strings.ContainsRune(a, 'o')) {
				c.addUnsafe(a, "sort -o writes a file")
			}
		}
	case "tee":
		c.addUnsafe("tee", "tee writes files")
	case "tree":
		for _, a := range args {
			if a == "-o" || strings.HasPrefix(a, "-o") && !strings.HasPrefix(a, "--") {
				c.addUnsafe(a, "tree -o writes a file")
			}
		}
	case "date":
		for _, a := range args {
			if a == "-s" || strings.HasPrefix(a, "--set") {
				c.addUnsafe(a, "date --set changes the system clock")
			}
		}
	case "git":
		if len(args) > 0 && args[0] == "branch" {
			for _, a := range args[1:] {
				switch {
				case a == "--delete" || a == "--move" || a == "--copy" || a == "--force" || a == "--edit-description" ||
					a == "--unset-upstream" || strings.HasPrefix(a, "--set-upstream-to") || strings.HasPrefix(a, "--track"):
					c.addUnsafe(a, "git branch "+a+" modifies branches")
				case isFlagWord(a) && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "dDmMcCfu"):
					c.addUnsafe(a, "git branch "+a+" modifies branches")
				}
			}
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--output") || strings.HasPrefix(a, "--ext-diff") || strings.HasPrefix(a, "--open-files-in-pager") {
				c.addUnsafe(a, "git "+a+" writes files or runs external programs")
			}
		}
	case "go":
		for _, a := range args {
			name, _, _ := strings.Cut(a, "=")
			switch name {
			case "-exec", "--exec", "-toolexec", "--toolexec", "-vettool", "--vettool", "-overlay", "--overlay", "-modfile", "--modfile":
				c.addUnsafe(name, "go "+name+" runs or loads external programs")
			}
		}
	case "rg":
		for _, a := range args {
			if a == "--pre" || strings.HasPrefix(a, "--pre=") {
				c.addUnsafe("--pre", "rg --pre runs a preprocessor")
			}
		}
	}
	for _, t := range c.outTargets {
		if !isDeviceTarget(t) {
			c.addUnsafe(">", "output is redirected to a file")
			break
		}
	}
	if c.privileged {
		c.addUnsafe(c.wrappers[0], "runs with elevated privileges")
	}
}

func sedSubstWrites(prog string) bool {
	// s/x/y/w file and s/x/y/e: find s commands and inspect their flags.
	for i := 0; i+1 < len(prog); i++ {
		if prog[i] != 's' || (i > 0 && isNameByte(prog[i-1])) {
			continue
		}
		delim := prog[i+1]
		if delim == '\\' || delim == '\n' || isNameByte(delim) || delim == ' ' {
			continue
		}
		j, n := i+2, 0
		for j < len(prog) && n < 2 {
			if prog[j] == '\\' {
				j += 2
				continue
			}
			if prog[j] == delim {
				n++
			}
			j++
		}
		if n < 2 {
			continue
		}
		for j < len(prog) && strings.IndexByte("gpIiMm0123456789", prog[j]) >= 0 {
			j++
		}
		if j < len(prog) && (prog[j] == 'w' || prog[j] == 'e' || prog[j] == 'W') {
			return true
		}
		i = j - 1
	}
	return false
}

func isDeviceTarget(t string) bool {
	l := strings.ToLower(t)
	switch l {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/tty", "nul", "nul:", "con", "$null", "/dev/fd/1", "/dev/fd/2":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// git push semantics

var pushLongForce = [...]string{"force", "force-with-lease", "force-if-includes", "mirror", "delete", "prune"}

// gitForcePush reports whether a git invocation force-pushes, deletes remote
// refs or mirrors, and why.
func gitForcePush(c *cmdInfo) (bool, string) {
	if c.prog() != "git" || c.dynProg {
		return false, ""
	}
	if c.gitForceCfg != "" {
		return true, "git configuration " + c.gitForceCfg + " makes pushes forced"
	}
	if len(c.argv) < 2 {
		return false, ""
	}
	sub := strings.ToLower(c.argv[1])
	if sub != "push" && sub != "send-pack" {
		return false, ""
	}
	return pushArgsForce(c.argv[2:], c.fields[2:])
}

func pushArgsForce(args []string, fs []wfield) (bool, string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if i < len(fs) && fs[i].dyn() && len(fs[i].mask) > 0 && fs[i].mask[0]&mDyn != 0 && fs[i].mask[0]&mAlt == 0 {
			return true, "git push with an argument that cannot be resolved statically (it could be --force or a +refspec)"
		}
		la := strings.ToLower(a)
		switch {
		case la == "--":
			for _, r := range args[i+1:] {
				if refspecForce(r) {
					return true, "refspec " + r + " forces or deletes a remote ref"
				}
			}
			return false, ""
		case strings.HasPrefix(la, "--"):
			name, _, _ := strings.Cut(la[2:], "=")
			if strings.HasPrefix(name, "no-") {
				continue
			}
			if name == "push-option" || name == "repo" || name == "receive-pack" || name == "exec" {
				if !strings.Contains(la, "=") {
					i++
				}
				continue
			}
			for _, f := range pushLongForce {
				if len(name) >= 2 && strings.HasPrefix(f, name) {
					return true, "git push --" + f + " rewrites or deletes remote history"
				}
			}
		case len(a) > 1 && a[0] == '-':
			for k := 1; k < len(a); k++ {
				switch a[k] {
				case 'f', 'F':
					return true, "git push -f rewrites remote history"
				case 'd', 'D':
					return true, "git push -d deletes a remote ref"
				case 'o':
					if k == len(a)-1 {
						i++
					}
					k = len(a)
				}
			}
		default:
			if refspecForce(a) {
				return true, "refspec " + a + " forces or deletes a remote ref"
			}
		}
	}
	return false, ""
}

func refspecForce(r string) bool {
	return (strings.HasPrefix(r, "+") && len(r) > 1) || (strings.HasPrefix(r, ":") && len(r) > 1 && r != "::")
}

// streamForcePush applies the push analyzer to a conservative token stream.
func streamForcePush(toks []string, an *analyzer) (bool, string) {
	for i, t := range toks {
		if an.norm(t) != "git" {
			continue
		}
		end := i + 1 + 256
		if end > len(toks) {
			end = len(toks)
		}
		for j := i + 1; j < end; j++ {
			l := strings.ToLower(toks[j])
			if l == "push" || l == "send-pack" {
				if ok, why := pushArgsForce(toks[j+1:end], nil); ok {
					return true, why
				}
				break
			}
		}
	}
	return false, ""
}
