package sandbox

import (
	"github.com/amemiya02/agy-x/internal/config"
)

// Fits reports whether these capabilities enforce everything a profile
// relies on. Fail-open profiles accept a best-effort sandbox (whatever is
// Available). Fail-closed profiles (strict, ci) additionally require that
// protected paths inside writable roots (.git/hooks, agy-x.toml, .agy-x) are
// write-protected and, when the profile has no network, that network access
// is actually blocked; otherwise the sandbox counts as unavailable for them
// and the policy engine denies commands it would have wrapped. The reason
// names what is missing and how to fix it.
func (c Capabilities) Fits(p config.Profile) (bool, string) {
	if p.Sandbox == config.SandboxFullAccess {
		return true, ""
	}
	if !c.Available {
		return false, "no usable OS sandbox (" + c.Detail + ")"
	}
	if p.FailMode != config.FailClosed {
		return true, ""
	}
	if p.Sandbox == config.SandboxWorkspaceWrite && !c.WriteDeny {
		return false, "the " + c.Mechanism + " sandbox here cannot write-protect .git/hooks, agy-x.toml and .agy-x inside the workspace" + fixHint(c)
	}
	if !p.Network && !c.Network {
		return false, "the " + c.Mechanism + " sandbox here cannot block network access" + fixHint(c)
	}
	return true, ""
}

func fixHint(c Capabilities) string {
	switch c.Platform {
	case "linux":
		return "; install bubblewrap (bwrap) in /usr/bin, or use profile dev"
	case "windows":
		return "; use profile dev on Windows, or run in a network-isolated VM"
	}
	return ""
}
