package sandbox

import (
	"strings"
	"testing"

	"github.com/amemiya02/agy-x/internal/config"
)

func TestCapabilitiesFit(t *testing.T) {
	cfg := config.Defaults()
	_, dev := cfg.ActiveProfile(config.ProfileDev)
	_, strict := cfg.ActiveProfile(config.ProfileStrict)
	_, ci := cfg.ActiveProfile(config.ProfileCI)
	full := Capabilities{Platform: "darwin", Mechanism: MechSeatbelt, Available: true, Network: true, ReadDeny: true, WriteDeny: true}
	landlock := Capabilities{Platform: "linux", Mechanism: MechLandlock, Available: true, Network: true}
	noNet := Capabilities{Platform: "windows", Mechanism: MechRestrictedToken, Available: true, WriteDeny: true}
	none := Capabilities{Platform: "linux", Mechanism: MechNone, Detail: "no bwrap, no landlock"}
	cases := []struct {
		caps Capabilities
		prof config.Profile
		ok   bool
		why  string
	}{
		{full, dev, true, ""},
		{full, strict, true, ""},
		{full, ci, true, ""},
		{landlock, dev, true, ""},
		{landlock, strict, false, "bubblewrap"},
		{landlock, ci, false, "write-protect"},
		{noNet, dev, true, ""},
		{noNet, strict, false, "network"},
		{none, dev, false, "no bwrap"},
	}
	for i, c := range cases {
		ok, why := c.caps.Fits(c.prof)
		if ok != c.ok || (c.why != "" && !strings.Contains(why, c.why)) {
			t.Errorf("case %d: got %v %q", i, ok, why)
		}
	}
	fa := dev
	fa.Sandbox = config.SandboxFullAccess
	if ok, _ := none.Fits(fa); !ok {
		t.Error("full-access never needs a sandbox")
	}
}
