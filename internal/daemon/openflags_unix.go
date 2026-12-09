//go:build !windows

package daemon

import "syscall"

// nonBlockingOpen keeps an open from blocking on a FIFO swapped in after a
// type check; the SameFile check after opening then rejects it.
const nonBlockingOpen = syscall.O_NONBLOCK
