package database

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/frinknet/caddy-sqlite/pkg/cache"
)

func openTestCluster(t *testing.T, profile Profile) (*Cluster, string, string) {
	t.Helper()
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")
	mediaPath := filepath.Join(dir, "media.db")

	app := openFile(t, appPath)
	if _, err := app.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT, asset_id INTEGER)`); err != nil {
		t.Fatalf("create app: %v", err)
	}
	media := openFile(t, mediaPath)
	if _, err := media.Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`); err != nil {
		t.Fatalf("create media: %v", err)
	}

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: appPath}, {Schema: "media", Path: mediaPath}},
		[]string{"app", "media"},
		profile, nil)
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, appPath, mediaPath
}

func TestClusterReadsJoinAcrossSchemas(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond})

	if _, err := c.WriteStmt(context.Background(), "media", `INSERT INTO media.assets (name) VALUES ('logo')`, nil, false); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	if _, err := c.WriteStmt(context.Background(), "app",
		`INSERT INTO app.notes (body, asset_id) VALUES ('hello', 1)`, nil, false); err != nil {
		t.Fatalf("seed app: %v", err)
	}

	rows, err := c.QueryCached(context.Background(),
		`SELECT n.body, m.name FROM app.notes n JOIN media.assets m ON m.id = n.asset_id`, nil)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if len(rows) != 1 || rows[0]["name"] != "logo" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestClusterWritesRouteToTheirOwnSchema(t *testing.T) {
	c, appPath, mediaPath := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond})

	if _, err := c.WriteStmt(context.Background(), "app", `INSERT INTO app.notes (body) VALUES ('a')`, nil, false); err != nil {
		t.Fatalf("write app: %v", err)
	}
	if _, err := c.WriteStmt(context.Background(), "media", `INSERT INTO media.assets (name) VALUES ('m')`, nil, false); err != nil {
		t.Fatalf("write media: %v", err)
	}

	var appRows, mediaRows int
	if err := openFile(t, appPath).QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&appRows); err != nil {
		t.Fatalf("read app file: %v", err)
	}
	if err := openFile(t, mediaPath).QueryRow(`SELECT COUNT(*) FROM assets`).Scan(&mediaRows); err != nil {
		t.Fatalf("read media file: %v", err)
	}
	if appRows != 1 || mediaRows != 1 {
		t.Fatalf("files hold app=%d media=%d, want 1 each", appRows, mediaRows)
	}
}

