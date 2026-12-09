//go:build !windows

package patcher

import "syscall"

func mkfifo(path string) error { return syscall.Mkfifo(path, 0o644) }

// setUmask sets the process umask and returns a function restoring it.
func setUmask(m int) func() {
	old := syscall.Umask(m)
	return func() { syscall.Umask(old) }
}
