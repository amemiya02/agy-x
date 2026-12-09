package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
)

// landlockPolicy is what the `sbx --landlock-exec` helper enforces before it
// execs the command. It travels as one base64(JSON) argument.
type landlockPolicy struct {
	// ReadWrite are directories (or files) granted full file-system access;
	// everything else is read/execute only.
	ReadWrite []string `json:"rw,omitempty"`
	// Network leaves TCP/UDP unrestricted; otherwise every network right the
	// kernel can restrict is denied.
	Network bool `json:"net"`
	// UnixDirs are directories whose pathname unix sockets may be connected
	// to (when the kernel supports LANDLOCK_ACCESS_FS_RESOLVE_UNIX).
	UnixDirs []string `json:"unix,omitempty"`
	// ScopeOnly restricts only IPC scope (abstract unix sockets and signals
	// across the sandbox boundary). Used inside bubblewrap, which already
	// confines the file system.
	ScopeOnly bool `json:"scope_only,omitempty"`
}

// landlockSupport is what the running kernel accepts, discovered by creating
// trial rulesets (not inferred from the ABI number).
type landlockSupport struct {
	ABI    int
	FS     uint64
	Net    uint64
	Scoped uint64
}

// Landlock access rights (include/uapi/linux/landlock.h).
const (
	llExecute     = 1 << 0
	llWriteFile   = 1 << 1
	llReadFile    = 1 << 2
	llReadDir     = 1 << 3
	llRemoveDir   = 1 << 4
	llRemoveFile  = 1 << 5
	llMakeChar    = 1 << 6
	llMakeDir     = 1 << 7
	llMakeReg     = 1 << 8
	llMakeSock    = 1 << 9
	llMakeFifo    = 1 << 10
	llMakeBlock   = 1 << 11
	llMakeSym     = 1 << 12
	llRefer       = 1 << 13
	llTruncate    = 1 << 14
	llIoctlDev    = 1 << 15
	llResolveUnix = 1 << 16

	llNetBindTCP        = 1 << 0
	llNetConnectTCP     = 1 << 1
	llNetBindUDP        = 1 << 2
	llNetConnectSendUDP = 1 << 3

	llScopeAbstractUnix = 1 << 0
	llScopeSignal       = 1 << 1

	// llFSBase are the rights of Landlock ABI 1; every kernel with Landlock
	// supports them.
	llFSBase = 1<<13 - 1
	// llFSOptional are probed one by one.
	llFSOptional  = llRefer | llTruncate | llIoctlDev | llResolveUnix
	llNetOptional = llNetBindTCP | llNetConnectTCP | llNetBindUDP | llNetConnectSendUDP
	llScopeKnown  = llScopeAbstractUnix | llScopeSignal

	llRead = llExecute | llReadFile | llReadDir
	// llFileRights are the rights that apply to non-directory files.
	llFileRights = llExecute | llWriteFile | llReadFile | llTruncate | llIoctlDev
	llDevice     = llReadFile | llWriteFile | llTruncate | llIoctlDev
)

// landlockDeviceFiles are always writable devices.
var landlockDeviceFiles = []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/tty", "/dev/ptmx"}

// landlockDeviceDirs hold pseudo-terminals and POSIX shared memory.
var landlockDeviceDirs = []string{"/dev/pts", "/dev/shm"}

// landlockPolicyFor derives the helper policy from spec.
func landlockPolicyFor(spec Spec, sshAuthSock string) landlockPolicy {
	p := landlockPolicy{Network: spec.Network}
	if spec.Mode != config.SandboxReadOnly {
		for _, r := range spec.WritableRoots {
			if _, err := os.Stat(r); err == nil {
				p.ReadWrite = append(p.ReadWrite, r)
			}
		}
	}
	// The name-service cache only answers lookups; the resolver and
	// ssh-agent sockets are needed only with network access.
	p.UnixDirs = []string{"/run/nscd", "/var/run/nscd"}
	if spec.Network {
		p.UnixDirs = append(p.UnixDirs, "/run/systemd/resolve")
		if sshAuthSock != "" && filepath.IsAbs(sshAuthSock) {
			p.UnixDirs = append(p.UnixDirs, filepath.Dir(filepath.Clean(sshAuthSock)))
		}
	}
	return p
}

