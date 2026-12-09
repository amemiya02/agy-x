//go:build darwin

package proc

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// sZomb is SZOMB from <sys/proc.h>: exited, not yet reaped.
const sZomb = 5

func kinfo(pid int) (*unix.KinfoProc, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return nil, err
	}
	if kp.Proc.P_pid != int32(pid) {
		return nil, errors.New("proc: no such process")
	}
	return kp, nil
}

func formatStart(t unix.Timeval) string { return fmt.Sprintf("%d.%06d", t.Sec, t.Usec) }

// startTime returns pid's start time from the kernel's process table: with
// the pid it names one process for its lifetime.
func startTime(pid int) (string, error) {
	kp, err := kinfo(pid)
	if err != nil {
		return "", err
	}
	return formatStart(kp.Proc.P_starttime), nil
}

// isZombie reports an exited process that is not reaped yet.
func isZombie(pid int) bool {
	kp, err := kinfo(pid)
	return err == nil && kp.Proc.P_stat == sZomb
}

// bootID names this boot; "" when unknown.
func bootID() string {
	s, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// groupMembers lists the processes of group pgid.
func groupMembers(pgid int) ([]member, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	out := make([]member, 0, len(kps))
	for i := range kps {
		pid := int(kps[i].Proc.P_pid)
		sid, err := unix.Getsid(pid)
		if err != nil {
			if errors.Is(err, unix.ESRCH) {
				continue // exited meanwhile
			}
			return nil, err
		}
		out = append(out, member{pid: pid, sid: sid, start: formatStart(kps[i].Proc.P_starttime)})
	}
	return out, nil
}
