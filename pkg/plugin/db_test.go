package plugin

import (
	"context"
	"database/sql"
	"github.com/frinknet/caddy-sqlite/pkg/database"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"go.uber.org/zap"
)

func parseGlobal(t *testing.T, body string) (*pendingConfig, error) {
	t.Helper()
	takeClusters()
	d := caddyfile.NewTestDispenser(body)
	if _, err := ParseGlobalOption(d, nil); err != nil {
		return nil, err
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	return pending, nil
}

func TestParseGlobalDefaults(t *testing.T) {
	p, err := parseGlobal(t, `sqlite {
	database main {
		attach app /var/lib/caddy/app.db
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.engine.BatchSize != defaultBatchSize {
		t.Fatalf("batch_size = %d, want %d", p.engine.BatchSize, defaultBatchSize)
	}
	if p.engine.BatchTimeout != defaultBatchTimeout {
		t.Fatalf("batch_timeout = %s", p.engine.BatchTimeout)
	}
	if p.engine.CacheTTL != defaultCacheTTL || p.engine.CacheMax != defaultCacheMax {
		t.Fatalf("cache defaults = %s/%d", p.engine.CacheTTL, p.engine.CacheMax)
	}
	if p.engine.Timeout != 0 {
		t.Fatalf("timeout = %s, want disabled by default", p.engine.Timeout)
	}
	decls := takeClusters()
	if len(decls) != 1 || len(decls[0].dbs) != 1 {
		t.Fatalf("databases = %+v", decls)
	}
	attach := decls[0].dbs[0]
	if attach.Name != "app" || attach.Path != "/var/lib/caddy/app.db" {
		t.Fatalf("attach = %+v", attach)
	}
	if attach.ReadOnly {
		t.Fatal("attach should be writable by default")
	}
}

func TestParseGlobalEngineKnobs(t *testing.T) {
	p, err := parseGlobal(t, `sqlite {
	batch_size    32
	batch_timeout 10ms
	cache_ttl     30s
	cache_max     64
	timeout       2s

	database main {
		attach app /tmp/app.db
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.engine.BatchSize != 32 || p.engine.BatchTimeout != 10*time.Millisecond {
		t.Fatalf("batching = %d/%s", p.engine.BatchSize, p.engine.BatchTimeout)
	}
	if p.engine.CacheTTL != 30*time.Second || p.engine.CacheMax != 64 {
		t.Fatalf("cache = %s/%d", p.engine.CacheTTL, p.engine.CacheMax)
	}
	if p.engine.Timeout != 2*time.Second {
		t.Fatalf("timeout = %s", p.engine.Timeout)
	}
}

func TestProvisionBareGlobalBlock(t *testing.T) {
	// A defaults-only global block declares no databases anywhere. Per the
	// README it only asserts the app exists, so provisioning must succeed with
	// an empty engine rather than fail with "no database declared".
	takeClusters()
	d := caddyfile.NewTestDispenser(`sqlite {
	batch_size    128
	batch_timeout 5ms
	cache_ttl     5s
	cache_max     1000
	timeout       30s
}`)
	if _, err := ParseGlobalOption(d, nil); err != nil {
		t.Fatalf("parse: %v", err)
	}

	m := new(Engine)
	if err := m.Provision(caddy.Context{}); err != nil {
		t.Fatalf("provision a bare global block: %v", err)
	}
	t.Cleanup(m.cleanup)

	if len(m.clusters) != 0 || len(m.order) != 0 || m.fallback != nil {
		t.Fatalf("empty engine should have no clusters: clusters=%d order=%d fallback=%v",
			len(m.clusters), len(m.order), m.fallback)
	}
	if m.engine.BatchSize != 128 || m.engine.CacheMax != 1000 {
		t.Fatalf("engine defaults = %+v", m.engine)
	}
	// Any handler that asks for a database must get a clear error, not a nil
	// runtime: the app exists but serves no schema.
	if _, err := m.Cluster(""); err == nil {
		t.Fatal("an empty engine must reject an unnamed cluster lookup")
	}
	if _, err := m.Cluster("main"); err == nil {
		t.Fatal("an empty engine must reject a named cluster lookup")
	}
}

func TestParseGlobalDBOptions(t *testing.T) {
	_, err := parseGlobal(t, `sqlite {
	database main {
		attach app /var/lib/caddy/app.db {
			migrate  /srv/www/migrations
			optimize 24h
			backup {
				schedule 0 3 * * *
				dir      /srv/backups
				retain   7
			}
		}

		attach media /srv/media.db {
			readonly
		}
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	decls := takeClusters()
	if len(decls) != 1 || len(decls[0].dbs) != 2 {
		t.Fatalf("databases = %+v", decls)
	}
	dbs := decls[0].dbs
	app := dbs[0]
	if app.MigrateDir != "/srv/www/migrations" {
		t.Fatalf("migrate = %q", app.MigrateDir)
	}
	if app.Optimize != 24*time.Hour {
		t.Fatalf("optimize = %s", app.Optimize)
	}
	if app.Backup == nil {
		t.Fatal("backup missing")
	}
	if app.Backup.Schedule != "0 3 * * *" {
		t.Fatalf("schedule = %q, want the whole five-field expression", app.Backup.Schedule)
	}
	if app.Backup.Dir != "/srv/backups" || app.Backup.Retain != 7 {
		t.Fatalf("backup = %+v", app.Backup)
	}
	if app.Backup.Name != "app" {
		t.Fatalf("backup name = %q, want the schema name", app.Backup.Name)
	}
	if !dbs[1].ReadOnly {
		t.Fatal("media should be read-only")
	}
}

func TestParseGlobalRejections(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"unknown attach option", `sqlite {
	database main {
		attach app /tmp/a.db {
			nope 1
		}
	}
}`},
		{"attach batch_size out of range", `sqlite {
	database main {
		attach app /tmp/a.db {
			batch_size 0
		}
	}
}`},
		{"attach timeout bad", `sqlite {
	database main {
		attach app /tmp/a.db {
			timeout nonsense
		}
	}
}`},
		{"unknown engine option", `sqlite {
	nope 1
	database main {
		attach app /tmp/a.db
	}
}`},
		{"duplicate name", `sqlite {
	database main {
		attach app /tmp/a.db
		attach app /tmp/b.db
	}
}`},
		{"duplicate path", `sqlite {
	database main {
		attach app  /tmp/a.db
		attach app2 /tmp/a.db
	}
}`},
		{"bad name", `sqlite {
	database main {
		attach 9bad /tmp/a.db
	}
}`},
		{"reserved main", `sqlite {
	database main {
		attach main /tmp/a.db
	}
}`},
		{"reserved underscore", `sqlite {
	database main {
		attach _ /tmp/a.db
	}
}`},
		{"reserved temp", `sqlite {
	database main {
		attach temp /tmp/a.db
	}
}`},
		{"bad batch size", `sqlite {
	batch_size 0
	database main {
		attach app /tmp/a.db
	}
}`},
		{"bad batch timeout", `sqlite {
	batch_timeout 5s
	database main {
		attach app /tmp/a.db
	}
}`},
		{"bad backup method", `sqlite {
	database main {
		attach app /tmp/a.db {
			backup {
				method cp
				schedule @daily
				dir /tmp/backups
			}
		}
	}
}`},
		{"bad retain", `sqlite {
	database main {
		attach app /tmp/a.db {
			backup {
				schedule @daily
				dir /tmp/backups
				retain -1
			}
		}
	}
}`},
		{"bad timeout", `sqlite {
	timeout nonsense
	database main {
		attach app /tmp/a.db
	}
}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseGlobal(t, c.body); err == nil {
				t.Fatalf("expected %s to be rejected", c.name)
			}
		})
	}
}

func TestParseGlobalKeepsPlaceholderLiteral(t *testing.T) {
	_, err := parseGlobal(t, `sqlite {
	database main {
		attach app {env.CADDYSQLITE_TEST_DB}
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	decls := takeClusters()
	if len(decls) != 1 || len(decls[0].dbs) != 1 {
		t.Fatalf("databases = %+v", decls)
	}
	if decls[0].dbs[0].Path != "{env.CADDYSQLITE_TEST_DB}" {
		t.Fatalf("path = %q, want the plugin to keep it literal (Caddy expands {$VAR})", decls[0].dbs[0].Path)
	}
}

func TestOpenSiteRejectsEmptyPath(t *testing.T) {
	defaults := EngineConfig{BatchSize: 8, BatchTimeout: time.Millisecond, CacheTTL: time.Minute, CacheMax: 64}
	engine := &Engine{
		engine:   defaults,
		log:      zap.NewNop(),
		clusters: map[string]*clusterRuntime{},
		byName:   map[string]bool{},
	}
	_, err := engine.openSite(context.Background(), "empty", defaults, []*AttachConfig{{Name: "app", Path: ""}}, nil)
	if err == nil || !strings.Contains(err.Error(), "path is empty") {
		t.Fatalf("err = %v, want a path-is-empty error", err)
	}
}

func TestOptimizeDefaultsAndDisable(t *testing.T) {
	cases := []struct {
		name string
		body string
		want time.Duration
	}{
		{"bare takes the daily default", `sqlite {
	database main {
		attach app /tmp/a.db {
			optimize
		}
	}
}`, defaultOptimizeInterval},
		{"explicit interval", `sqlite {
	database main {
		attach app /tmp/a.db {
			optimize 6h
		}
	}
}`, 6 * time.Hour},
		{"zero disables", `sqlite {
	database main {
		attach app /tmp/a.db {
			optimize 0
		}
	}
}`, 0},
		{"absent stays off", `sqlite {
	database main {
		attach app /tmp/a.db
	}
}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseGlobal(t, c.body); err != nil {
				t.Fatalf("parse: %v", err)
			}
			decls := takeClusters()
			if len(decls) != 1 || len(decls[0].dbs) != 1 {
				t.Fatalf("databases = %+v", decls)
			}
			if got := decls[0].dbs[0].Optimize; got != c.want {
				t.Fatalf("optimize = %s, want %s", got, c.want)
			}
		})
	}

	if _, err := parseGlobal(t, `sqlite {
	database main {
		attach app /tmp/a.db {
			optimize nonsense
		}
	}
}`); err == nil {
		t.Fatal("a non-duration must be rejected")
	}
}

func TestOptimizeOnConnBoundsAndRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opt.db")
	db, err := database.OpenDB(context.Background(), database.OpenConfig{Path: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i := 0; i < 50; i++ {
		if _, err := db.Exec(`INSERT INTO items (label) VALUES (?)`, "x"); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := db.Exec(`CREATE INDEX items_label ON items(label)`); err != nil {
		t.Fatalf("index: %v", err)
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	if err := maintainOnConn(ctx, conn); err != nil {
		t.Fatalf("optimizeOnConn: %v", err)
	}

	var limit int
	if err := conn.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		t.Fatalf("read analysis_limit: %v", err)
	}
	if limit != optimizeAnalysisLimit {
		t.Fatalf("analysis_limit = %d, want %d", limit, optimizeAnalysisLimit)
	}
}

func TestEngineCleanupRunsFinalOptimize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opt.db")
	handle, err := database.OpenDB(context.Background(), database.OpenConfig{Path: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := handle.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create: %v", err)
	}

	runtime := &clusterRuntime{
		dbs:         []*AttachConfig{{Name: "app", Path: path, Optimize: time.Hour}},
		handles:     []*sql.DB{handle},
		handlesByDB: map[string]*sql.DB{"app": handle},
	}
	m := &Engine{order: []*clusterRuntime{runtime}, clusters: map[string]*clusterRuntime{}}
	m.cleanup()

	if err := handle.Ping(); err == nil {
		t.Fatal("cleanup should have closed the maintenance handle")
	}
}

func TestRunOptimizeStopsOnSignal(t *testing.T) {
	engine := newTestEngine(t, testProfile())
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		runOptimize(stop, engine.testSite().Cluster().Anchor(), 5*time.Millisecond, nil)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)
	close(stop)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runOptimize did not return after its stop channel closed")
	}
}

