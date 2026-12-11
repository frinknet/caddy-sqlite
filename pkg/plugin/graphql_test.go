//go:build caddygraphql

package plugin

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	"github.com/frinknet/caddy-sqlite/pkg/database"
)

func openAdapterCluster(t *testing.T) (*database.Cluster, func()) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	db, err := database.OpenDB(context.Background(), database.OpenConfig{Path: path})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT)`); err != nil {
		t.Fatalf("create notes: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	c, err := database.OpenCluster(context.Background(),
		[]database.Attach{{Schema: "app", Path: path}},
		[]string{"app"},
		database.Profile{},
		map[string]database.Profile{"app": {}})
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	return c, func() { c.Close() }
}

func TestSqliteBackendDialectAndAnchor(t *testing.T) {
	cluster, cleanup := openAdapterCluster(t)
	defer cleanup()

	b := &sqliteBackend{Database: "app", cluster: cluster}
	if b.Dialect() != graphql.SQLite {
		t.Fatalf("Dialect() = %v, want graphql.SQLite", b.Dialect())
	}
	if b.Anchor() != cluster.Anchor() {
		t.Fatal("Anchor() does not return the cluster's pool")
	}
	if got, ok := b.CanonicalSchema("APP"); !ok || got != "app" {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, true)", "APP", got, ok, "app")
	}
	if got, ok := b.CanonicalSchema("nope"); ok || got != "" {
		t.Fatalf("CanonicalSchema(%q) = (%q, %v), want (%q, false)", "nope", got, ok, "")
	}
}

func TestSqliteRuntimeDelegates(t *testing.T) {
	cluster, cleanup := openAdapterCluster(t)
	defer cleanup()
	ctx := context.Background()

	r := &sqliteRuntime{cluster: cluster}

	// Query delegates to QueryCached.
	if _, err := r.Query(ctx, `SELECT COUNT(*) AS n FROM app.notes`, nil); err != nil {
		t.Fatalf("Query: %v", err)
	}

	// Write delegates to WriteStmt and bumps the generation.
	before := cluster.GenFor("app")
	if _, err := r.Write(ctx, "app", `INSERT INTO app.notes (body) VALUES ('a')`, nil, false); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := cluster.GenFor("app"); got != before+1 {
		t.Fatalf("GenFor(app) = %d, want %d", got, before+1)
	}

	// GenFor reports the per-schema counter.
	if got := r.GenFor("app"); got != before+1 {
		t.Fatalf("GenFor(app) = %d, want %d", got, before+1)
	}
}
