//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// llRulesetAttr mirrors struct landlock_ruleset_attr up to the scoped field.
// Kernels with a shorter struct accept it as long as the fields they do not
// know are zero.
type llRulesetAttr struct {
	handledFS  uint64
	handledNet uint64
	scoped     uint64
}

func landlockABI() (int, error) {
	r, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	switch e {
	case 0:
		return int(r), nil
	case unix.ENOSYS:
		return 0, errors.New("the kernel has no Landlock support")
	case unix.EOPNOTSUPP:
		return 0, errors.New("Landlock is disabled in this kernel (not in the lsm= list)")
	default:
		return 0, fmt.Errorf("landlock_create_ruleset: %w (blocked by a seccomp filter?)", e)
	}
}

func llCreateRuleset(fs, net, scoped uint64) (int, error) {
	attr := llRulesetAttr{handledFS: fs, handledNet: net, scoped: scoped}
	r, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

// landlockProbeSupport discovers which rights the kernel accepts by creating
// (and discarding) trial rulesets, one optional right at a time.
func landlockProbeSupport() (landlockSupport, error) {
	abi, err := landlockABI()
	if err != nil {
		return landlockSupport{}, err
	}
	if abi < 1 {
		return landlockSupport{}, fmt.Errorf("unexpected Landlock ABI version %d", abi)
	}
	accepts := func(fs, net, scoped uint64) bool {
		fd, err := llCreateRuleset(fs, net, scoped)
		if err != nil {
			return false
		}
		_ = unix.Close(fd)
		return true
	}
	if !accepts(llFSBase, 0, 0) {
		return landlockSupport{}, errors.New("landlock_create_ruleset rejected the base file-system rights")
	}
	sup := landlockSupport{ABI: abi, FS: llFSBase}
	for bit := uint64(1); bit <= llFSOptional; bit <<= 1 {
		if llFSOptional&bit != 0 && accepts(llFSBase|bit, 0, 0) {
			sup.FS |= bit
		}
	}
	for bit := uint64(1); bit <= llNetOptional; bit <<= 1 {
		if llNetOptional&bit != 0 && accepts(llFSBase, bit, 0) {
			sup.Net |= bit
		}
	}
	for bit := uint64(1); bit <= llScopeKnown; bit <<= 1 {
		if llScopeKnown&bit != 0 && accepts(llFSBase, 0, bit) {
			sup.Scoped |= bit
		}
	}
	return sup, nil
}

// landlockSelfTest enforces a ruleset on a throwaway OS thread, proving that
// landlock_restrict_self is permitted here (seccomp filters of container
// runtimes may forbid it).
func landlockSelfTest(sup landlockSupport) error {
	errc := make(chan error, 1)
	go func() {
		// Never unlocked: the goroutine exits while locked, so the runtime
		// terminates the thread together with its Landlock domain.
		runtime.LockOSThread()
		errc <- landlockRestrict(landlockRulesetFor(landlockPolicy{}, sup, nil))
	}()
	return <-errc
}

// landlockRestrict sets no_new_privs and enforces rs on the calling thread.
// Callers must hold runtime.LockOSThread.
func landlockRestrict(rs landlockRuleset) error {
	fd, err := llCreateRuleset(rs.HandledFS, rs.HandledNet, rs.Scoped)
	if err != nil {
		return fmt.Errorf("landlock_create_ruleset: %w", err)
	}
	defer unix.Close(fd)
	for _, r := range rs.Rules {
		pfd, err := unix.Open(r.Path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			// Removed since it was inspected: no access is granted there.
			continue
		}
		if err != nil {
			return fmt.Errorf("open %s: %w", r.Path, err)
		}
		attr := unix.LandlockPathBeneathAttr{Allowed_access: r.Access, Parent_fd: int32(pfd)}
		_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(fd), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0)
		_ = unix.Close(pfd)
		if e != 0 {
			return fmt.Errorf("landlock_add_rule %s: %w", r.Path, e)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", err)
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), 0, 0); e != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", e)
	}
	return nil
}

// landlockExecMain implements `agy-x sbx --landlock-exec <policy> -- argv`:
// it restricts itself with Landlock and execs argv, which inherits the
// restriction (and every process it starts).
func landlockExecMain(args []string, stderr io.Writer) int {
	if len(args) < 3 || args[1] != "--" || args[2] == "" {
		fmt.Fprintf(stderr, "agy-x: usage: agy-x sbx %s <policy> -- <command> [args...]\n", landlockExecFlag)
		return exitUsage
	}
	pol, err := decodeLandlockPolicy(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "agy-x: %v\n", err)
		return exitCannotRun
	}
	argv := args[2:]
	path, err := exec.LookPath(argv[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		fmt.Fprintf(stderr, "agy-x: %s: command not found\n", argv[0])
		return 127
	}
	sup, err := landlockProbeSupport()
	if err != nil {
		fmt.Fprintf(stderr, "agy-x: cannot apply the Landlock sandbox: %v\n", err)
		return exitCannotRun
	}
	rs := landlockRulesetFor(pol, sup, nil)

	runtime.LockOSThread()
	detachControllingTerminal()
	if rs.HandledFS != 0 || rs.HandledNet != 0 || rs.Scoped != 0 {
		if err := landlockRestrict(rs); err != nil {
			fmt.Fprintf(stderr, "agy-x: cannot apply the Landlock sandbox: %v\n", err)
			return exitCannotRun
		}
	} else if !pol.ScopeOnly {
		fmt.Fprintln(stderr, "agy-x: cannot apply the Landlock sandbox: empty ruleset")
		return exitCannotRun
	}
	err = syscall.Exec(path, argv, os.Environ())
	fmt.Fprintf(stderr, "agy-x: cannot run %s: %v\n", argv[0], err)
	if errors.Is(err, syscall.ENOENT) {
		return 127
	}
	return exitCannotRun
}

// detachControllingTerminal gives up the controlling terminal so the command
// cannot inject input into it with TIOCSTI. A process-group leader cannot
// call setsid, but TIOCNOTTY detaches a process that is not a session leader.
func detachControllingTerminal() {
	if sid, err := unix.Getsid(0); err == nil && sid == unix.Getpid() {
		return
	}
	fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	_ = unix.IoctlSetInt(fd, unix.TIOCNOTTY, 0)
	_ = unix.Close(fd)
}
