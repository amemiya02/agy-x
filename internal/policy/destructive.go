package policy

import (
	"path/filepath"
	"strings"

	"github.com/amemiya02/agy-x/internal/protocol"
)

var deleteProgs = set("rm", "remove-item", "ri", "del", "erase", "rd", "rmdir", "trash", "trash-put", "srm", "unlink", "gio")

var moveProgs = set("mv", "move", "move-item", "mi", "rename-item", "ren", "rename", "rni")

var diskFormatProgs = set("mke2fs", "mkswap", "wipefs", "newfs", "format-volume", "clear-disk", "initialize-disk",
	"remove-partition", "stop-computer", "restart-computer", "killall5", "mkntfs", "mkdosfs", "mkexfatfs", "mkfat")

// recursiveFlag reports whether args request recursion in any dialect:
// -r/-R clusters, --recursive, PowerShell -Recurse (and abbreviations),
// cmd.exe /s.
func recursiveFlag(args []string, allowR bool) bool {
	for _, a := range args {
		l := strings.ToLower(a)
		switch {
		case l == "--recursive" || l == "--recurse":
			return true
		case l == "/s":
			return true
		case strings.HasPrefix(l, "--"):
		case len(l) >= 2 && l[0] == '-' && strings.HasPrefix("-recurse", strings.SplitN(l, ":", 2)[0]):
			return true
		case len(a) >= 2 && a[0] == '-' && allLetters(a[1:]):
			if strings.ContainsRune(a[1:], 'R') || (allowR && strings.ContainsRune(a[1:], 'r')) {
				return true
			}
		}
	}
	return false
}

func allLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return s != ""
}

// positional returns the non-flag fields (PowerShell parameter values are
// kept; they are tested conservatively).
func positionalFields(c *cmdInfo) []wfield {
	fs := c.fields[1:]
	winFlags := c.dialect != dialectPOSIX || winStyleProgs[c.prog()]
	var out []wfield
	afterDD := false
	for _, f := range fs {
		if !afterDD && f.s == "--" {
			afterDD = true
			continue
		}
		if !afterDD && isFlagWord(f.s) {
			continue
		}
		if !afterDD && winFlags && len(f.s) == 2 && f.s[0] == '/' && (isNameByte(f.s[1]) || f.s[1] == '?') {
			continue
		}
		out = append(out, f)
	}
	return out
}

// winStyleProgs take cmd.exe style /x switches.
var winStyleProgs = set("rd", "del", "erase", "icacls", "takeown", "format", "move", "ren", "xcopy", "robocopy", "attrib")

// winCritical reports drive roots and top-level Windows directories in a
// Windows path spelled on any platform (C:, C:\, C:\Windows, D:/Users).
func winCritical(v string) bool {
	if len(v) < 2 || v[1] != ':' || !((v[0] >= 'a' && v[0] <= 'z') || (v[0] >= 'A' && v[0] <= 'Z')) {
		return false
	}
	comps := strings.FieldsFunc(v[2:], func(r rune) bool { return r == '/' || r == '\\' })
	if len(comps) <= 1 {
		return true
	}
	if len(comps) == 2 {
		switch strings.ToLower(comps[0]) {
		case "windows", "program files", "program files (x86)", "programdata", "users":
			return true
		}
	}
	return false
}

type critHit struct {
	path    string
	dynamic bool
}