func TestClusterUnknownSchemaIsAnError(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{})

	_, err := c.WriteStmt(context.Background(), "nope", `INSERT INTO nope.t (x) VALUES (1)`, nil, false)
	if err == nil {
		t.Fatal("expected an unknown schema to fail")
	}
	if !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClusterScratchWritesStayInMemory(t *testing.T) {
	c, appPath, _ := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond})
	ctx := context.Background()

	if _, err := c.WriteStmt(ctx, ScratchSchema, `CREATE TABLE hits (id INTEGER PRIMARY KEY, path TEXT)`, nil, false); err != nil {
		t.Fatalf("create scratch table: %v", err)
	}
	if _, err := c.WriteStmt(ctx, ScratchSchema, `INSERT INTO main.hits (path) VALUES ('/x')`, nil, false); err != nil {
		t.Fatalf("scratch write: %v", err)
	}

	rows, err := c.QueryDirect(ctx, `SELECT path FROM main.hits`, nil)
	if err != nil {
		t.Fatalf("scratch read: %v", err)
	}
	if len(rows) != 1 || rows[0]["path"] != "/x" {
		t.Fatalf("rows = %+v", rows)
	}

	var appTables int
	if err := openFile(t, appPath).QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'hits'`).Scan(&appTables); err != nil {
		t.Fatalf("read app file: %v", err)
	}
	if appTables != 0 {
		t.Fatal("scratch data leaked into a declared database file")
	}
}

func TestClusterWriteInvalidatesCachedReadsOfItsSchema(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 16})
	ctx := context.Background()

	if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body) VALUES ('a')`, nil, false); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := c.WriteStmt(ctx, "media", `INSERT INTO media.assets (name) VALUES ('logo')`, nil, false); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	if _, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil); err != nil {
		t.Fatalf("warm app: %v", err)
	}
	if _, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM media.assets`, nil); err != nil {
		t.Fatalf("warm media: %v", err)
	}
	appGen, mediaGen := c.GenFor("app"), c.GenFor("media")

	// A write to app moves app's counter and leaves media's alone.
	if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body) VALUES ('b')`, nil, false); err != nil {
		t.Fatalf("write app: %v", err)
	}
	if got := c.GenFor("app"); got != appGen+1 {
		t.Fatalf("app generation = %d, want %d", got, appGen+1)
	}
	if got := c.GenFor("media"); got != mediaGen {
		t.Fatalf("media generation = %d, want %d: a write to app must not touch media", got, mediaGen)
	}

	// The cached app read is invalidated...
	rows, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil)
	if err != nil {
		t.Fatalf("read app: %v", err)
	}
	if rows[0]["n"] != int64(2) {
		t.Fatalf("n = %v, want 2", rows[0]["n"])
	}
	// ...while the media read stays cached with the same count it saw before.
	rows, err = c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM media.assets`, nil)
	if err != nil {
		t.Fatalf("read media: %v", err)
	}
	if rows[0]["n"] != int64(1) {
		t.Fatalf("n = %v, want 1", rows[0]["n"])
	}
}

func TestClusterCrossSchemaReadInvalidatedByEitherSchema(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 16})
	ctx := context.Background()
	join := `SELECT COUNT(*) AS n FROM app.notes n JOIN media.assets a ON a.id = n.asset_id`

	if _, err := c.WriteStmt(ctx, "media", `INSERT INTO media.assets (name) VALUES ('logo')`, nil, false); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body, asset_id) VALUES ('a', 1)`, nil, false); err != nil {
		t.Fatalf("seed app: %v", err)
	}

	// A join naming both schemas is keyed by both counters, so a write to
	// either side must invalidate it.
	for _, schema := range []string{"app", "media"} {
		rows, err := c.QueryCached(ctx, join, nil)
		if err != nil {
			t.Fatalf("join: %v", err)
		}
		if rows[0]["n"] != int64(1) {
			t.Fatalf("n = %v, want 1", rows[0]["n"])
		}
		before := c.GenFor(schema)
		if _, err := c.WriteStmt(ctx, schema, "PRAGMA user_version", nil, false); err != nil {
			t.Fatalf("touch %s: %v", schema, err)
		}
		if got := c.GenFor(schema); got != before+1 {
			t.Fatalf("%s generation = %d, want %d", schema, got, before+1)
		}
	}

	// Both counters moved, so the cached join does not survive.
	if c.GenFor("app") == 0 || c.GenFor("media") == 0 {
		t.Fatal("both schemas must have a generation counter")
	}
}

func TestClusterCachesReadsUntilWrite(t *testing.T) {
	c, appPath, _ := openTestCluster(t, Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 16})
	ctx := context.Background()

	if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body) VALUES ('a')`, nil, false); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil); err != nil {
		t.Fatalf("warm: %v", err)
	}

	// A write that bypasses the cluster (another process, the sqlite3 CLI)
	// leaves the cache alone until something bumps the generation.
	if _, err := openFile(t, appPath).Exec(`INSERT INTO notes (body) VALUES ('lateral')`); err != nil {
		t.Fatalf("lateral write: %v", err)
	}

	rows, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil)
	if err != nil {
		t.Fatalf("cached read: %v", err)
	}
	if rows[0]["n"] != int64(1) {
		t.Fatalf("n = %v, want the cached 1", rows[0]["n"])
	}

	if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body) VALUES ('b')`, nil, false); err != nil {
		t.Fatalf("write: %v", err)
	}
	rows, err = c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil)
	if err != nil {
		t.Fatalf("read after write: %v", err)
	}
	if rows[0]["n"] != int64(3) {
		t.Fatalf("n = %v, want 3", rows[0]["n"])
	}
}

