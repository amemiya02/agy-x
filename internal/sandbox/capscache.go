package sandbox

import (
	"encoding/json"
	"runtime"

	"github.com/amemiya02/agy-x/internal/buildinfo"
)

// cachedCaps is the daemon's probe result as the hook reads it, stamped with
// the build that probed: after an upgrade the old daemon's file must not
// stand in for the new build's probe (an older build may have found a
// sandbox this one refuses).
type cachedCaps struct {
	Build string `json:"build"`
	Capabilities
}

func thisBuild() string { return buildinfo.Version + "+" + buildinfo.Commit }

// EncodeCache returns c as the capabilities cache file's content.
func EncodeCache(c Capabilities) ([]byte, error) {
	return json.Marshal(cachedCaps{Build: thisBuild(), Capabilities: c})
}

// DecodeCache returns the capabilities in a cache file, and false for a file
// from another build or platform or one that does not parse.
func DecodeCache(b []byte) (Capabilities, bool) {
	var c cachedCaps
	if json.Unmarshal(b, &c) != nil || c.Build != thisBuild() || c.Platform != runtime.GOOS {
		return Capabilities{}, false
	}
	return c.Capabilities, true
}
