// Package buildinfo exposes version metadata stamped at link time via -ldflags.
package buildinfo

import (
	"fmt"
	"runtime"
)

// Populated by -ldflags "-X github.com/amemiya02/agy-x/internal/buildinfo.Version=..."
var (
	Version = "0.1.0-dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// ProtocolVersion is the daemon <-> client IPC protocol revision. Clients refuse
// daemons with a different major protocol version and ask them to restart.
const ProtocolVersion = 1

// String renders a one-line version banner.
func String() string {
	return fmt.Sprintf("agy-x %s (%s, %s) %s/%s", Version, Commit, Date, runtime.GOOS, runtime.GOARCH)
}
