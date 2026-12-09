//go:build windows

package doctor

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/amemiya02/agy-x/internal/paths"
)

// checkEndpoint reads the named pipe's security descriptor and verifies its
// DACL is protected and grants access to this user's SID alone (the
// daemon creates it with "D:P(A;;GA;;;<user>)"). There is no fix: a wrong
// DACL means another process created the pipe; restart the daemon.
func checkEndpoint(l *paths.Layout, _ bool) Check {
	sd, err := pipeSecurity(l.Pipe)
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
	isUser := func(who string) bool {
		if strings.EqualFold(who, sid) {
			return true
		}
		// An SDDL alias (LA when the user is the built-in Administrator).
		s, err := windows.StringToSid(who)
		return err == nil && s.Equals(u.User.Sid)
	}
	if err := checkPipeSDDL(sddl, isUser); err != nil {
		return Check{Status: Fail, Detail: l.Pipe + ": " + err.Error() + " (" + sddl + ")", Hint: "stop every agy-x daemon (`agy-x ctl shutdown`) and let it restart; the pipe is recreated with the right DACL"}
	}
	return Check{Status: OK, Detail: l.Pipe + ": protected DACL, access for " + sid + " only"}
}

// pipeSecurity reads a named pipe's DACL through a READ_CONTROL handle.
// GetNamedSecurityInfo cannot: as SE_KERNEL_OBJECT it opens only
// semaphores, events, mutexes, timers and file mappings by name. Opening the
// pipe connects to its server like any client, anonymously, so a server
// squatting on the name cannot impersonate doctor; a pipe whose instances
// are all busy is retried briefly.
func pipeSecurity(name string) (*windows.SECURITY_DESCRIPTOR, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		h, err := windows.CreateFile(p, windows.READ_CONTROL, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
		if err == nil {
			defer windows.CloseHandle(h)
			return windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
