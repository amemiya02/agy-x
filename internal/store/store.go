// Package store owns the embedded SQLite database (pure Go, modernc.org/sqlite):
// WAL mode, FTS5, versioned migrations and a dedicated single-writer goroutine
// that serializes every mutation, eliminating SQLITE_BUSY contention. Reads go
// through a separate query-only connection pool and never block on writes.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrClosed is returned after Close.
var ErrClosed = errors.New("store: closed")

// maxBatch bounds how many queued writes share one transaction (group commit).
const maxBatch = 64

type writeReq struct {
	ctx  context.Context
	fn   func(*sql.Tx) error
	raw  func(context.Context, *sql.DB) error // non-transactional (PRAGMA wal_checkpoint, VACUUM)
	done chan error
}

// Store is the database handle.
type Store struct {
	path   string
	w      *sql.DB
	r      *sql.DB
	writes chan writeReq
	quit   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
	log    *slog.Logger

	mu     sync.RWMutex
	closed bool
}

// Options tunes Open.
type Options struct {
	Logger     *slog.Logger
	ReadConns  int
	QueueDepth int
}

func dsn(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "cache_size(-4000)") // ~4 MiB page cache per connection (RSS budget)
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_txlock", "immediate")
	}
	return "file:" + path + "?" + q.Encode()
}

// Open opens (creating if needed) the database at path and applies migrations.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.ReadConns <= 0 {
		opts.ReadConns = 4
	}
	if opts.QueueDepth <= 0 {
		opts.QueueDepth = 1024
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, fmt.Errorf("store: open writer: %w", err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	if err := w.PingContext(ctx); err != nil {
		w.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}
	if err := migrate(ctx, w); err != nil {
		w.Close()
		return nil, err
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("store: open reader: %w", err)
	}
	r.SetMaxOpenConns(opts.ReadConns)
	r.SetMaxIdleConns(opts.ReadConns)
	r.SetConnMaxIdleTime(5 * time.Minute)
	s := &Store{path: path, w: w, r: r, writes: make(chan writeReq, opts.QueueDepth), quit: make(chan struct{}), log: opts.Logger}
	s.wg.Add(1)
	go s.writer()
	return s, nil
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// DB returns the read-only pool. Never use it for mutations.
func (s *Store) DB() *sql.DB { return s.r }

// Write runs fn in a transaction on the single writer goroutine and waits.
// fn may be retried in isolation (savepoint) when batched with other writes;
// it must not have side effects outside the transaction.
func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	req := writeReq{ctx: ctx, fn: fn, done: make(chan error, 1)}
	select {
	case s.writes <- req:
	case <-ctx.Done():
		s.mu.RUnlock()
		return ctx.Err()
	}
	s.mu.RUnlock()
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		// The write may still commit; callers treat this as "unknown".
		return ctx.Err()
	}
}

// Exec is a convenience single-statement write.
func (s *Store) Exec(ctx context.Context, query string, args ...any) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

// WriteAsync enqueues fn without waiting; errors are logged. Used for
// telemetry on latency-critical paths. Drops (and logs) when the queue is full.
func (s *Store) WriteAsync(fn func(*sql.Tx) error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return
	}
	req := writeReq{ctx: context.Background(), fn: fn, done: make(chan error, 1)}
	select {
	case s.writes <- req:
	default:
		s.log.Warn("store: write queue full, dropping async write")
	}
}

func (s *Store) writer() {
	defer s.wg.Done()
	for {
		select {
		case req := <-s.writes:
			batch := []writeReq{req}
		drain:
			for len(batch) < maxBatch {
				select {
				case r := <-s.writes:
					batch = append(batch, r)
				default:
					break drain
				}
			}
			s.commitBatch(batch)
		case <-s.quit:
			// Drain anything left so no caller blocks forever.
			for {
				select {
				case req := <-s.writes:
					s.commitBatch([]writeReq{req})
				default:
					return
				}
			}
		}
	}
}

