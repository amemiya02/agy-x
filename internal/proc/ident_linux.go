//go:build linux

package proc

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// stat returns the fields of /proc/<pid>/stat from field 3 (state) on: the
// command name (field 2) is in parentheses and may contain spaces or
// parentheses itself, so the fields resume after the last ')'.
func stat(pid int) ([]string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return nil, errors.New("proc: malformed stat")
	}
	f := strings.Fields(s[i+1:])
	// f[0] state (3), f[2] pgrp (5), f[3] session (6), f[19] starttime (22).
	if len(f) < 20 {
		return nil, errors.New("proc: short stat")
	}
	return f, nil
}

// startTime returns pid's start time (clock ticks since boot): with the pid
// it names one process for its lifetime.
func startTime(pid int) (string, error) {
	f, err := stat(pid)
	if err != nil {
		return "", err
	}
	return f[19], nil
}

// isZombie reports an exited process that is not reaped yet (or is being
// torn down).
func isZombie(pid int) bool {
	f, err := stat(pid)
	return err == nil && (f[0] == "Z" || f[0] == "X")
}

// bootID names this boot; "" when unknown.
func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// groupMembers lists the processes of group pgid.
func groupMembers(pgid int) ([]member, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	want := strconv.Itoa(pgid)
	var out []member
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		f, err := stat(pid)
		if err != nil || f[2] != want {
			continue // exited meanwhile, or another group
		}
		sid, err := strconv.Atoi(f[3])
		if err != nil {
			return nil, errors.New("proc: malformed session in stat")
		}
		out = append(out, member{pid: pid, sid: sid, start: f[19]})
	}
	return out, nil
}
