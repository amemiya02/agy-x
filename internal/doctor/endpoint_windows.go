//go:build windows

package doctor

import (
	"fmt"

	"golang.org/x/sys/windows"

	"github.com/amemiya02/agy-x/internal/paths"
)

// checkEndpoint reads the named pipe's security descriptor and verifies its
// DACL is protected and grants access to this user's SID alone (the
// daemon creates it with "D:P(A;;GA;;;<user>)"). There is no fix: a wrong
// DACL means another process created the pipe; restart the daemon.
func checkEndpoint(l *paths.Layout, _ bool) Check {
	sd, err := windows.GetNamedSecurityInfo(l.Pipe, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return Check{Status: Fail, Detail: fmt.Sprintf("read the security of %s: %v", l.Pipe, err)}
	}
	tok := windows.GetCurrentProcessToken()
	u, err := tok.GetTokenUser()
	if err != nil {
		return Check{Status: Fail, Detail: "token user: " + err.Error()}
	}
	sid := u.User.Sid.String()
	sddl := sd.String()
	if err := checkPipeSDDL(sddl, sid); err != nil {
		return Check{Status: Fail, Detail: l.Pipe + ": " + err.Error() + " (" + sddl + ")", Hint: "stop every agy-x daemon (`agy-x ctl shutdown`) and let it restart; the pipe is recreated with the right DACL"}
	}
	return Check{Status: OK, Detail: l.Pipe + ": protected DACL, access for " + sid + " only"}
}