func (s *Store) commitBatch(batch []writeReq) {
	live := batch[:0]
	for _, r := range batch {
		if err := r.ctx.Err(); err != nil {
			r.done <- err
			continue
		}
		if r.raw != nil {
			// Non-transactional work runs alone, in queue order.
			if len(live) > 0 {
				s.commitBatch(append([]writeReq(nil), live...))
				live = live[:0]
			}
			r.done <- r.raw(r.ctx, s.w)
			continue
		}
		live = append(live, r)
	}
	if len(live) == 0 {
		return
	}
	if len(live) == 1 {
		live[0].done <- s.runTx(live[0].fn)
		return
	}
	ctx := context.Background()
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		for _, r := range live {
			r.done <- fmt.Errorf("store: begin: %w", err)
		}
		return
	}
	results := make([]error, len(live))
	for i, r := range live {
		sp := "sp" + strconv.Itoa(i)
		if _, err := tx.ExecContext(ctx, "SAVEPOINT "+sp); err != nil {
			results[i] = err
			continue
		}
		if err := safeCall(r.fn, tx); err != nil {
			results[i] = err
			if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO "+sp); rbErr != nil {
				s.log.Error("store: rollback to savepoint", "err", rbErr)
			}
		}
		if _, err := tx.ExecContext(ctx, "RELEASE "+sp); err != nil && results[i] == nil {
			results[i] = err
		}
	}
	if err := tx.Commit(); err != nil {
		for i, r := range live {
			if results[i] == nil {
				results[i] = fmt.Errorf("store: commit: %w", err)
			}
			r.done <- results[i]
		}
		return
	}
	for i, r := range live {
		r.done <- results[i]
	}
}

func (s *Store) runTx(fn func(*sql.Tx) error) error {
	tx, err := s.w.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	if err := safeCall(fn, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func safeCall(fn func(*sql.Tx) error, tx *sql.Tx) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("store: write panicked: %v", r)
		}
	}()
	return fn(tx)
}

// Close stops the writer after draining queued writes and closes the pools.
func (s *Store) Close() error {
	var err error
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.quit)
		s.wg.Wait()
		_, _ = s.w.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		err = errors.Join(s.r.Close(), s.w.Close())
	})
	return err
}

// IntegrityCheck runs PRAGMA integrity_check and returns "ok" when healthy.
//
// It runs on a connection of its own, opened for the check and closed after
// it. The pragma includes FTS5's check of memories_fts, which reads the index
// structure the connection has cached without refreshing it: a pooled reader
// that cached it before the writer merged the index's segments reports the
// segments since removed as corruption, or one that cached it before
// damage reports "ok", while its queries (which refresh the cache) see the
// current index. A new connection has no cache, reads one consistent
// snapshot and, unlike the writer, blocks no write while it scans the file.
func (s *Store) IntegrityCheck(ctx context.Context) (string, error) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return "", ErrClosed
	}
	// Opening creates a missing file: a database moved or deleted under the
	// daemon would read as a new, empty and healthy one.
	if _, err := os.Stat(s.path); err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite", dsn(s.path, true))
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		out = append(out, line)
	}
	return strings.Join(out, "; "), rows.Err()
}

// Checkpoint truncates the WAL on the writer goroutine (periodic maintenance
// that keeps the -wal file and RSS bounded).
func (s *Store) Checkpoint(ctx context.Context) error {
	return s.submitRaw(ctx, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		return err
	})
}

// Optimize verifies the memory full-text index, rebuilds it when the check
// fails, merges its segments and runs PRAGMA optimize (idle maintenance).
// It reports whether the index was rebuilt.
func (s *Store) Optimize(ctx context.Context) (rebuilt bool, err error) {
	err = s.submitRaw(ctx, func(ctx context.Context, db *sql.DB) error {
		if checkErr := ftsIntegrity(ctx, db); checkErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := ftsRebuild(ctx, db); err != nil {
				return fmt.Errorf("store: memory index failed its check (%v) and could not be rebuilt: %w", checkErr, err)
			}
			rebuilt = true
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO memories_fts(memories_fts) VALUES('optimize')"); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "PRAGMA optimize")
		return err
	})
	return rebuilt, err
}

// CheckFTS runs the memory full-text index's integrity check: it verifies
// the index's own structure and that it matches the memories table.
func (s *Store) CheckFTS(ctx context.Context) error {
	return s.submitRaw(ctx, ftsIntegrity)
}

// RebuildFTS regenerates the memory full-text index from the memories table.
// The index holds only derived data, so this loses nothing.
func (s *Store) RebuildFTS(ctx context.Context) error {
	return s.submitRaw(ctx, ftsRebuild)
}

func ftsIntegrity(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "INSERT INTO memories_fts(memories_fts, rank) VALUES('integrity-check', 1)")
	return err
}

func ftsRebuild(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "INSERT INTO memories_fts(memories_fts) VALUES('rebuild')")
	return err
}

