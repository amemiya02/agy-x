//go:build windows

package paths

import "os"

// On Windows the socket fallback dir is unused (named pipes carry their own
// DACL), so ownership is not checked here.
func checkOwner(string, os.FileInfo) error { return nil }
