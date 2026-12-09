package sandbox

import (
	"fmt"
	"strings"

	"github.com/amemiya02/agy-x/internal/config"
)

// seatbeltPolicy is a generated SBPL profile plus the -D parameters it
// references. The profile text is built from constants only; every path is
// passed as a parameter so no user-controlled byte is ever parsed as SBPL.
type seatbeltPolicy struct {
	Profile string
	Params  []string // KEY=VALUE, in reference order
}

// seatbeltOptions carries host facts that are not part of the Spec.
type seatbeltOptions struct {
	// DenySockets are directories or socket paths whose unix-domain sockets
	// must never be reachable (agy-x daemon, DenyRead paths, ...).
	DenySockets []string
	// Pins are existing directories that must not be renamed or deleted
	// (ancestors of ReadOnly subpaths inside writable roots).
	Pins []string
}

// seatbeltBaseServices are the mach services common toolchains need: user and
// group lookups, notifications, logging, per-user temp/cache directory
// discovery (confstr), preferences, file-system events and configuration
// reads. Services that launch or script other applications (LaunchServices
// launch/modify, AppleEvents, pasteboard, window server) are deliberately
// absent.
var seatbeltBaseServices = []string{
	"com.apple.system.opendirectoryd.libinfo",
	"com.apple.system.opendirectoryd.membership",
	"com.apple.system.DirectoryService.libinfo_v1",
	"com.apple.system.DirectoryService.membership_v1",
	"com.apple.system.notification_center",
	"com.apple.system.logger",
	"com.apple.logd",
	"com.apple.logd.events",
	"com.apple.diagnosticd",
	"com.apple.bsd.dirhelper",
	"com.apple.cfprefsd.daemon",
	"com.apple.cfprefsd.agent",
	"com.apple.FSEvents",
	"com.apple.SystemConfiguration.configd",
	"com.apple.lsd.mapdb",
}

// seatbeltNetworkServices are only reachable when the profile has network
// access: name resolution, network path evaluation and TLS trust evaluation.
var seatbeltNetworkServices = []string{
	"com.apple.dnssd.service",
	"com.apple.mDNSResponder",
	"com.apple.SystemConfiguration.DNSConfiguration",
	"com.apple.SystemConfiguration.NetworkInformation",
	"com.apple.networkd",
	"com.apple.nehelper",
	"com.apple.nesessionmanager.content-filter",
	"com.apple.symptomsd",
	"com.apple.usymptomsd",
	"com.apple.netsrc",
	"com.apple.trustd",
	"com.apple.trustd.agent",
	"com.apple.ocspd",
	"com.apple.SecurityServer",
}

// seatbeltDeniedSocketRegexes match unix sockets of local servers that can run
// commands outside the sandbox (terminal multiplexers, editor servers, editor
// IPC, container engines, X11). They are denied in every mode.
var seatbeltDeniedSocketRegexes = []string{
	`/tmux-[0-9]+/`,
	`^/private/tmp/\.X11-unix/`,
	`^/private/tmp/(uscreens|screens)/`,
	`/vscode-(ipc|git)-[^/]*\.sock$`,
	`/(docker|podman|containerd)\.sock$`,
	`/emacs[0-9]+/server$`,
	`/nvim\.[^/]+/`,
	`/wezterm/gui-sock-`,
}

// seatbeltOfflineSocketRegexes are additionally denied without network
// access: launchd listener sockets (ssh-agent, X11 forwarding).
var seatbeltOfflineSocketRegexes = []string{
	`^/private/tmp/com\.apple\.launchd\.[^/]+/`,
}

type sbplWriter struct {
	b      strings.Builder
	params []string
	count  map[string]int
}

// param registers value under a fresh name with the given prefix and returns
// the SBPL expression that references it.
func (w *sbplWriter) param(prefix, value string) string {
	if w.count == nil {
		w.count = map[string]int{}
	}
	n := w.count[prefix]
	w.count[prefix] = n + 1
	name := fmt.Sprintf("%s_%d", prefix, n)
	w.params = append(w.params, name+"="+value)
	return `(param "` + name + `")`
}

func (w *sbplWriter) line(s string) { w.b.WriteString(s); w.b.WriteByte('\n') }

// rule writes (action ops filter...) when filters is non-empty.
func (w *sbplWriter) rule(action, ops string, filters []string) {
	if len(filters) == 0 {
		return
	}
	w.b.WriteString("(" + action + " " + ops)
	for _, f := range filters {
		w.b.WriteString("\n  " + f)
	}
	w.b.WriteString(")\n")
}

