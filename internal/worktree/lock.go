package worktree

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// keyedLocks hands out one exclusive lock per key. Waiting for a lock honours
// context cancellation.
type keyedLocks struct{ m sync.Map } // key -> chan struct{}

// Process-wide locks, shared by every Manager: one per repository (keyed by
// the canonical common git directory) and one per worktree path.
var (
	repoLocks keyedLocks
	treeLocks keyedLocks
)

// lock acquires the lock for key and returns its release function.
func (k *keyedLocks) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, _ := k.m.LoadOrStore(lockKey(key), make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-ch }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// lockKey normalises a path for use as a lock key. macOS and Windows file
// systems are case-insensitive by default, so case is folded there.
func lockKey(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}
