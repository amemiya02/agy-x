package vcs

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// fileLock is an exclusive inter-process lock held on an open file.
type fileLock struct{ f *os.File }

func acquireFileLock(ctx context.Context, path string) (*fileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("vcs: open lock %s: %w", path, err)
	}
	delay := 2 * time.Millisecond
	for {
		ok, err := tryLockFile(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("vcs: lock %s: %w", path, err)
		}
		if ok {
			return &fileLock{f: f}, nil
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			f.Close()
			return nil, fmt.Errorf("vcs: waiting for lock %s: %w", path, ctx.Err())
		case <-t.C:
		}
		if delay < 50*time.Millisecond {
			delay *= 2
		}
	}
}

func (l *fileLock) release() {
	_ = unlockFile(l.f)
	_ = l.f.Close()
}

// semaphores serialises Shadow operations inside one process (shared by every
// Shadow opened on the same git dir) so goroutines queue on a channel instead
// of polling the file lock.
var semaphores sync.Map // gitDir -> chan struct{}

func semaphoreFor(key string) chan struct{} {
	v, _ := semaphores.LoadOrStore(key, make(chan struct{}, 1))
	return v.(chan struct{})
}
