//go:build !windows

package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/amemiya02/agy-x/internal/paths"
)

// checkEndpoint verifies the daemon socket is a socket owned by this user
// with mode 0600 in a directory only this user can enter (0700). The fix
// tightens the modes; it never changes ownership.
func checkEndpoint(l *paths.Layout, fix bool) Check {
	sock := l.Socket
	dir := filepath.Dir(sock)
	var problems []string
	var fixed []string
	uid := os.Getuid()
	inspect := func(p string, want os.FileMode, isSock bool) {
		fi, err := os.Lstat(p)
		if err != nil {
			problems = append(problems, err.Error())
			return
		}
		if isSock && fi.Mode()&os.ModeSocket == 0 {
			problems = append(problems, p+" is not a socket")
			return
		}
		if !isSock && !fi.IsDir() {
			problems = append(problems, p+" is not a directory")
			return
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
			problems = append(problems, fmt.Sprintf("%s is owned by uid %d, not %d", p, st.Uid, uid))
			return
		}
		if perm := fi.Mode().Perm(); perm&^want != 0 {
			if fix {
				if err := os.Chmod(p, want); err != nil {
					problems = append(problems, fmt.Sprintf("chmod %04o %s: %v", want, p, err))
					return
				}
				fixed = append(fixed, fmt.Sprintf("chmod %04o %s (was %04o)", want, p, perm))
				return
			}
			problems = append(problems, fmt.Sprintf("%s has mode %04o, want %04o", p, perm, want))
		}
	}
	inspect(dir, 0o700, false)
	inspect(sock, 0o600, true)
	if len(problems) > 0 {
		return Check{Status: Fail, Detail: strings.Join(problems, "; "), Hint: "agy-x doctor --fix tightens the modes; a wrong owner means another user created the directory: remove it and restart the daemon",
			Fixed: strings.Join(fixed, "; ")}
	}
	return Check{Status: OK, Detail: sock + " (0600) in " + dir + " (0700), owned by uid " + fmt.Sprint(uid), Fixed: strings.Join(fixed, "; ")}
}
