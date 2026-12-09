package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
	"github.com/amemiya02/agy-x/internal/lazyre"
	"github.com/amemiya02/agy-x/internal/paths"
	"github.com/amemiya02/agy-x/internal/textutil"
)

// Failure kinds.
const (
	KindFSWrite = "fs_write"
	KindFSRead  = "fs_read"
	KindNetwork = "network"
	KindUnknown = "unknown"
)

// Failure describes a sandbox-caused command failure.
type Failure struct {
	Kind   string // fs_write | fs_read | network | unknown
	Detail string // offending path or host when known
}

// Classify inspects a failed run (exit != 0) and reports whether the failure
// was likely caused by the sandbox.
//
// File-system failures count only when the error names a path that the
// sandbox protects (DenyRead, ReadOnly, outside the writable roots or any path
// in read-only mode) and that the current user could otherwise write, using
// the error vocabulary of the platform mechanism (EPERM for Seatbelt; EACCES,
// EROFS or EPERM on Linux; access-denied messages on Windows). Network
// failures count only when the profile has no network access and the
// mechanism isolates the network. Anything else (compiler errors, failing
// tests, real permission problems) is not a sandbox failure.
func Classify(spec Spec, exitCode int, stderrTail []byte) (Failure, bool) {
	return classify(classifyEnv{
		goos:        runtime.GOOS,
		netIsolated: networkIsolatedHere(),
		canWrite:    userCanWrite,
		exists:      pathExists,
	}, spec, exitCode, stderrTail)
}

