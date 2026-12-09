package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "t.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsIdempotentAndVersioned(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "t.db")
	for i := 0; i < 2; i++ {
		s, err := Open(context.Background(), p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.SchemaVersion(context.Background())
		if err != nil || v != LatestSchemaVersion() || v < 1 {
			t.Fatalf("version %d err %v", v, err)
		}
		s.Close()
	}
}

func TestWALAndIntegrity(t *testing.T) {
	s := open(t)
	var mode string
	if err := s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=%s err=%v", mode, err)
	}
	ok, err := s.IntegrityCheck(context.Background())
	if err != nil || ok != "ok" {
		t.Fatalf("integrity %q %v", ok, err)
	}
	if err := s.Checkpoint(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rebuilt, err := s.Optimize(context.Background()); err != nil || rebuilt {
		t.Fatalf("optimize of a healthy store: rebuilt=%v err=%v", rebuilt, err)
	}
}

// A damaged memory search index (here: its segment pages are gone, the
// failure the structure check reports as "corruption found reading blob")
// is found by maintenance and rebuilt from the memories table.
func TestOptimizeRebuildsDamagedFTS(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for i, c := range []string{"Always run gofmt before committing.", "Use pnpm, never npm, in the ui directory."} {
		if err := s.Exec(ctx, `INSERT INTO memories(workspace_root, kind, content, fingerprint, created_at, updated_at) VALUES('/ws','convention',?,?,1,1)`, c, fmt.Sprint("fp", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CheckFTS(ctx); err != nil {
		t.Fatalf("fresh index: %v", err)
	}
	if err := s.Exec(ctx, "DELETE FROM memories_fts_data WHERE id > 10"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckFTS(ctx); err == nil {
		t.Fatal("integrity check passed on a damaged index")
	}
	rebuilt, err := s.Optimize(ctx)
	if err != nil || !rebuilt {
		t.Fatalf("optimize: rebuilt=%v err=%v", rebuilt, err)
	}
	if err := s.CheckFTS(ctx); err != nil {
		t.Fatalf("after rebuild: %v", err)
	}
	var n int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM memories_fts WHERE memories_fts MATCH 'pnpm'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("search after rebuild: %d %v", n, err)
	}
}

func TestReaderIsQueryOnly(t *testing.T) {
	s := open(t)
	if _, err := s.DB().Exec("INSERT INTO kv(key,value,updated_at) VALUES('a','b',1)"); err == nil {
		t.Fatal("reader pool must reject writes")
	}
}

func TestConcurrentWritesNoBusy(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 800)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if err := s.SetKV(ctx, fmt.Sprintf("k-%d-%d", w, i), "v"); err != nil {
					errs <- err
				}
				if _, _, err := s.GetKV(ctx, fmt.Sprintf("k-%d-%d", w, i)); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM kv").Scan(&n)
	if n != 800 {
		t.Fatalf("rows=%d", n)
	}
}

func TestBatchIsolationOnFailure(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make([]error, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.Write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.Exec("INSERT INTO kv(key,value,updated_at) VALUES(?,?,1)", fmt.Sprint(i), "v"); err != nil {
					return err
				}
				if i%5 == 0 {
					return errors.New("boom")
				}
				return nil
			})
		}(i)
	}
	wg.Wait()
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM kv").Scan(&n)
	failed := 0
	for _, e := range results {
		if e != nil {
			failed++
		}
	}
	if failed != 10 || n != 40 {
		t.Fatalf("failed=%d rows=%d: failed writes must roll back alone", failed, n)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error { panic("x") }); err == nil {
		t.Fatal("panic must become error")
	}
}

func TestFTS5Triggers(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO memories(workspace_root,kind,content,scope_path,fingerprint,created_at,updated_at) VALUES('/w','fix','When go test fails with undefined symbol, regenerate mocks','internal','fp1',1,1)`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := s.DB().QueryRow("SELECT rowid FROM memories_fts WHERE memories_fts MATCH 'mocks'").Scan(&id); err != nil {
		t.Fatalf("fts: %v", err)
	}
	s.Exec(ctx, "UPDATE memories SET content='totally different' WHERE id=?", id)
	if err := s.DB().QueryRow("SELECT rowid FROM memories_fts WHERE memories_fts MATCH 'mocks'").Scan(&id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale fts row after update: %v", err)
	}
	s.Exec(ctx, "DELETE FROM memories")
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM memories_fts WHERE memories_fts MATCH 'different'").Scan(&n)
	if n != 0 {
		t.Fatal("fts row survived delete")
	}
}

func TestClosedStore(t *testing.T) {
	s, _ := Open(context.Background(), filepath.Join(t.TempDir(), "c.db"), Options{})
	s.Close()
	if err := s.SetKV(context.Background(), "a", "b"); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
	s.Close()
}

// PRAGMA integrity_check runs FTS5's own check from the copy of the index
// structure that the connection cached. A pooled reader that cached it before
// the writer merged the index's segments keeps reporting the segments the
// writer removed as corruption, although the database is sound and the
// reader's queries see the new index. The check runs on a new connection, so
// a healthy database never reads as damaged (doctor's advice for a damaged
// one is to move it aside).
func TestIntegrityCheckIgnoresAReadersStaleIndex(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "t.db"), Options{ReadConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	insert := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			if err := s.Exec(ctx, "INSERT INTO memories(kind, content, fingerprint, created_at, updated_at) VALUES('fact', ?, ?, 1, 1)",
				fmt.Sprintf("fact %d about pnpm", i), fmt.Sprintf("fp-%d", i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(when string) {
		t.Helper()
		if ok, err := s.IntegrityCheck(ctx); err != nil || ok != "ok" {
			t.Fatalf("integrity_check %s: %q %v", when, ok, err)
		}
	}
	insert(0, 20) // many small index segments
	check("before the merge")
	if err := s.Exec(ctx, "INSERT INTO memories_fts(memories_fts) VALUES('optimize')"); err != nil {
		t.Fatal(err)
	}
	insert(20, 25)
	check("after the writer merged the segments")
	var n int
	if err := s.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memories_fts WHERE memories_fts MATCH 'pnpm'").Scan(&n); err != nil || n != 25 {
		t.Fatalf("reader finds %d of 25 memories (%v)", n, err)
	}
}