// criticalOperand reports whether an operand names a critical location.
// For dynamic operands the worst case (unset variables expand to "") is
// tested and reported as dynamic.
func (ev *evaluation) criticalOperand(f wfield) (critHit, bool) {
	home := ev.pc.home
	test := func(v string, dyn bool, glob bool) (critHit, bool) {
		if v == "" {
			return critHit{}, false
		}
		if winCritical(strings.TrimRight(v, "*?")) {
			return critHit{path: v, dynamic: dyn}, true
		}
		for _, c := range ev.cwds {
			abs := cleanAbs(c, v, home)
			if abs == "" {
				continue
			}
			if glob {
				dir, last := filepath.Split(abs)
				if !hasGlobChars(dir) {
					if isCriticalPath(filepath.Clean(dir), home) || filepath.Clean(dir) == filepath.Clean(home) {
						return critHit{path: abs, dynamic: dyn}, true
					}
					_ = last
				}
				for _, m := range expandGlobOperand(abs) {
					if isCriticalPath(m, home) {
						return critHit{path: m, dynamic: dyn}, true
					}
				}
			} else if isCriticalPath(abs, home) {
				return critHit{path: abs, dynamic: dyn}, true
			}
			if filepath.IsAbs(v) {
				break
			}
		}
		return critHit{}, false
	}
	if h, ok := test(f.s, false, f.hasGlob()); ok && !f.dyn() {
		return h, true
	}
	if f.dyn() {
		w := f.worst()
		if h, ok := test(w, true, f.hasGlob() || strings.ContainsAny(w, "*?[")); ok {
			return h, true
		}
		// A fully unknown operand followed by a path: "$X/" -> "/".
		if strings.HasPrefix(f.pattern(), "*/") || f.pattern() == "*" && strings.HasSuffix(f.s, "/") {
			return critHit{path: "/", dynamic: true}, true
		}
	}
	return critHit{}, false
}

// destructive implements the managed.destructive-system semantics.
func (ev *evaluation) destructive() (string, string) {
	a := ev.a
	if a.forkBomb {
		return protocol.DecisionDeny, "a fork bomb exhausts the system's processes"
	}
	for _, o := range a.outs {
		if isBlockDevice(o.f.s) {
			return protocol.DecisionDeny, "output is redirected onto disk device " + o.f.s
		}
	}
	soft := ""
	for _, c := range a.cmds {
		if c.dynProg {
			continue
		}
		d, why := ev.destructiveCmd(c)
		switch d {
		case protocol.DecisionDeny:
			return d, why
		case protocol.DecisionForceAsk:
			if soft == "" {
				soft = why
			}
		}
	}
	if soft != "" {
		return protocol.DecisionForceAsk, soft
	}
	return "", ""
}

