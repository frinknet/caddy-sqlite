package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

var (
	slowFuncOnce sync.Once
	slowFuncErr  error
	slowCalls    atomic.Int64
)

func registerSlowFunc(t *testing.T) {
	t.Helper()
	slowFuncOnce.Do(func() {
		slowFuncErr = sqlite.RegisterScalarFunction("cs_test_slow", 1,
			func(_ *sqlite.FunctionContext, _ []driver.Value) (driver.Value, error) {
				slowCalls.Add(1)
				time.Sleep(50 * time.Millisecond)
				return int64(1), nil
			})
	})
	if slowFuncErr != nil {
		t.Fatalf("register cs_test_slow: %v", slowFuncErr)
	}
}

func newPoolDB(t *testing.T, profile Profile) (*Pool, *DB) {
	t.Helper()
	pool := NewPool()
	db, err := pool.Acquire(context.Background(), filepath.Join(t.TempDir(), "pool.db"), profile)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(func() { pool.Release(db.Path) })
	return pool, db
}

func seedRows(t *testing.T, db *DB, n int) {
	t.Helper()
	if _, err := db.SQL().Exec(`CREATE TABLE IF NOT EXISTS t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i := 0; i < n; i++ {
		if _, err := db.SQL().Exec(`INSERT INTO t (id) VALUES (?)`, i+1); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
}

func TestQueryCachedServesCachedRowsUntilGenMoves(t *testing.T) {
	_, db := newPoolDB(t, Profile{CacheTTL: time.Minute, CacheMax: 16})
	seedRows(t, db, 3)

	rows, err := db.QueryCached(context.Background(), `SELECT id FROM t ORDER BY id`, nil)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}

	if _, err := db.SQL().Exec(`INSERT INTO t (id) VALUES (99)`); err != nil {
		t.Fatalf("lateral write: %v", err)
	}
	rows, err = db.QueryCached(context.Background(), `SELECT id FROM t ORDER BY id`, nil)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want the cached 3", len(rows))
	}

	db.BumpGen()
	rows, err = db.QueryCached(context.Background(), `SELECT id FROM t ORDER BY id`, nil)
	if err != nil {
		t.Fatalf("read after gen bump: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4 after the generation moved", len(rows))
	}
}

func TestQueryCachedDoesNotCacheLargeResults(t *testing.T) {
	_, db := newPoolDB(t, Profile{CacheTTL: time.Minute, CacheMax: 16})
	seedRows(t, db, 101)

	rows, err := db.QueryCached(context.Background(), `SELECT id FROM t`, nil)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if len(rows) != 101 {
		t.Fatalf("rows = %d, want 101", len(rows))
	}

	if _, err := db.SQL().Exec(`INSERT INTO t (id) VALUES (500)`); err != nil {
		t.Fatalf("lateral write: %v", err)
	}
	rows, err = db.QueryCached(context.Background(), `SELECT id FROM t`, nil)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if len(rows) != 102 {
		t.Fatalf("rows = %d, want 102: results over 100 rows are never cached", len(rows))
	}
}

func TestQueryCachedCoalescesConcurrentMisses(t *testing.T) {
	registerSlowFunc(t)
	slowCalls.Store(0)

	_, db := newPoolDB(t, Profile{CacheTTL: time.Minute, CacheMax: 16})
	const callers = 8

	var wg sync.WaitGroup
	results := make([][]map[string]any, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = db.QueryCached(context.Background(), `SELECT cs_test_slow(1) AS n`, nil)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
		if len(results[i]) != 1 {
			t.Fatalf("caller %d: rows = %d, want 1", i, len(results[i]))
		}
	}

	if got := slowCalls.Load(); got != 1 {
		t.Fatalf("query ran %d times, want 1: concurrent misses must share one execution", got)
	}
}

func TestQueryCachedWithoutCacheQueriesEveryTime(t *testing.T) {
	_, db := newPoolDB(t, Profile{})
	if db.cache != nil {
		t.Fatal("no CacheTTL/CacheMax must mean no cache")
	}
	seedRows(t, db, 1)

	if _, err := db.QueryCached(context.Background(), `SELECT id FROM t`, nil); err != nil {
		t.Fatalf("first read: %v", err)
	}
	if _, err := db.SQL().Exec(`INSERT INTO t (id) VALUES (2)`); err != nil {
		t.Fatalf("lateral write: %v", err)
	}
	rows, err := db.QueryCached(context.Background(), `SELECT id FROM t`, nil)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
}

func TestScanRowsNormalizesValues(t *testing.T) {
	_, db := newPoolDB(t, Profile{})

	rows, err := db.QueryDirect(context.Background(), `SELECT x'6869' AS blob, 'text' AS txt, 42 AS num, NULL AS absent`, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if got := rows[0]["blob"]; got != "hi" {
		t.Fatalf("blob = %#v, want the string \"hi\"", got)
	}
	if got := rows[0]["txt"]; got != "text" {
		t.Fatalf("txt = %#v", got)
	}
	if got := rows[0]["num"]; got != int64(42) {
		t.Fatalf("num = %#v (%T), want int64(42)", got, got)
	}
	if rows[0]["absent"] != nil {
		t.Fatalf("absent = %#v, want nil", rows[0]["absent"])
	}
}

func TestScanRowsAvoidsTextCopy(t *testing.T) {
	_, db := newPoolDB(t, Profile{})
	if _, err := db.SQL().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v BLOB)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	const n = 200
	for i := 0; i < n; i++ {
		if _, err := db.SQL().Exec(`INSERT INTO t (v) VALUES (?)`, []byte("payload")); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	rows, err := db.QueryDirect(context.Background(), `SELECT v FROM t`, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != n {
		t.Fatalf("rows = %d, want %d", len(rows), n)
	}
	for i, row := range rows {
		if row["v"] != "payload" {
			t.Fatalf("row %d v = %#v, want \"payload\"", i, row["v"])
		}
	}

	// A blob column must not allocate a string per row: the []byte the driver
	// hands back is returned as a string without copying. The only per-row
	// allocation left is the result map (which allocates a few buckets each),
	// so the bound stays well under one string copy per row on top of the map.
	allocs := testing.AllocsPerRun(3, func() {
		if _, err := db.QueryDirect(context.Background(), `SELECT v FROM t`, nil); err != nil {
			t.Fatalf("query: %v", err)
		}
	})
	if allocs > 7.5*float64(n) {
		t.Fatalf("allocs = %.0f, want < %.0f (map buckets only, no per-row string copy)", allocs, 7.5*float64(n))
	}
}

func TestNamedBindsSurviveTheBatcher(t *testing.T) {
	_, db := newPoolDB(t, Profile{BatchSize: 4, BatchTimeout: 10 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 8})
	if _, err := db.SQL().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}

	res, err := db.WriteStmt(context.Background(),
		`INSERT INTO t (v) VALUES (:v) RETURNING id, v`, []any{sql.Named("v", "colon")}, true)
	if err != nil {
		t.Fatalf("colon bind: %v", err)
	}
	if !res.HasRows || res.Rows[0]["v"] != "colon" {
		t.Fatalf("returned %+v", res)
	}

	if _, err := db.WriteStmt(context.Background(),
		`INSERT INTO t (v) VALUES (@v)`, []any{sql.Named("v", "at")}, false); err != nil {
		t.Fatalf("@ bind: %v", err)
	}
	if _, err := db.WriteStmt(context.Background(),
		`INSERT INTO t (v) VALUES ($v)`, []any{sql.Named("v", "dollar")}, false); err != nil {
		t.Fatalf("$ bind: %v", err)
	}

	rows, err := db.QueryCached(context.Background(), `SELECT v FROM t WHERE v = :want`, []any{sql.Named("want", "at")})
	if err != nil {
		t.Fatalf("named read: %v", err)
	}
	if len(rows) != 1 || rows[0]["v"] != "at" {
		t.Fatalf("rows = %+v", rows)
	}

	all, err := db.QueryDirect(context.Background(), `SELECT v FROM t ORDER BY id`, nil)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("rows = %d, want 3 (all three bind styles must insert)", len(all))
	}
}

func TestPoolSharesAndReopensByPath(t *testing.T) {
	pool := NewPool()
	path := filepath.Join(t.TempDir(), "shared.db")

	first, err := pool.Acquire(context.Background(), path, Profile{BatchSize: 4})
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	second, err := pool.Acquire(context.Background(), path, Profile{BatchSize: 4})
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if first != second {
		t.Fatal("same path must return the same handle while referenced")
	}
	if second.batcher == nil {
		t.Fatal("a batch profile should start a batcher")
	}

	if err := pool.Release(path); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := first.SQL().Exec(`CREATE TABLE still_open (id INTEGER)`); err != nil {
		t.Fatalf("handle closed while still referenced: %v", err)
	}

	if err := pool.Release(path); err != nil {
		t.Fatalf("final release: %v", err)
	}
	if _, err := first.SQL().Exec(`SELECT 1`); err == nil {
		t.Fatal("expected the pool to close the handle once the last reference is gone")
	}

	third, err := pool.Acquire(context.Background(), path, Profile{})
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if third == first {
		t.Fatal("re-acquire should open a fresh handle")
	}
	pool.Release(path)
}

func benchmarkDB(b *testing.B, profile Profile) *DB {
	b.Helper()
	pool := NewPool()
	path := filepath.Join(b.TempDir(), "bench.db")
	db, err := pool.Acquire(context.Background(), path, profile)
	if err != nil {
		b.Fatalf("acquire: %v", err)
	}
	b.Cleanup(func() { pool.Release(path) })
	return db
}

func BenchmarkQueryCachedHit(b *testing.B) {
	db := benchmarkDB(b, Profile{CacheTTL: time.Minute, CacheMax: 64})
	if _, err := db.SQL().Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT)`); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := db.SQL().Exec(`INSERT INTO items (label) VALUES (?)`, "row"); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := db.QueryCached(ctx, `SELECT id, label FROM items`, nil); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.QueryCached(ctx, `SELECT id, label FROM items`, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkQueryDirect(b *testing.B) {
	db := benchmarkDB(b, Profile{})
	if _, err := db.SQL().Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT)`); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := db.SQL().Exec(`INSERT INTO items (label) VALUES (?)`, "row"); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryDirect(ctx, `SELECT id, label FROM items`, nil)
		if err != nil {
			b.Fatal(err)
		}
		if len(rows) != 50 {
			b.Fatalf("rows = %d", len(rows))
		}
	}
}

func BenchmarkQueryCachedLargeResultSkipsCache(b *testing.B) {
	db := benchmarkDB(b, Profile{CacheTTL: time.Minute, CacheMax: 64})
	if _, err := db.SQL().Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT)`); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 101; i++ {
		if _, err := db.SQL().Exec(`INSERT INTO items (label) VALUES (?)`, "row"); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := db.QueryCached(ctx, `SELECT id, label FROM items`, nil)
		if err != nil {
			b.Fatal(err)
		}
		if len(rows) != 101 {
			b.Fatalf("rows = %d", len(rows))
		}
	}
}

func TestWriteStmtWithoutBatcherBypassesAndBumpsGen(t *testing.T) {
	db := newBatchedDB(t, Profile{})
	if db.batcher != nil {
		t.Fatal("BatchSize 0 must not start a batcher")
	}
	if _, err := db.SQL().Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}

	res, err := db.WriteStmt(context.Background(), `INSERT INTO t (v) VALUES (?)`, []any{"direct"}, false)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if res.Affected != 1 {
		t.Fatalf("affected = %d, want 1", res.Affected)
	}
	if got := db.gen.Load(); got != 1 {
		t.Fatalf("generation = %d, want 1", got)
	}

	rows, err := db.WriteStmt(context.Background(), `INSERT INTO t (v) VALUES ('r') RETURNING id`, nil, true)
	if err != nil {
		t.Fatalf("returning write: %v", err)
	}
	if !rows.HasRows || len(rows.Rows) != 1 {
		t.Fatalf("want returned row, got %+v", rows)
	}
	if got := db.gen.Load(); got != 2 {
		t.Fatalf("generation = %d, want 2", got)
	}
}