func FuzzParseGlobalOption(f *testing.F) {
	seeds := []string{
		`sqlite {
	database main {
		attach app /tmp/app.db
	}
}`,
		`sqlite {
	batch_size    32
	batch_timeout 10ms
	cache_ttl     30s
	cache_max     64
	timeout       2s

	database main {
		attach app /tmp/app.db {
			migrate  /srv/migrations
			optimize 24h
			backup {
				schedule 0 3 * * *
				dir      /srv/backups
				retain   7
			}
		}
		attach media /tmp/media.db {
			readonly
		}
	}
}`,
		`sqlite {`,
		`sqlite { database main { attach } }`,
		`sqlite { database main { attach main } }`,
		`sqlite { database main { attach temp /x } }`,
		`sqlite { database main { attach app /x attach app /y } }`,
		`sqlite { batch_size }`,
		`sqlite { batch_size 99999 database main { attach app /x } }`,
		`sqlite { timeout }`,
		`sqlite { database main { attach app /x { backup { } } }`,
		`sqlite { database main { attach app /x { backup { method } } }`,
		``,
		`{`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, cfg string) {
		d := caddyfile.NewTestDispenser(cfg)
		if _, err := ParseGlobalOption(d, nil); err != nil {
			return
		}
		pendingMu.Lock()
		p := pending
		pendingMu.Unlock()
		if p == nil {
			t.Fatal("a successful parse left nothing pending")
		}
		for _, db := range p.dbs {
			if db.Name == "" {
				t.Fatal("a parsed database has no name")
			}
			if db.Name != "temp" && db.Path == "" {
				t.Fatalf("database %q has no path", db.Name)
			}
		}
	})
}

