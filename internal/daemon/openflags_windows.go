//go:build windows

package daemon

// nonBlockingOpen is 0 on Windows, where opening a named pipe path is
// refused by the SameFile and regular-file checks after opening.
const nonBlockingOpen = 0