func (ev *evaluation) destructiveCmd(c *cmdInfo) (string, string) {
	prog := c.prog()
	args := c.argv[1:]
	fs := c.fields[1:]
	hit := func(h critHit, what string) (string, string) {
		if h.dynamic {
			return protocol.DecisionForceAsk, what + " " + h.path + " if its variables are empty or unset"
		}
		return protocol.DecisionDeny, what + " " + h.path
	}
	switch {
	case deleteProgs[prog]:
		for _, a := range args {
			if strings.EqualFold(a, "--no-preserve-root") {
				return protocol.DecisionDeny, "rm --no-preserve-root disables the protection of /"
			}
		}
		if !recursiveFlag(args, true) && prog != "rd" && prog != "rmdir" {
			return "", ""
		}
		if (prog == "rd" || prog == "rmdir") && !recursiveFlag(args, true) {
			return "", ""
		}
		for _, f := range positionalFields(c) {
			if h, ok := ev.criticalOperand(f); ok {
				return hit(h, "recursively deletes")
			}
		}
	case prog == "mkfs" || strings.HasPrefix(prog, "mkfs.") || strings.HasPrefix(prog, "newfs_") || diskFormatProgs[prog]:
		return protocol.DecisionDeny, prog + " formats or wipes a disk, or shuts the machine down"
	case prog == "format":
		for _, a := range args {
			if len(a) == 2 && a[1] == ':' {
				return protocol.DecisionDeny, "format " + a + " erases a volume"
			}
		}
	case prog == "diskutil":
		for _, a := range args {
			l := strings.ToLower(a)
			if strings.HasPrefix(l, "erase") || strings.HasPrefix(l, "zero") || strings.HasPrefix(l, "secureerase") ||
				strings.HasPrefix(l, "partitiondisk") || strings.HasPrefix(l, "reformat") || l == "deletecontainer" || l == "deletevolume" {
				return protocol.DecisionDeny, "diskutil " + a + " erases a disk"
			}
		}
	case prog == "dd":
		for _, a := range args {
			if strings.HasPrefix(a, "of=") && isBlockDevice(a[3:]) {
				return protocol.DecisionDeny, "dd writes directly onto disk device " + a[3:]
			}
		}
	case prog == "shred" || prog == "wipe" || prog == "blkdiscard" || prog == "sgdisk" || prog == "sfdisk":
		for _, a := range args {
			if isBlockDevice(a) || strings.HasPrefix(a, "--zap") {
				return protocol.DecisionDeny, prog + " destroys data on disk device " + a
			}
		}
	case prog == "chmod" || prog == "chown" || prog == "chgrp" || prog == "chattr" || prog == "setfacl" || prog == "icacls" || prog == "takeown":
		if !recursiveFlag(args, prog == "chattr") && !(prog == "icacls" || prog == "takeown") {
			return "", ""
		}
		if prog == "icacls" || prog == "takeown" {
			hasT := false
			for _, a := range args {
				if strings.EqualFold(a, "/t") || strings.EqualFold(a, "/r") {
					hasT = true
				}
			}
			if !hasT {
				return "", ""
			}
		}
		for _, f := range positionalFields(c) {
			if h, ok := ev.criticalOperand(f); ok {
				return hit(h, prog+" recursively changes")
			}
		}
	case moveProgs[prog]:
		pos := positionalFields(c)
		if len(pos) > 1 {
			pos = pos[:len(pos)-1]
		}
		for _, f := range pos {
			if h, ok := ev.criticalOperand(f); ok {
				return hit(h, "moves away")
			}
		}
	case prog == "kill":
		for i, a := range args {
			if a == "-1" && (i > 0 || len(args) == 1) {
				return protocol.DecisionDeny, "kill -1 signals every process of the user"
			}
		}
	case prog == "systemctl" || prog == "loginctl":
		for _, a := range args {
			switch strings.ToLower(a) {
			case "poweroff", "reboot", "halt", "kexec", "emergency", "rescue", "soft-reboot":
				return protocol.DecisionDeny, prog + " " + a + " stops or restarts the machine"
			}
		}
	case prog == "telinit":
		for _, a := range args {
			if a == "0" || a == "6" {
				return protocol.DecisionDeny, "telinit " + a + " stops or restarts the machine"
			}
		}
	case prog == "find":
		del := false
		for _, a := range args {
			if a == "-delete" {
				del = true
			}
		}
		if !del {
			return "", ""
		}
		for _, f := range fs {
			if isFlagWord(f.s) || f.s == "(" || f.s == "!" {
				break
			}
			if h, ok := ev.criticalOperand(f); ok {
				return hit(h, "find -delete removes everything under")
			}
		}
	case prog == "rsync":
		del := false
		for _, a := range args {
			if strings.HasPrefix(a, "--delete") || a == "--remove-source-files" {
				del = true
			}
		}
		pos := positionalFields(c)
		if del && len(pos) > 0 {
			if h, ok := ev.criticalOperand(pos[len(pos)-1]); ok {
				return hit(h, "rsync --delete replaces the contents of")
			}
		}
	}
	return "", ""
}