func TestClustersAreIsolated(t *testing.T) {
	dir := t.TempDir()
	shopPath := filepath.Join(dir, "shop.db")
	ordersPath := filepath.Join(dir, "orders.db")
	for _, p := range []string{shopPath, ordersPath} {
		db, err := database.OpenDB(context.Background(), database.OpenConfig{Path: p})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT)`); err != nil {
			t.Fatalf("create: %v", err)
		}
		db.Close()
	}

	defaults := EngineConfig{BatchSize: 8, BatchTimeout: time.Millisecond, CacheTTL: time.Minute, CacheMax: 64}
	engine := &Engine{
		engine:   defaults,
		log:      zap.NewNop(),
		clusters: map[string]*clusterRuntime{},
		byName:   map[string]bool{},
	}
	shop, err := engine.openSite(context.Background(), "alpha", defaults, []*AttachConfig{{Name: "shop", Path: shopPath}}, nil)
	if err != nil {
		t.Fatalf("open alpha: %v", err)
	}
	orders, err := engine.openSite(context.Background(), "beta", defaults, []*AttachConfig{{Name: "orders", Path: ordersPath}}, nil)
	if err != nil {
		t.Fatalf("open beta: %v", err)
	}
	engine.clusters["alpha"], engine.clusters["beta"] = shop, orders
	engine.byName["shop"], engine.byName["orders"] = true, true
	t.Cleanup(func() { engine.cleanup() })

	if got, err := engine.Cluster("alpha"); err != nil || got != shop {
		t.Fatalf("Cluster(alpha) = %p, %v", got, err)
	}
	if got, err := engine.Cluster("beta"); err != nil || got != orders {
		t.Fatalf("Cluster(beta) = %p, %v", got, err)
	}
	if _, err := engine.Cluster("gamma"); err == nil {
		t.Fatal("an unknown cluster must be an error")
	}
	if shop.Cluster() == orders.Cluster() {
		t.Fatal("each cluster must get its own pool")
	}
	if _, err := shop.Cluster().WriteStmt(context.Background(), "shop", `INSERT INTO shop.t (body) VALUES ('x')`, nil, false); err != nil {
		t.Fatalf("write shop: %v", err)
	}
	// The beta pool does not attach alpha's file.
	if _, err := orders.Cluster().QueryDirect(context.Background(), `SELECT id FROM shop.t`, nil); err == nil {
		t.Fatal("a cluster must not see another cluster's schema")
	}
	if !engine.byName["shop"] {
		t.Fatal("shop must be recorded as a declared schema")
	}
}

// Two clusters may declare the same schema name: each has its own pool and
// attaches its own file, so the name is only resolved inside its own cluster.
func TestSameSchemaNameAcrossClusters(t *testing.T) {
	defaults := EngineConfig{BatchSize: 8, BatchTimeout: time.Millisecond, CacheTTL: time.Minute, CacheMax: 64}
	engine := &Engine{
		engine:   defaults,
		log:      zap.NewNop(),
		clusters: map[string]*clusterRuntime{},
		byName:   map[string]bool{},
	}
	open := func(name, path string) *clusterRuntime {
		r, err := engine.openSite(context.Background(), name, defaults, []*AttachConfig{{Name: "core", Path: path}}, nil)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		return r
	}
	one := open("one", filepath.Join(t.TempDir(), "one.db"))
	two := open("two", filepath.Join(t.TempDir(), "two.db"))
	engine.clusters["one"], engine.clusters["two"] = one, two
	engine.byName["core"] = true
	t.Cleanup(func() { engine.cleanup() })

	if one == two {
		t.Fatal("each cluster must get its own runtime")
	}
	if !engine.byName["core"] {
		t.Fatal("a shared schema name must still be recorded as declared")
	}
}

// Provision accepts two clusters that declare the same schema name: each cluster
// attaches its own file, so the name never collides at runtime.
func TestProvisionSameSchemaAcrossClusters(t *testing.T) {
	takeClusters()
	pendingMu.Lock()
	pending = nil
	pendingMu.Unlock()

	dir := t.TempDir()
	defaults := EngineConfig{BatchSize: 8, BatchTimeout: time.Millisecond, CacheTTL: time.Minute, CacheMax: 64}
	recordCluster(&clusterDecl{
		name:     "alpha",
		defaults: defaults,
		dbs:      []*AttachConfig{{Name: "core", Path: filepath.Join(dir, "alpha.db")}},
	})
	recordCluster(&clusterDecl{
		name:     "beta",
		defaults: defaults,
		dbs:      []*AttachConfig{{Name: "core", Path: filepath.Join(dir, "beta.db")}},
	})

	m := new(Engine)
	ctx := caddy.Context{Context: context.Background()}
	if err := m.Provision(ctx); err != nil {
		t.Fatalf("two clusters sharing a schema name must provision: %v", err)
	}
	t.Cleanup(m.cleanup)

	if !m.byName["core"] {
		t.Fatal("the shared schema name must be recorded as declared")
	}
	if m.clusters["alpha"] == nil || m.clusters["beta"] == nil {
		t.Fatalf("both clusters must be provisioned: %+v", m.clusters)
	}
	if m.clusters["alpha"] == m.clusters["beta"] {
		t.Fatal("each cluster must get its own runtime")
	}
}

func TestHandlerRejectsAnotherClustersSchema(t *testing.T) {
	engine := newTestEngine(t, testProfile())
	other := &clusterRuntime{name: "other"}
	engine.clusters["other"] = other

	m := &SQLite{Query: `SELECT body FROM app.notes`, engine: engine, site: other, log: zap.NewNop()}
	err := m.checkSiteSchemas()
	if err == nil || !strings.Contains(err.Error(), "not declared by this database") {
		t.Fatalf("expected a cross-cluster error, got %v", err)
	}

	m = &SQLite{Query: `SELECT body FROM app.notes`, engine: engine, site: engine.testSite(), log: zap.NewNop()}
	if err := m.checkSiteSchemas(); err != nil {
		t.Fatalf("the declaring cluster must be allowed: %v", err)
	}

	// A name no cluster declares may be a table alias, so it is not an error
	// here; a real reference to an undeclared schema fails when it runs.
	m = &SQLite{Query: `SELECT i.body FROM app.notes i`, engine: engine, site: engine.testSite(), log: zap.NewNop()}
	if err := m.checkSiteSchemas(); err != nil {
		t.Fatalf("an alias must not be treated as a schema: %v", err)
	}
}

// A route may use a schema its own cluster declares even when another cluster
// declares a schema with the same name: the name resolves inside its own pool.
func TestHandlerAllowsSharedSchemaNameInOwnCluster(t *testing.T) {
	engine := newTestEngine(t, testProfile())
	other := &clusterRuntime{name: "other", dbs: []*AttachConfig{{Name: "app", Path: "/tmp/other.db"}}}
	engine.clusters["other"] = other
	engine.byName["app"] = true

	m := &SQLite{Query: `SELECT body FROM app.notes`, engine: engine, site: engine.testSite(), log: zap.NewNop()}
	if err := m.checkSiteSchemas(); err != nil {
		t.Fatalf("a schema the route's own cluster declares must be allowed: %v", err)
	}
}

func TestScratchIsPerPool(t *testing.T) {
	dir := t.TempDir()
	open := func(name string) *database.Cluster {
		path := filepath.Join(dir, name+".db")
		db, err := database.OpenDB(context.Background(), database.OpenConfig{Path: path})
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		db.Close()
		c, err := database.OpenCluster(context.Background(),
			[]database.Attach{{Schema: name, Path: path}}, []string{name}, database.Profile{}, nil)
		if err != nil {
			t.Fatalf("cluster %s: %v", name, err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	a, b := open("a"), open("b")

	if _, err := a.Anchor().Exec(`CREATE TABLE scratch_marker (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create in a's scratch: %v", err)
	}
	// The temp schema is per pool, so b's pool never sees a's table.
	if _, err := b.QueryDirect(context.Background(), `SELECT id FROM temp.scratch_marker`, nil); err == nil {
		t.Fatal("a temp table in one pool must not be visible in another")
	}
}
