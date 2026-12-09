//go:build windows

package paths

import (
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// On Windows the socket fallback dir is unused (named pipes carry their own
// DACL), so ownership is not checked here.
func checkOwner(string, os.FileInfo) error { return nil }

var (
	currentUserOnce sync.Once
	currentUserVal  string
)

// currentUser names the account the endpoint belongs to. Windows has no uid,
// so the process token's SID is read directly (and cached for the process):
// os/user.Current also queries LSA for SAM/display names and the profile
// directory on every hook process and every config-cache revalidation.
func currentUser() string {
	currentUserOnce.Do(func() {
		u, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err == nil && u != nil && u.User.Sid != nil {
			currentUserVal = "sid:" + u.User.Sid.String()
			return
		}
		currentUserVal = "unknown"
	})
	return currentUserVal
}