func (p landlockPolicy) encode() string {
	b, err := json.Marshal(p)
	if err != nil {
		// Strings and bools always marshal.
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeLandlockPolicy(s string) (landlockPolicy, error) {
	var p landlockPolicy
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return p, fmt.Errorf("landlock policy: %w", err)
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("landlock policy: %w", err)
	}
	for _, group := range [][]string{p.ReadWrite, p.UnixDirs} {
		for _, d := range group {
			if !filepath.IsAbs(d) || strings.ContainsRune(d, 0) {
				return p, fmt.Errorf("landlock policy: invalid path %q", d)
			}
		}
	}
	return p, nil
}

// landlockRuleset is the ruleset the helper installs.
type landlockRuleset struct {
	HandledFS, HandledNet, Scoped uint64
	Rules                         []landlockRule
}

type landlockRule struct {
	Path   string
	Access uint64
}

// landlockRulesetFor computes the ruleset for policy p on a kernel with sup.
// stat reports existence and directory-ness of rule paths (rules need an open
// file descriptor, so missing paths are skipped).
func landlockRulesetFor(p landlockPolicy, sup landlockSupport, stat statFunc) landlockRuleset {
	if stat == nil {
		stat = osStat
	}
	rs := landlockRuleset{Scoped: sup.Scoped & llScopeKnown}
	if p.ScopeOnly {
		return rs
	}
	rs.HandledFS = sup.FS
	if !p.Network {
		rs.HandledNet = sup.Net & llNetOptional
	}
	add := func(path string, access uint64) {
		ok, dir := stat(path)
		if !ok {
			return
		}
		access &= rs.HandledFS
		if !dir {
			access &= llFileRights
		}
		if access != 0 {
			rs.Rules = append(rs.Rules, landlockRule{Path: path, Access: access})
		}
	}
	add("/", llRead)
	readWrite := rs.HandledFS &^ (llIoctlDev | llResolveUnix)
	for _, d := range p.ReadWrite {
		add(d, readWrite)
	}
	for _, d := range landlockDeviceFiles {
		add(d, llDevice)
	}
	for _, d := range landlockDeviceDirs {
		add(d, llRead|llDevice|llMakeReg|llRemoveFile)
	}
	if rs.HandledFS&llResolveUnix != 0 {
		for _, d := range p.UnixDirs {
			if ok, dir := stat(d); ok && dir {
				add(d, llRead|llResolveUnix)
			}
		}
	}
	return rs
}

// landlockSummary describes sup for Capabilities.Detail.
func landlockSummary(sup landlockSupport) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Landlock ABI %d", sup.ABI))
	tcp := sup.Net&(llNetBindTCP|llNetConnectTCP) == llNetBindTCP|llNetConnectTCP
	udp := sup.Net&(llNetBindUDP|llNetConnectSendUDP) == llNetBindUDP|llNetConnectSendUDP
	switch {
	case tcp && udp:
		parts = append(parts, "TCP and UDP restricted without network")
	case tcp:
		parts = append(parts, "TCP restricted without network; UDP (including DNS) is not")
	default:
		parts = append(parts, "network not restricted (kernel lacks Landlock network rights)")
	}
	if sup.FS&llResolveUnix != 0 {
		parts = append(parts, "pathname unix sockets restricted")
	} else {
		parts = append(parts, "pathname unix sockets not restricted")
	}
	if sup.Scoped&llScopeKnown == llScopeKnown {
		parts = append(parts, "signals and abstract unix sockets scoped")
	}
	parts = append(parts, "deny_read and read-only subpaths of writable roots are not enforced")
	return strings.Join(parts, "; ")
}
