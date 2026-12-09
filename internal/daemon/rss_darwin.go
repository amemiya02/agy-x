//go:build darwin

package daemon

import (
	"os"
	"syscall"
	"unsafe"
)

// proc_info(2) selectors from <sys/proc_info.h> and <sys/resource.h>. The
// raw calls are what libproc's proc_pid_rusage and proc_pidinfo make, and
// need no cgo.
const (
	sysProcInfo           = 336 // SYS_proc_info
	procInfoCallPIDInfo   = 2   // PROC_INFO_CALL_PIDINFO
	procInfoCallPIDRusage = 9   // PROC_INFO_CALL_PIDRUSAGE
	procPIDTaskInfo       = 4   // PROC_PIDTASKINFO
	rusageInfoV0          = 0   // RUSAGE_INFO_V0
)

// rusageInfo mirrors struct rusage_info_v0 (96 bytes).
type rusageInfo struct {
	UUID          [16]byte
	_             [6]uint64 // user/system time, wakeups, pageins, wired size
	ResidentSize  uint64
	PhysFootprint uint64
	_             [2]uint64 // process start/exit time
}

// procTaskInfo mirrors struct proc_taskinfo (96 bytes).
type procTaskInfo struct {
	VirtualSize  uint64
	ResidentSize uint64
	_            [4]uint64 // total/threads user and system time
	_            [12]int32 // policy, faults, pageins, cow faults, messages, syscalls, csw, threads, priority
}

// rssBytes returns the memory macOS charges the daemon: the physical
// footprint (what Activity Monitor and memory-pressure accounting use). It
// excludes pages the Go runtime returned with MADV_FREE_REUSABLE, which
// resident_size keeps counting until the kernel reclaims them. Falls back
// to resident_size, then to the peak from getrusage (bytes on macOS).
func rssBytes() uint64 {
	pid := uintptr(os.Getpid())
	var ri rusageInfo
	if _, _, errno := syscall.Syscall6(sysProcInfo, procInfoCallPIDRusage, pid, rusageInfoV0, 0,
		uintptr(unsafe.Pointer(&ri)), 0); errno == 0 && ri.PhysFootprint > 0 {
		return ri.PhysFootprint
	}
	var ti procTaskInfo
	if n, _, errno := syscall.Syscall6(sysProcInfo, procInfoCallPIDInfo, pid, procPIDTaskInfo, 0,
		uintptr(unsafe.Pointer(&ti)), unsafe.Sizeof(ti)); errno == 0 && n == unsafe.Sizeof(ti) && ti.ResidentSize > 0 {
		return ti.ResidentSize
	}
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return uint64(ru.Maxrss)
}

// peakRSSBytes returns the peak resident size (getrusage, bytes on macOS).
// It counts pages the Go runtime returned but the kernel has not reclaimed,
// so it is at least the peak footprint: a conservative bound.
func peakRSSBytes() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return uint64(ru.Maxrss)
}
