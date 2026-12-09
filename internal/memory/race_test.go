package memory

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestConcurrentStageGovernInject hammers one store from many goroutines.
// Run with -race: it checks data races in the service and that concurrent
// governance never double-processes staging rows, never double-injects into
// a conversation and leaves the database consistent.
func TestConcurrentStageGovernInject(t *testing.T) {
	r := newRepo(t)
	r.write("internal/app/app.go", "package app\n\nfunc Start() {}\n")
	r.commit("init")
	e := newEnv(t, r.git)
	e.cfg.StaleAfter.Duration = 0
	wsRoot := r.dir

	topics := []string{"pnpm", "gofmt", "slog", "errgroup", "sqlc", "buf", "ruff", "vitest"}
	const rounds = 20
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	fail := func(err error) {
		select {
		case errs <- err:
		default:
		}
	}

	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				topic := topics[(w+i)%len(topics)]
				cands := []Candidate{
					{Workspace: wsRoot, Kind: "preference", Content: fmt.Sprintf("Always use %s in this project.", topic), Confidence: 0.7,
						Evidence: Evidence{Conversation: fmt.Sprintf("conv-%d", w), Steps: []int{i}, Source: SourceCorrection}},
					{Workspace: wsRoot, Kind: "fix", Content: fmt.Sprintf("`go test ./internal/app` failed for %s. Fixed by editing internal/app/app.go.", topic), Confidence: 0.7,
						Evidence: Evidence{Conversation: fmt.Sprintf("conv-%d", w), Steps: []int{i, i + 1}, Files: []string{"internal/app/app.go"}, Symbols: []string{"Start"}}},
				}
				if _, err := e.svc.Stage(e.ctx, cands); err != nil {
					fail(err)
					return
				}
			}
		}(w)
	}
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds/2; i++ {
				if _, err := e.svc.Govern(e.ctx, e.cfg, wsRoot); err != nil {
					fail(err)
					return
				}
				e.clock.Advance(time.Minute)
			}
		}()
	}
	injected := make([]map[int64]int, 4)
	var injMu sync.Mutex
	for c := 0; c < 4; c++ {
		injected[c] = map[int64]int{}
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				_, mems, err := e.svc.Inject(e.ctx, e.cfg, InjectQuery{ConversationID: fmt.Sprintf("chat-%d", c), Workspace: wsRoot, Cwd: wsRoot,
					Query: topics[i%len(topics)], Files: []string{"internal/app/app.go"}})
				if err != nil {
					fail(err)
					return
				}
				injMu.Lock()
				for _, m := range mems {
					injected[c][m.ID]++
				}
				injMu.Unlock()
			}
		}(c)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			m, err := e.svc.Remember(e.ctx, e.cfg, wsRoot, KindFact, fmt.Sprintf("Fact %s is remembered explicitly.", topics[i%len(topics)]), "")
			if err != nil {
				fail(err)
				return
			}
			if i%5 == 0 {
				if _, err := e.svc.Act(e.ctx, m.ID, ActionPin, "", "", "racer"); err != nil {
					fail(err)
					return
				}
			}
			if _, err := e.svc.Search(e.ctx, wsRoot, topics[i%len(topics)], 5); err != nil {
				fail(err)
				return
			}
			if _, err := e.svc.List(e.ctx, wsRoot, "all", "", 0, 20); err != nil {
				fail(err)
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Drain whatever is still staged and check invariants.
	e.govern(wsRoot)
	if n := e.count("SELECT COUNT(*) FROM memory_staging WHERE processed_at IS NULL"); n != 0 {
		t.Fatalf("%d staging rows unprocessed", n)
	}
	for c, seen := range injected {
		for id, n := range seen {
			if n > 1 {
				t.Fatalf("memory #%d injected %d times into chat-%d", id, n, c)
			}
		}
	}
	if n := e.count("SELECT COUNT(*) FROM (SELECT workspace_root, fingerprint FROM memories GROUP BY 1,2 HAVING COUNT(*) > 1)"); n != 0 {
		t.Fatalf("%d duplicate fingerprints", n)
	}
	// One preference per topic (exact duplicates from three writers merged).
	if n := e.count("SELECT COUNT(*) FROM memories WHERE kind='preference'"); n != len(topics) {
		t.Fatalf("preferences = %d, want %d", n, len(topics))
	}
	// Every staged row was folded exactly once: hits add up.
	var hits, staged int
	if err := e.st.DB().QueryRow("SELECT COALESCE(SUM(hits),0) FROM memories WHERE kind IN ('preference','fix')").Scan(&hits); err != nil {
		t.Fatal(err)
	}
	staged = e.count("SELECT COUNT(*) FROM memory_staging")
	if hits != staged {
		t.Fatalf("hits %d != staged rows %d (double or lost consolidation)", hits, staged)
	}
	if ok, err := e.st.IntegrityCheck(e.ctx); err != nil || ok != "ok" {
		t.Fatalf("integrity: %q %v", ok, err)
	}
	if err := e.st.Exec(e.ctx, "INSERT INTO memories_fts(memories_fts) VALUES('integrity-check')"); err != nil {
		t.Fatalf("fts integrity: %v", err)
	}
}