func TestClusterReadOnlyAttachmentRejectsWrites(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "media.db")
	openFile(t, mediaPath).Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY)`)

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "media", Path: mediaPath, ReadOnly: true}},
		nil,
		Profile{}, nil)
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	defer c.Close()

	// The cluster refuses it before SQLite sees it: a read-only schema has no writer.
	if _, err := c.WriteStmt(context.Background(), "media", `INSERT INTO media.assets (id) VALUES (1)`, nil, false); err == nil {
		t.Fatal("expected a write to a schema with no writer to fail")
	}

	if _, err := c.Anchor().Exec(`INSERT INTO media.assets (id) VALUES (1)`); err == nil {
		t.Fatal("expected SQLite to reject the write on a mode=ro attachment")
	}
}

func TestClusterTimeoutCapsStatements(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{Timeout: 20 * time.Millisecond})

	_, err := c.QueryDirect(context.Background(), `SELECT 1 AS n`, nil)
	if err != nil {
		t.Fatalf("fast query should succeed: %v", err)
	}

	// A deliberately slow statement: recursive CTE counting to 30 million.
	_, err = c.QueryDirect(context.Background(),
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 30000000) SELECT COUNT(*) FROM c`, nil)
	if err == nil {
		t.Fatal("expected the statement to hit the configured timeout")
	}
	if !strings.Contains(err.Error(), "deadline") && !strings.Contains(err.Error(), "cancel") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClusterConcurrentReadsAndWrites(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{BatchSize: 32, BatchTimeout: time.Millisecond, CacheTTL: time.Second, CacheMax: 64})
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := c.WriteStmt(ctx, "app", `INSERT INTO app.notes (body) VALUES ('x')`, nil, false); err != nil {
				t.Errorf("write: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := c.QueryCached(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil); err != nil {
				t.Errorf("read: %v", err)
			}
		}()
	}
	wg.Wait()

	rows, err := c.QueryDirect(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil)
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	if rows[0]["n"] != int64(20) {
		t.Fatalf("n = %v, want 20", rows[0]["n"])
	}
}

