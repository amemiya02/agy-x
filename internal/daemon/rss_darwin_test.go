//go:build darwin

package daemon

import (
	"encoding/binary"
	"syscall"
	"testing"
)

// rssBytes reports the current resident size (proc_info), not the peak: it
// tracks a large allocation and drops back below the peak once it is freed.
//
// The memory is a fresh anonymous mapping, not Go heap: the Go runtime
// reuses heap pages it has already handed back to the kernel
// (MADV_FREE_REUSABLE), which macOS does not count again, so a heap
// allocation made after earlier tests barely moves the footprint.
func TestRSSBytesIsCurrentOnDarwin(t *testing.T) {
	const size = 96 << 20
	before := rssBytes()
	buf, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	// Incompressible content: macOS compresses idle pages and the footprint
	// counts compressed bytes.
	x := uint64(0x9e3779b97f4a7c15)
	for i := 0; i+8 <= len(buf); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		binary.LittleEndian.PutUint64(buf[i:], x)
	}
	during := rssBytes()
	if err := syscall.Munmap(buf); err != nil {
		t.Fatal(err)
	}
	if during < before+(64<<20) {
		t.Fatalf("RSS did not track a 96 MiB mapping: before %d, during %d", before, during)
	}
	after := rssBytes()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	if peak := uint64(ru.Maxrss); after >= peak {
		t.Fatalf("rssBytes %d is not below the peak %d after release (peak, not current, reported)", after, peak)
	}
}