func (w *sbplWriter) subpaths(prefix string, values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, "(subpath "+w.param(prefix, v)+")")
	}
	return out
}

// quoteSBPLString quotes a constant defined in this file (service names).
// Regex literals (#"...") are raw and are written verbatim instead.
func quoteSBPLString(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

// seatbeltProfile renders the SBPL for spec. SBPL is last-match-wins, so the
// order below is significant: broad allows first, then denials that carve
// exceptions out of them.
func seatbeltProfile(spec Spec, opts seatbeltOptions) seatbeltPolicy {
	var w sbplWriter
	w.line("(version 1)")
	w.line("(deny default)")

	// Processes.
	w.line("(allow process-exec*)")
	w.line("(allow process-fork)")
	w.line("(allow signal (target same-sandbox))")
	w.line("(allow process-info* (target same-sandbox))")

	// System information and IPC used by language runtimes.
	w.line("(allow sysctl-read)")
	w.line("(allow user-preference-read)")
	w.line("(allow ipc-posix-sem)")
	w.line("(allow ipc-posix-shm*)")
	w.line("(if (defined? (quote system-info)) (allow system-info))")

	services := append([]string{}, seatbeltBaseServices...)
	if spec.Network {
		services = append(services, seatbeltNetworkServices...)
	}
	var svc []string
	for _, s := range services {
		svc = append(svc, "(global-name "+quoteSBPLString(s)+")")
	}
	w.rule("allow", "mach-lookup", svc)

	// Reads everywhere except DenyRead.
	w.line("(allow file-read*)")
	w.rule("deny", "file-read*", w.subpaths("DENY_READ", spec.DenyRead))

	// Devices. ioctl is limited to non-terminal devices and to pseudo-terminals
	// created inside the sandbox, so TIOCSTI cannot push input into the
	// terminal the agent's shell reads from.
	w.rule("allow", "file-read* file-write*", []string{
		`(literal "/dev/null")`,
		`(literal "/dev/zero")`,
		`(literal "/dev/dtracehelper")`,
		`(literal "/dev/tty")`,
		`(literal "/dev/stdout")`,
		`(literal "/dev/stderr")`,
		`(literal "/dev/ptmx")`,
		`(regex #"^/dev/fd/[0-9]+$")`,
		`(regex #"^/dev/ttys[0-9]+$")`,
	})
	w.rule("allow", "file-ioctl", []string{
		`(literal "/dev/null")`,
		`(literal "/dev/zero")`,
		`(literal "/dev/dtracehelper")`,
		`(literal "/dev/ptmx")`,
	})
	w.line("(allow pseudo-tty)")
	w.line(`(allow file-ioctl (require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty")))`)

	// Writes: writable roots, minus ReadOnly subpaths, with pinned ancestors.
	writable := spec.WritableRoots
	if spec.Mode == config.SandboxReadOnly {
		writable = nil
	}
	rootFilters := w.subpaths("WRITABLE_ROOT", writable)
	w.rule("allow", "file-write*", rootFilters)
	if len(writable) > 0 {
		w.rule("deny", "file-write*", w.subpaths("READ_ONLY", spec.ReadOnly))
		var pins []string
		for _, p := range opts.Pins {
			pins = append(pins, "(literal "+w.param("PIN", p)+")")
		}
		w.rule("deny", "file-write-unlink", pins)
	}

	// Network.
	w.line("(allow system-socket)")
	if spec.Network {
		w.line("(allow network-outbound)")
		w.line("(allow network-inbound)")
		w.line("(allow network-bind)")
	} else if len(writable) > 0 {
		var remote, local []string
		for _, r := range writable {
			ref := w.param("SOCKET_ROOT", r)
			remote = append(remote, "(remote unix-socket (subpath "+ref+"))")
			local = append(local, "(local unix-socket (subpath "+ref+"))")
		}
		w.rule("allow", "network-outbound", remote)
		w.rule("allow", "network-bind network-inbound", local)
	}
	var deny []string
	for _, p := range append(append([]string{}, opts.DenySockets...), spec.DenyRead...) {
		deny = append(deny, "(remote unix-socket (subpath "+w.param("DENY_SOCKET", p)+"))")
	}
	regexes := append([]string{}, seatbeltDeniedSocketRegexes...)
	if !spec.Network {
		regexes = append(regexes, seatbeltOfflineSocketRegexes...)
	}
	for _, re := range regexes {
		deny = append(deny, `(remote unix-socket (regex #"`+re+`"))`)
	}
	w.rule("deny", "network-outbound", deny)

	return seatbeltPolicy{Profile: w.b.String(), Params: w.params}
}
