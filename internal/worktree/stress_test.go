package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/amemiya02/agy-x/internal/gate"
	"github.com/amemiya02/agy-x/internal/sandbox"
)

// TestStressConcurrentWorktrees creates, edits, verifies (through gate.Run and
// the OS sandbox) and merges 8 worktrees concurrently into one repository,
// with List/Get/Diff traffic on the side, and requires every step to succeed.
func TestStressConcurrentWorktrees(t *testing.T) {
	e := newEnv(t)
	ctx := testCtx(t)
	const n = 8
	e.cfg.Worktree.MaxActive = n
	start := e.head(e.repo)

	errs := make(chan error, 4*n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("w%d", i)
			fail := func(step string, err error) { errs <- fmt.Errorf("%s: %s: %w", name, step, err) }
			w, err := e.m.Create(ctx, e.cfg, e.repo, name, "", "task "+name, "conv-"+name)
			if err != nil {
				fail("create", err)
				return
			}
			for rel, content := range map[string]string{
				fmt.Sprintf("files/f%d.txt", i):    fmt.Sprintf("content %d\n", i),
				fmt.Sprintf("dir%d/nested.txt", i): "nested\n",
			} {
				p := filepath.Join(w.Path, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					fail("write", err)
					return
				}
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					fail("write", err)
					return
				}
			}
			if _, err := e.m.Diff(ctx, e.repo, name, true, ""); err != nil {
				fail("diff", err)
				return
			}
			spec, err := sandbox.SpecFor(e.cfg, "", e.repo, w.Path, "")
			if err != nil {
				fail("spec", err)
				return
			}
			res, err := e.m.Verify(ctx, e.cfg, e.repo, name, []string{"ok"}, checkSpec(spec))
			if err != nil {
				fail("verify", err)
				return
			}
			if res.Status != gate.StatusPass {
				fail("verify", fmt.Errorf("status %s: %s", res.Status, res.Report))
				return
			}
			mres, err := e.m.Merge(ctx, e.repo, name, MergeOpts{})
			if err != nil {
				fail("merge", err)
				return
			}
			if !mres.Merged {
				fail("merge", fmt.Errorf("not merged: %+v", mres))
			}
		}(i)
	}
	// Readers running alongside.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 2; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				list, err := e.m.List(ctx, e.repo)
				if err != nil {
					errs <- fmt.Errorf("list: %w", err)
					return
				}
				for _, w := range list {
					if _, err := e.m.Get(ctx, e.repo, w.Name); err != nil {
						errs <- fmt.Errorf("get %s: %w", w.Name, err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	close(errs)
	for err := range errs {
		if strings.Contains(err.Error(), "index.lock") || strings.Contains(err.Error(), ".lock") {
			t.Errorf("lock contention: %v", err)
		} else {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}

	for i := 0; i < n; i++ {
		if got := e.read(e.repo, fmt.Sprintf("files/f%d.txt", i)); got != fmt.Sprintf("content %d\n", i) {
			t.Fatalf("f%d.txt = %q", i, got)
		}
		if got := e.read(e.repo, fmt.Sprintf("dir%d/nested.txt", i)); got != "nested\n" {
			t.Fatalf("dir%d/nested.txt = %q", i, got)
		}
	}
	merges := strings.Split(e.git(e.repo, "rev-list", "--merges", start+"..HEAD"), "\n")
	if len(merges) != n {
		t.Fatalf("%d merge commits, want %d", len(merges), n)
	}
	if st := e.git(e.repo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Fatalf("main not clean: %q", st)
	}
	list, err := e.m.List(ctx, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != n {
		t.Fatalf("List = %d worktrees", len(list))
	}
	for _, w := range list {
		if w.Status != StatusMerged || w.LastVerify == nil || w.LastVerify.Status != gate.StatusPass {
			t.Fatalf("%s: status %s, last verify %+v", w.Name, w.Status, w.LastVerify)
		}
	}
	removed, err := e.m.CleanupMerged(ctx, e.repo)
	if err != nil || len(removed) != n {
		t.Fatalf("CleanupMerged = %v, %v", removed, err)
	}
	if orphans, err := e.m.Orphans(ctx, e.repo); err != nil || len(orphans) != 0 {
		t.Fatalf("Orphans after cleanup = %v, %v", orphans, err)
	}
}