func (s *Store) submitRaw(ctx context.Context, fn func(context.Context, *sql.DB) error) error {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	req := writeReq{ctx: ctx, raw: fn, done: make(chan error, 1)}
	select {
	case s.writes <- req:
	case <-ctx.Done():
		s.mu.RUnlock()
		return ctx.Err()
	}
	s.mu.RUnlock()
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SchemaVersion returns the highest applied migration.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.r.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&v)
	return v, err
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		num, _, ok := strings.Cut(name, "_")
		if !ok {
			return nil, fmt.Errorf("store: bad migration name %s", name)
		}
		v, err := strconv.Atoi(num)
		if err != nil {
			return nil, fmt.Errorf("store: bad migration version %s", name)
		}
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: name, sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i := range out {
		if out[i].version != i+1 {
			return nil, fmt.Errorf("store: migrations must be contiguous from 1 (got %d at position %d)", out[i].version, i+1)
		}
	}
	return out, nil
}

// LatestSchemaVersion is the newest migration bundled in this binary.
func LatestSchemaVersion() int {
	m, err := loadMigrations()
	if err != nil || len(m) == 0 {
		return 0
	}
	return m[len(m)-1].version
}

func migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: migrations table: %w", err)
	}
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	var current int
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&current); err != nil {
		return err
	}
	if current > len(ms) {
		return fmt.Errorf("store: database schema v%d is newer than this binary (v%d); upgrade agy-x", current, len(ms))
	}
	for _, m := range ms[current:] {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?)", m.version, m.name, time.Now().Unix()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %s: %w", m.name, err)
		}
	}
	return nil
}

// Now returns the current unix time in milliseconds (the store's time unit).
func Now() int64 { return time.Now().UnixMilli() }

// GetKV reads a kv value.
func (s *Store) GetKV(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.r.QueryRowContext(ctx, "SELECT value FROM kv WHERE key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetKV upserts a kv value.
func (s *Store) SetKV(ctx context.Context, key, value string) error {
	return s.Exec(ctx, "INSERT INTO kv(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at", key, value, Now())
}

// Health is the database state doctor reports.
type Health struct {
	Path         string `json:"path"`
	Integrity    string `json:"integrity"`   // PRAGMA integrity_check: "ok" when healthy
	JournalMode  string `json:"journalMode"` // "wal" expected
	FTS5         bool   `json:"fts5"`        // the SQLite build has FTS5 and the memory index exists
	FTSError     string `json:"ftsError,omitempty"`
	FTSRebuilt   bool   `json:"ftsRebuilt,omitempty"`
	Schema       int    `json:"schema"`
	LatestSchema int    `json:"latestSchema"`
}

// CheckHealth runs the database checks doctor reports. With repair, a
// memory index that fails its check is rebuilt (derived data, nothing is
// lost) and checked again. The FTS5 check is an INSERT command and runs on the
// writer; integrity_check runs last, on a connection of its own (see
// IntegrityCheck), so it describes the database after any repair.
func (s *Store) CheckHealth(ctx context.Context, repair bool) (Health, error) {
	h := Health{Path: s.path, LatestSchema: LatestSchemaVersion()}
	var err error
	if err := s.r.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&h.JournalMode); err != nil {
		return h, fmt.Errorf("store: journal_mode: %w", err)
	}
	if h.Schema, err = s.SchemaVersion(ctx); err != nil {
		return h, fmt.Errorf("store: schema version: %w", err)
	}
	var compiled, tables int
	if err := s.r.QueryRowContext(ctx, "SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&compiled); err != nil {
		return h, fmt.Errorf("store: compile options: %w", err)
	}
	if err := s.r.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='memories_fts'").Scan(&tables); err != nil {
		return h, fmt.Errorf("store: memory index: %w", err)
	}
	h.FTS5 = compiled == 1 && tables == 1
	if h.FTS5 {
		if ferr := s.CheckFTS(ctx); ferr != nil {
			if ctx.Err() != nil {
				return h, ctx.Err()
			}
			h.FTSError = ferr.Error()
			if repair {
				if err := s.RebuildFTS(ctx); err != nil {
					return h, fmt.Errorf("store: rebuild memory index: %w", err)
				}
				h.FTSRebuilt = true
				if ferr := s.CheckFTS(ctx); ferr != nil {
					h.FTSError = "still failing after the rebuild: " + ferr.Error()
				} else {
					h.FTSError = ""
				}
			}
		}
	}
	if h.Integrity, err = s.IntegrityCheck(ctx); err != nil {
		return h, fmt.Errorf("store: integrity_check: %w", err)
	}
	return h, nil
}