// selfTamper implements the semantic part of managed.agy-x-tamper: deleting
// or moving a directory that contains agy-x's own state, and git clean
// runs that would remove the ignored .agy-x directory. Hits that depend on
// unresolved variables, or find -delete runs restricted by name filters,
// are reported as force_ask instead of deny.
func (ev *evaluation) selfTamper() (string, string) {
	prot := ev.pc.protectedDirs()
	if len(prot) == 0 {
		return "", ""
	}
	// containsProt reports whether the operand is (an ancestor of) a
	// protected directory; dyn reports that only the worst-case expansion is.
	containsProt := func(f wfield) (p string, dyn bool, ok bool) {
		type cand struct {
			v   string
			dyn bool
		}
		vals := []cand{{f.s, false}}
		if f.dyn() {
			vals = []cand{{f.s, true}, {f.worst(), true}}
		}
		for _, v := range vals {
			if v.v == "" {
				continue
			}
			for _, c := range ev.cwds {
				abs := cleanAbs(c, v.v, ev.pc.home)
				if abs == "" {
					continue
				}
				cands := []string{abs}
				if f.hasGlob() {
					cands = expandGlobOperand(abs)
				}
				for _, cnd := range cands {
					cp := ev.pc.canonRaw(cnd, cnd)
					for _, pr := range prot {
						if withinCI(cp.lex, pr) || (cp.ok && withinCI(cp.res, pr)) {
							return pr, v.dyn, true
						}
					}
				}
				if filepath.IsAbs(v.v) {
					break
				}
			}
		}
		return "", false, false
	}
	soft := ""
	for _, c := range ev.a.cmds {
		if c.dynProg {
			continue
		}
		prog := c.prog()
		switch {
		case deleteProgs[prog] || moveProgs[prog] || prog == "shred":
			pos := positionalFields(c)
			if moveProgs[prog] && len(pos) > 1 {
				pos = pos[:len(pos)-1]
			}
			for _, f := range pos {
				if p, dyn, ok := containsProt(f); ok {
					why := prog + " " + f.s + " would remove agy-x state at " + p
					if !dyn {
						return protocol.DecisionDeny, why
					}
					if soft == "" {
						soft = why + " if its variables are empty or unset"
					}
				}
			}
		case prog == "find" && containsStr(c.argv[1:], "-delete"):
			filtered := false
			for _, a := range c.argv[1:] {
				switch a {
				case "-name", "-iname", "-path", "-ipath", "-regex", "-iregex", "-wholename", "-iwholename", "-newer", "-mtime", "-mmin", "-size", "-empty", "-user", "-perm":
					filtered = true
				}
			}
			for _, f := range c.fields[1:] {
				if isFlagWord(f.s) || f.s == "(" || f.s == "!" {
					break
				}
				if p, dyn, ok := containsProt(f); ok {
					why := "find -delete under " + f.s + " can remove agy-x state at " + p
					if !dyn && !filtered {
						return protocol.DecisionDeny, why
					}
					if soft == "" {
						soft = why
					}
				}
			}
		case prog == "git" && len(c.argv) > 1 && c.argv[1] == "clean":
			if why := ev.gitCleanTamper(c, func(f wfield) (string, bool) {
				p, _, ok := containsProt(f)
				return p, ok
			}); why != "" {
				return protocol.DecisionDeny, why
			}
		}
	}
	if soft != "" {
		return protocol.DecisionForceAsk, soft
	}
	return "", ""
}

func (ev *evaluation) gitCleanTamper(c *cmdInfo, containsProt func(wfield) (string, bool)) string {
	args := c.fields[2:]
	var flags strings.Builder
	excluded := false
	dry := false
	var pathspecs []wfield
	for i := 0; i < len(args); i++ {
		a := args[i].s
		switch {
		case a == "--":
			pathspecs = append(pathspecs, args[i+1:]...)
			i = len(args)
		case a == "-e" || a == "--exclude":
			if i+1 < len(args) && strings.Contains(args[i+1].s, ".agy-x") {
				excluded = true
			}
			i++
		case strings.HasPrefix(a, "--exclude="):
			if strings.Contains(a, ".agy-x") {
				excluded = true
			}
		case a == "--dry-run":
			dry = true
		case strings.HasPrefix(a, "--"):
		case isFlagWord(a):
			if strings.HasPrefix(a, "-e") && len(a) > 2 {
				if strings.Contains(a, ".agy-x") {
					excluded = true
				}
				continue
			}
			flags.WriteString(a[1:])
		default:
			pathspecs = append(pathspecs, args[i])
		}
	}
	fl := flags.String()
	if dry || strings.ContainsRune(fl, 'n') || excluded {
		return ""
	}
	if !strings.ContainsAny(fl, "xX") || !strings.ContainsRune(fl, 'd') {
		return ""
	}
	if len(pathspecs) > 0 {
		for _, f := range pathspecs {
			if p, ok := containsProt(f); ok {
				return "git clean -x would remove agy-x state at " + p
			}
		}
		return ""
	}
	return "git clean -d -x removes ignored directories, including agy-x's .agy-x state"
}