type classifyEnv struct {
	goos        string
	netIsolated bool
	// canWrite reports whether the current user could write p (or create it)
	// without the sandbox.
	canWrite func(p string) bool
	// exists reports whether p exists outside the sandbox.
	exists func(p string) bool
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func classify(env classifyEnv, spec Spec, exitCode int, tail []byte) (Failure, bool) {
	if exitCode == 0 || len(tail) == 0 {
		return Failure{}, false
	}
	switch spec.Mode {
	case config.SandboxReadOnly, config.SandboxWorkspaceWrite:
	default:
		return Failure{}, false
	}
	lines := strings.Split(textutil.StripANSI(string(tail)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(strings.TrimRight(lines[i], "\r"))
		if line == "" || len(line) > 8192 {
			continue
		}
		if f, ok := classifyLine(env, spec, line); ok {
			return f, true
		}
	}
	// Some tools split a denied file operation across lines: cargo names the
	// path on one line and prints "Operation not permitted (os error 1)" on
	// a later one. Join a denial-only line to the nearest earlier line (up to
	// four back) that names an absolute path, and classify the pair.
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(strings.TrimRight(lines[i], "\r"))
		if line == "" || len(line) > 8192 || !splitDenialRE.MatchString(line) || absPathTokenRE.MatchString(line) {
			continue
		}
		for j := i - 1; j >= 0 && j >= i-4; j-- {
			if m := absPathTokenRE.FindStringSubmatch(lines[j]); m != nil {
				if f, ok := classifyLine(env, spec, m[1]+": "+line); ok {
					return f, true
				}
				break
			}
		}
	}
	return Failure{}, false
}

var (
	// splitDenialRE matches the error half of a denial split across lines.
	splitDenialRE = lazyre.New(`(?i)operation not permitted|permission denied|read-only file system|access is denied|\beperm\b|\beacces\b|\berofs\b`)
	// absPathTokenRE finds an absolute path token in a line.
	absPathTokenRE = lazyre.New(`(?:^|[\s'"(:=])(/[^\s'"():]+|[A-Za-z]:\\[^\s'"():]+)`)
)

func classifyLine(env classifyEnv, spec Spec, line string) (Failure, bool) {
	lower := strings.ToLower(line)
	if !spec.Network && env.netIsolated {
		if host, ok := dnsFailure(line, lower); ok {
			return Failure{Kind: KindNetwork, Detail: host}, true
		}
		if target, ok := connectFailure(env.goos, line, lower); ok {
			return Failure{Kind: KindNetwork, Detail: target}, true
		}
	}
	if !fsDenial(env.goos, lower) {
		return hiddenPathFailure(env, spec, line, lower)
	}
	for _, p := range candidatePaths(line, spec.cwdOrPrimary()) {
		if isDevicePath(p) {
			continue
		}
		if withinAny(spec.DenyRead, p) {
			return Failure{Kind: KindFSRead, Detail: p}, true
		}
		if spec.Mode == config.SandboxWorkspaceWrite && withinAny(spec.ReadOnly, p) && withinAny(spec.WritableRoots, p) {
			return Failure{Kind: KindFSWrite, Detail: p}, true
		}
		writableInSandbox := spec.Mode == config.SandboxWorkspaceWrite && withinAny(spec.WritableRoots, p)
		if !writableInSandbox && env.canWrite != nil && env.canWrite(p) {
			return Failure{Kind: KindFSWrite, Detail: p}, true
		}
	}
	return Failure{}, false
}

// hiddenPathFailure recognises reads of DenyRead paths under bubblewrap,
// which hides them behind an empty tmpfs: the command sees "No such file or
// directory" for a path that exists outside the sandbox.
func hiddenPathFailure(env classifyEnv, spec Spec, line, lower string) (Failure, bool) {
	if env.goos != "linux" || len(spec.DenyRead) == 0 || env.exists == nil || !strings.Contains(lower, "no such file or directory") {
		return Failure{}, false
	}
	for _, p := range candidatePaths(line, spec.cwdOrPrimary()) {
		if withinAny(spec.DenyRead, p) && env.exists(p) {
			return Failure{Kind: KindFSRead, Detail: p}, true
		}
	}
	return Failure{}, false
}

// fsDenial reports whether the line carries the error vocabulary the platform
// mechanism produces for a denied file operation.
func fsDenial(goos, lower string) bool {
	var words []string
	switch goos {
	case "darwin":
		// Seatbelt denials surface as EPERM; EACCES is an ordinary permission error.
		words = []string{"operation not permitted", "eperm"}
	case "linux":
		words = []string{"permission denied", "eacces", "read-only file system", "erofs", "operation not permitted", "eperm"}
	case "windows":
		words = []string{"access is denied", "access to the path", "unauthorizedaccess", "permission denied", "operation not permitted", "eperm", "eacces"}
	default:
		words = []string{"permission denied", "operation not permitted", "read-only file system"}
	}
	for _, w := range words {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

var dnsPhrases = []string{
	"could not resolve host",
	"nodename nor servname provided",
	"temporary failure in name resolution",
	"name or service not known",
	"no address associated with hostname",
	"getaddrinfo enotfound",
	"getaddrinfo eai_again",
	"getaddrinfo eai_noname",
	"dial tcp: lookup ",
	"dial udp: lookup ",
	": no such host",
	"unable to resolve host address",
	"failed to resolve '",
	"nameresolutionerror",
	"resolving timed out",
}

var dnsHostRes = []*lazyre.Regexp{
	lazyre.New(`(?i)could not resolve host(?:name)?:?\s+['"]?([^\s'":,]+)`),
	lazyre.New(`(?i)getaddrinfo (?:enotfound|eai_again|eai_noname)\s+([^\s'",]+)`),
	lazyre.New(`(?i)lookup ([^\s:]+)(?: on \S+)?:`),
	lazyre.New(`(?i)failed to resolve '([^']+)'`),
	lazyre.New(`(?i)unable to resolve host address [‘'"]?([^’'"\s]+)`),
	lazyre.New(`(?i)https?://([^/\s'"]+)`),
}

func dnsFailure(line, lower string) (string, bool) {
	hit := false
	for _, p := range dnsPhrases {
		if strings.Contains(lower, p) {
			hit = true
			break
		}
	}
	if !hit {
		return "", false
	}
	for _, re := range dnsHostRes {
		if m := re.FindStringSubmatch(line); m != nil {
			return strings.TrimRight(m[1], ".:"), true
		}
	}
	return "dns", true
}

var connectPhrases = []string{
	"network is unreachable",
	"enetunreach",
	"connect: operation not permitted",
	"connect: permission denied",
	"connect eperm",
	"connect eacces",
	"socket: operation not permitted",
	"failed to connect",
	"couldn't connect to server",
	"failed to establish a new connection",
}

// connectNeedsContext are EPERM/EACCES phrasings that only count as network
// failures when the same line talks about a connection.
var connectContext = []string{"connect", "urlopen error", "socket", "connection"}

var connectTargetRes = []*lazyre.Regexp{
	lazyre.New(`(?i)failed to connect to (\S+) port (\d+)`),
	lazyre.New(`(?i)connect to host (\S+) port (\d+)`),
	lazyre.New(`(?i)dial (?:tcp|tcp4|tcp6|udp|unix) ([^\s:]+(?::\d+)?)`),
	lazyre.New(`(?i)connect (?:eperm|eacces|enetunreach|econnrefused) (\S+)`),
	lazyre.New(`(?i)https?://([^/\s'"]+)`),
	lazyre.New(`(?i)host='([^']+)'`),
}

func connectFailure(goos, line, lower string) (string, bool) {
	hit := false
	for _, p := range connectPhrases {
		if strings.Contains(lower, p) {
			hit = true
			break
		}
	}
	if !hit && (strings.Contains(lower, "operation not permitted") || strings.Contains(lower, "permission denied")) {
		for _, c := range connectContext {
			if strings.Contains(lower, c) {
				hit = true
				break
			}
		}
	}
	if !hit {
		return "", false
	}
	for _, re := range connectTargetRes {
		if m := re.FindStringSubmatch(line); m != nil {
			if len(m) > 2 && m[2] != "" {
				return m[1] + ":" + m[2], true
			}
			return strings.TrimRight(m[1], ".:,"), true
		}
	}
	return "network", true
}

var (
	quotedRe = lazyre.New("'([^'\\n]+)'|\"([^\"\\n]+)\"|‘([^’\\n]+)’|“([^”\\n]+)”|`([^`\\n]+)`")
	opWords  = map[string]bool{
		"open": true, "openat": true, "mkdir": true, "mkdirat": true, "remove": true, "unlink": true,
		"unlinkat": true, "rename": true, "renameat": true, "chmod": true, "chown": true, "create": true,
		"creat": true, "symlink": true, "link": true, "write": true, "truncate": true, "stat": true,
		"lstat": true, "utime": true, "utimes": true, "rmdir": true, "copyfile": true, "scandir": true,
	}
)

// candidatePaths extracts path-like strings from an error line and resolves
// them against cwd.
func candidatePaths(line, cwd string) []string {
	var raw []string
	for _, m := range quotedRe.FindAllStringSubmatch(line, -1) {
		for _, g := range m[1:] {
			if g != "" {
				raw = append(raw, g)
			}
		}
	}
	// "prog: path: Operation not permitted", "zsh: operation not permitted: path",
	// "open path: operation not permitted".
	segs := strings.Split(line, ": ")
	for i, s := range segs {
		s = strings.TrimSpace(s)
		if s == "" || !segmentDenial(strings.ToLower(s)) {
			continue
		}
		if i > 0 {
			prev := strings.TrimSpace(segs[i-1])
			if f := strings.Fields(prev); len(f) == 2 && opWords[strings.ToLower(f[0])] {
				raw = append(raw, f[1])
			} else if !strings.ContainsAny(prev, " \t") || strings.HasPrefix(prev, "/") {
				raw = append(raw, prev)
			}
		}
		if i+1 < len(segs) {
			raw = append(raw, strings.TrimSpace(segs[i+1]))
		}
	}
	for _, f := range strings.Fields(line) {
		f = strings.Trim(f, ":,;()[]<>{}'\"`‘’“”")
		if strings.HasPrefix(f, "/") || strings.HasPrefix(f, "~/") || strings.HasPrefix(f, "./") || strings.HasPrefix(f, "../") || windowsAbsRe.MatchString(f) {
			raw = append(raw, f)
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range raw {
		r = strings.TrimSpace(strings.TrimRight(r, ":,;."))
		if r == "" || len(r) > 4096 || strings.ContainsAny(r, "\x00\n") {
			continue
		}
		if strings.HasPrefix(r, "http://") || strings.HasPrefix(r, "https://") {
			continue
		}
		p := paths.ExpandHome(r)
		if !filepath.IsAbs(p) {
			if cwd == "" {
				continue
			}
			p = filepath.Join(cwd, p)
		}
		p = canonicalLoose(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

var windowsAbsRe = lazyre.New(`^[A-Za-z]:[\\/]`)

// denialWords is the denial vocabulary of every platform. candidatePaths uses
// it only to find the segment of a line (already accepted by fsDenial) that
// carries the error, so its neighbours can be read as the path.
var denialWords = []string{
	"operation not permitted", "permission denied", "read-only file system", "access is denied",
	"eperm", "eacces", "erofs",
}

func segmentDenial(lower string) bool {
	for _, w := range denialWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

func isDevicePath(p string) bool {
	return p == "/dev" || strings.HasPrefix(p, "/dev/") || strings.HasPrefix(p, `\\.\`)
}