func BenchmarkAnchorQueryReusedConnection(b *testing.B) {
	attaches, _ := benchAttachFiles(b, 4)
	db, err := OpenDB(context.Background(), OpenConfig{Path: ":memory:", Attach: attaches})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := db.QueryRow(`SELECT COUNT(*) FROM db0.items`).Scan(new(int)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAnchorJoinParallel(b *testing.B) {
	attaches, _ := benchAttachFiles(b, 4)
	db, err := OpenDB(context.Background(), OpenConfig{Path: ":memory:", Attach: attaches})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM db0.items i JOIN db1.t x ON 1=1`).Scan(&n); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkClusterWriteParallel(b *testing.B) {
	attaches, main := benchAttachFiles(b, 3)
	cluster, err := OpenCluster(context.Background(), attaches,
		[]string{"db0", "db1", "db2"},
		Profile{BatchSize: 128, BatchTimeout: time.Millisecond}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer cluster.Close()
	_ = main

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := cluster.WriteStmt(context.Background(), "db1",
				`INSERT INTO db1.t (label) VALUES ('x')`, nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkClusterQueryCachedHit(b *testing.B) {
	attaches, _ := benchAttachFiles(b, 3)
	cluster, err := OpenCluster(context.Background(), attaches,
		[]string{"db0", "db1", "db2"},
		Profile{CacheTTL: time.Minute, CacheMax: 64}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer cluster.Close()

	ctx := context.Background()
	if _, err := cluster.QueryCached(ctx, `SELECT id, label FROM db0.items`, nil); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := cluster.QueryCached(ctx, `SELECT id, label FROM db0.items`, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestClusterPerSchemaProfileMergesForJoins(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")
	mediaPath := filepath.Join(dir, "media.db")
	openFile(t, appPath).Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY)`)
	openFile(t, mediaPath).Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY)`)

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: appPath}, {Schema: "media", Path: mediaPath}},
		[]string{"app", "media"},
		Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: 10 * time.Second, Timeout: time.Second},
		map[string]Profile{
			"app":   {CacheTTL: 30 * time.Second, Timeout: 2 * time.Second},
			"media": {CacheTTL: 2 * time.Second, Timeout: 50 * time.Millisecond},
		})
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	t.Cleanup(func() { c.Close() })

	if got := c.profileFor(c.schemasOf(`SELECT id FROM app.notes`), "").CacheTTL; got != 30*time.Second {
		t.Fatalf("app cache_ttl = %s, want 30s", got)
	}
	if got := c.profileFor(c.schemasOf(`SELECT id FROM media.assets`), "").CacheTTL; got != 2*time.Second {
		t.Fatalf("media cache_ttl = %s, want 2s", got)
	}
	if got := c.profileFor(c.schemasOf(`SELECT id FROM app.notes`), "").Timeout; got != 2*time.Second {
		t.Fatalf("app timeout = %s, want 2s", got)
	}

	// A join is bounded by the shortest TTL and the most generous timeout.
	join := c.profileFor(c.schemasOf(`SELECT a.id FROM app.notes a JOIN media.assets m ON m.id = a.id`), "")
	if join.CacheTTL != 2*time.Second {
		t.Fatalf("join cache_ttl = %s, want 2s (minimum)", join.CacheTTL)
	}
	if join.Timeout != 2*time.Second {
		t.Fatalf("join timeout = %s, want 2s (maximum)", join.Timeout)
	}

	// A schema the statement names but the cluster does not carry is ignored,
	// so an alias never widens the policy.
	alias := c.profileFor(c.schemasOf(`SELECT n.id FROM app.notes n`), "")
	if alias.CacheTTL != 30*time.Second {
		t.Fatalf("alias cache_ttl = %s, want the app value", alias.CacheTTL)
	}
}

func TestClusterUnqualifiedStatementUsesEngineTimeout(t *testing.T) {
	c, _, _ := openTestCluster(t, Profile{Timeout: 250 * time.Millisecond})
	if got := c.profileFor(c.schemasOf(`SELECT 1`), "").Timeout; got != 250*time.Millisecond {
		t.Fatalf("timeout = %s, want the engine default", got)
	}
}

func TestClusterCacheMaxIsPerSchemaInsideOneCache(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")
	mediaPath := filepath.Join(dir, "media.db")
	openFile(t, appPath).Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`)
	openFile(t, mediaPath).Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY, name TEXT)`)

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: appPath}, {Schema: "media", Path: mediaPath}},
		[]string{"app", "media"},
		Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 100},
		map[string]Profile{
			"app":   {BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 2},
			"media": {BatchSize: 8, BatchTimeout: 5 * time.Millisecond, CacheTTL: time.Minute, CacheMax: 100},
		})
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()

	if _, err := c.WriteStmt(ctx, "media", `INSERT INTO media.assets (id, name) VALUES (1, 'logo')`, nil, false); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	if _, err := c.QueryCached(ctx, `SELECT name FROM media.assets WHERE id = 1`, nil); err != nil {
		t.Fatalf("warm media: %v", err)
	}

	// Three distinct app reads against a two-entry budget: the oldest app
	// entry goes, and the media entry stays.
	for i := 1; i <= 3; i++ {
		if _, err := c.QueryCached(ctx, `SELECT body FROM app.notes WHERE id = `+itoa(i), nil); err != nil {
			t.Fatalf("read app %d: %v", i, err)
		}
	}
	if _, ok := c.cache.Get(cacheKeyFor(c, `SELECT body FROM app.notes WHERE id = 1`)); ok {
		t.Fatal("app exceeded its cache_max: its first entry must be evicted")
	}
	if _, ok := c.cache.Get(cacheKeyFor(c, `SELECT name FROM media.assets WHERE id = 1`)); !ok {
		t.Fatal("an app write to the cache must not evict a media entry")
	}
}

func cacheKeyFor(c *Cluster, sqlText string) uint64 {
	return cache.Key(c.foldGens(c.schemasOf(sqlText)), sqlText, nil)
}

func itoa(i int) string {
	return strconv.Itoa(i)
}

func TestClusterScratchIsSharedAcrossConnections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	db := openFile(t, path)
	db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY)`)
	db.Close()

	c, err := OpenCluster(context.Background(),
		[]Attach{
			{Schema: "app", Path: path},
			{Schema: ScratchAttachName(), Path: ScratchURI("alpha")},
		},
		[]string{"app", ScratchAttachName()},
		Profile{BatchSize: 8, BatchTimeout: 5 * time.Millisecond},
		nil)
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	defer c.Close()
	ctx := context.Background()

	// A write through one pooled connection must be visible to a read that
	// lands on another: the scratch is shared by the whole cluster.
	if _, err := c.WriteStmt(ctx, ScratchAttachName(),
		`CREATE TABLE IF NOT EXISTS temp.hits (id INTEGER PRIMARY KEY)`, nil, false); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := c.WriteStmt(ctx, ScratchAttachName(),
		`INSERT INTO temp.hits (id) VALUES (1)`, nil, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	rows, err := c.QueryDirect(ctx, `SELECT COUNT(*) AS n FROM temp.hits`, nil)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if rows[0]["n"] != int64(1) {
		t.Fatalf("count = %v, want 1: the scratch must be shared", rows[0]["n"])
	}
}

func TestClusterWithoutScratchHasNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	db := openFile(t, path)
	db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY)`)
	db.Close()

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: path}},
		[]string{"app"},
		Profile{}, nil)
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	defer c.Close()

	if _, err := c.QueryDirect(context.Background(), `SELECT COUNT(*) FROM temp.hits`, nil); err == nil {
		t.Fatal("a cluster with no temp block must have no scratch schema")
	}
}

func TestClusterCanonicalSchema(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")
	mediaPath := filepath.Join(dir, "media.db")
	db := openFile(t, appPath)
	db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY)`)
	db.Close()
	media := openFile(t, mediaPath)
	media.Exec(`CREATE TABLE assets (id INTEGER PRIMARY KEY)`)
	media.Close()

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: appPath}, {Schema: "media", Path: mediaPath}},
		[]string{"app", "media"},
		Profile{},
		map[string]Profile{
			"app":   {},
			"media": {},
		})
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	defer c.Close()

	// Declared names resolve case-insensitively.
	for _, want := range []string{"app", "media"} {
		if got, ok := c.CanonicalSchema(strings.ToUpper(want)); !ok || got != want {
			t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, true)", strings.ToUpper(want), got, ok, want)
		}
	}
	// Exact case still resolves.
	if got, ok := c.CanonicalSchema("app"); !ok || got != "app" {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, true)", "app", got, ok, "app")
	}
	// The scratch schema is always available, whatever its case.
	if got, ok := c.CanonicalSchema(ScratchSchema); !ok || got != ScratchSchema {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, true)", ScratchSchema, got, ok, ScratchSchema)
	}
	if got, ok := c.CanonicalSchema("TEMP"); !ok || got != ScratchSchema {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, true)", "TEMP", got, ok, ScratchSchema)
	}
	// Unknown names are not resolvable.
	if got, ok := c.CanonicalSchema("nope"); ok || got != "" {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, false)", "nope", got, ok, "")
	}
}
