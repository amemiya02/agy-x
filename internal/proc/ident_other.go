//go:build !linux && !darwin && !windows

package proc

import "errors"

var errNoIdentity = errors.New("proc: process identity not supported on this system")

// Without process start times Sweep cannot tell a recorded process from a
// reused pid, so it never kills: every record is treated as unverifiable.
func startTime(int) (string, error)      { return "", errNoIdentity }
func isZombie(int) bool                  { return false }
func bootID() string                     { return "" }
func groupMembers(int) ([]member, error) { return nil, errNoIdentity }
