//go:build !linux && !darwin && !windows

package daemon

import "syscall"

func rssBytes() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return uint64(ru.Maxrss) * 1024
}

// peakRSSBytes: rssBytes already reports the peak here (getrusage).
func peakRSSBytes() uint64 { return rssBytes() }
