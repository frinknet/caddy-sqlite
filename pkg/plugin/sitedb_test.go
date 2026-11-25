package plugin

import (
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
)

func parseSiteDBBlock(t *testing.T, body string) (*DBConfig, error) {
	t.Helper()
	takeSiteDBs()
	h := httpcaddyfile.Helper{Dispenser: caddyfile.NewTestDispenser(body)}
	_, err := parseSiteDB(h)
	dbs := takeSiteDBs()
	if err != nil {
		return nil, err
	}
	if len(dbs) != 1 {
		t.Fatalf("recorded %d declarations, want 1", len(dbs))
	}
	return dbs[0], nil
}

func TestSiteDBRecordsDeclaration(t *testing.T) {
	cfg, err := parseSiteDBBlock(t, `sqlite_db shop /var/lib/caddy/shop.db {
	cache_ttl 30s
	batch_size 32
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Name != "shop" || cfg.Path != "/var/lib/caddy/shop.db" {
		t.Fatalf("name/path = %q/%q", cfg.Name, cfg.Path)
	}
	if cfg.CacheTTL == nil || *cfg.CacheTTL != 30*time.Second {
		t.Fatalf("cache_ttl = %v", cfg.CacheTTL)
	}
	if cfg.BatchSize == nil || *cfg.BatchSize != 32 {
		t.Fatalf("batch_size = %v", cfg.BatchSize)
	}
}

func TestSiteDBRejectsBadBlocks(t *testing.T) {
	cases := []string{
		`sqlite_db shop /tmp/shop.db { nope 1 }`,
		`sqlite_db shop /tmp/shop.db { cache_ttl nonsense }`,
		`sqlite_db shop /tmp/shop.db { batch_timeout 0s }`,
		`sqlite_db main`,
		`sqlite_db`,
	}
	for _, body := range cases {
		if _, err := parseSiteDBBlock(t, body); err == nil {
			t.Fatalf("expected %q to be rejected", body)
		}
	}
}

func TestProfileInheritsAndOverrides(t *testing.T) {
	engine := EngineConfig{
		BatchSize:    128,
		BatchTimeout: 5 * time.Millisecond,
		CacheTTL:     5 * time.Second,
		CacheMax:     1000,
		Timeout:      30 * time.Second,
	}
	ttl := 2 * time.Second
	batch := 16

	inherited := engine.profile(&DBConfig{Name: "shop", Path: "/tmp/shop.db"})
	if inherited.CacheTTL != 5*time.Second || inherited.BatchSize != 128 || inherited.Timeout != 30*time.Second {
		t.Fatalf("inherited = %+v", inherited)
	}

	overridden := engine.profile(&DBConfig{Name: "shop", CacheTTL: &ttl, BatchSize: &batch})
	if overridden.CacheTTL != 2*time.Second {
		t.Fatalf("cache_ttl = %s, want 2s", overridden.CacheTTL)
	}
	if overridden.BatchSize != 16 {
		t.Fatalf("batch_size = %d, want 16", overridden.BatchSize)
	}
	if overridden.CacheMax != 1000 || overridden.Timeout != 30*time.Second {
		t.Fatalf("unnamed knobs must keep the engine default: %+v", overridden)
	}
}

func TestMergeDBsRejectsDuplicates(t *testing.T) {
	global := []*DBConfig{{Name: "app", Path: "/tmp/app.db"}}

	if _, err := mergeDBs(global, []*DBConfig{{Name: "app", Path: "/tmp/other.db"}}); err == nil {
		t.Fatal("a schema name declared twice must be rejected")
	}
	if _, err := mergeDBs(global, []*DBConfig{{Name: "other", Path: "/tmp/app.db"}}); err == nil {
		t.Fatal("two schemas pointing at one file must be rejected")
	}
	got, err := mergeDBs(global, []*DBConfig{{Name: "shop", Path: "/tmp/shop.db"}})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("merged %d declarations, want 2", len(got))
	}
}

func TestGlobalWithoutDBsIsAllowed(t *testing.T) {
	p, err := parseGlobal(t, `sqlite { timeout 12s }`)
	if err != nil {
		t.Fatalf("a global block with no db must parse: %v", err)
	}
	if p.engine.Timeout != 12*time.Second {
		t.Fatalf("timeout = %s", p.engine.Timeout)
	}
	if len(p.dbs) != 0 {
		t.Fatalf("dbs = %d, want 0", len(p.dbs))
	}
}

func TestPerDBKnobsInGlobalBlock(t *testing.T) {
	p, err := parseGlobal(t, `sqlite {
	cache_ttl 5s
	db app /tmp/app.db {
		cache_ttl 45s
		timeout 2s
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.dbs) != 1 {
		t.Fatalf("dbs = %d", len(p.dbs))
	}
	got := p.engine.profile(p.dbs[0])
	if got.CacheTTL != 45*time.Second {
		t.Fatalf("cache_ttl = %s, want 45s", got.CacheTTL)
	}
	if got.Timeout != 2*time.Second {
		t.Fatalf("timeout = %s, want 2s", got.Timeout)
	}
}
