package plugin

import (
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

// parseClusterBlock runs the global `sqlite` option over body, which may hold
// any number of `database` blocks, and returns the first one recorded.
func parseClusterBlock(t *testing.T, body string) (*clusterDecl, error) {
	t.Helper()
	takeClusters()
	d := caddyfile.NewTestDispenser(body)
	if _, err := ParseGlobalOption(d, nil); err != nil {
		return nil, err
	}
	decls := takeClusters()
	if len(decls) == 0 {
		t.Fatal("nothing was recorded")
	}
	if len(decls) > 1 {
		t.Fatalf("recorded %d databases, want 1", len(decls))
	}
	return decls[0], nil
}

func TestClusterParsesDatabasesAndDefaults(t *testing.T) {
	decl, err := parseClusterBlock(t, `sqlite {
	database alpha {
		cache_ttl 30s
		cache_max 500
		batch_size 16
		timeout 2s
		attach app /var/lib/caddy/app.db {
			migrate /srv/migrations
			cache_ttl 60s
		}
		attach media /var/lib/caddy/media.db
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if decl.name != "alpha" {
		t.Fatalf("name = %q", decl.name)
	}
	if decl.defaults.CacheTTL != 30*time.Second || decl.defaults.CacheMax != 500 || decl.defaults.BatchSize != 16 {
		t.Fatalf("defaults = %+v", decl.defaults)
	}
	if len(decl.dbs) != 2 {
		t.Fatalf("dbs = %d, want 2", len(decl.dbs))
	}

	if got := decl.defaults.profile(decl.dbs[0]); got.CacheTTL != 60*time.Second {
		t.Fatalf("app cache_ttl = %s, want the db override 60s", got.CacheTTL)
	}
	if got := decl.defaults.profile(decl.dbs[1]); got.CacheTTL != 30*time.Second {
		t.Fatalf("media cache_ttl = %s, want the database default 30s", got.CacheTTL)
	}
}

func TestClusterRejections(t *testing.T) {
	cases := map[string]string{
		"spaced name": `sqlite {
	database two words {
		attach app /tmp/a.db
	}
}`,
		"no db": `sqlite {
	database alpha {
		cache_ttl 5s
	}
}`,
		"bad knob": `sqlite {
	database alpha {
		nope 1
		attach app /tmp/a.db
	}
}`,
		"bad cache_max": `sqlite {
	database alpha {
		cache_max -1
		attach app /tmp/a.db
	}
}`,
		"same name twice": `sqlite {
	database alpha {
		attach app /tmp/a.db
		attach app /tmp/b.db
	}
}`,
		"same file twice": `sqlite {
	database alpha {
		attach one /tmp/a.db
		attach two /tmp/a.db
	}
}`,
		"scratch is built in": `sqlite {
	database alpha {
		attach temp {
			migrate /srv/scratch
		}
	}
}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseClusterBlock(t, body); err == nil {
				t.Fatalf("expected %s to be rejected", name)
			}
		})
	}
}

func TestHandlerClusterOption(t *testing.T) {
	m, err := parseHandler(t, `sqlite {
	database alpha
	query   "SELECT 1"
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Cluster != "alpha" {
		t.Fatalf("Cluster = %q, want alpha", m.Cluster)
	}

	m, err = parseHandler(t, `sqlite {
	query "SELECT 1"
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.Cluster != "" {
		t.Fatalf("Cluster = %q, want empty", m.Cluster)
	}

	errText := ""
	if _, err := parseHandler(t, `sqlite {
	database
	query "SELECT 1"
}`); err != nil {
		errText = err.Error()
	}
	if errText == "" {
		t.Fatal("a database with no name must be rejected")
	}
}

func TestHandlerClusterDeclaration(t *testing.T) {
	m, err := parseHandler(t, `sqlite {
	database alpha {
		attach app /var/lib/caddy/app.db
	}
}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !m.decl {
		t.Fatal("a block with a database body must be a declaration")
	}
	if m.Query != "" {
		t.Fatalf("a declaration must not carry a query, got %q", m.Query)
	}
	decls := takeClusters()
	if len(decls) != 1 || decls[0].name != "alpha" {
		t.Fatalf("recorded %d databases, want one named alpha", len(decls))
	}

	// A declaration cannot also run a statement.
	if _, err := parseHandler(t, `sqlite {
	database alpha {
		attach app /var/lib/caddy/app.db
	}
	query "SELECT 1"
}`); err == nil {
		t.Fatal("a database declaration cannot also run a query")
	}
}

func TestClusterDeclarationInGlobalAndSiteShareOneName(t *testing.T) {
	takeClusters()
	d := caddyfile.NewTestDispenser(`sqlite {
	database alpha {
		attach app /tmp/app.db
	}
}`)
	if _, err := ParseGlobalOption(d, nil); err != nil {
		t.Fatalf("global parse: %v", err)
	}
	if _, err := parseHandler(t, `sqlite {
	database alpha {
		attach other /tmp/other.db
	}
}`); err != nil {
		t.Fatalf("site parse: %v", err)
	}
	decls := takeClusters()
	if len(decls) != 2 {
		t.Fatalf("recorded %d declarations, want 2", len(decls))
	}
	for _, decl := range decls {
		if decl.name != "alpha" {
			t.Fatalf("declaration named %q, want alpha", decl.name)
		}
	}
}

func TestClusterNameAllowsAnyNonSpaceString(t *testing.T) {
	for _, name := range []string{"main", "shop-1", "a.b", "UPPER", "123", "with-dash"} {
		decl, err := parseClusterBlock(t, `sqlite {
	database `+name+` {
		attach app /tmp/app.db
	}
}`)
		if err != nil {
			t.Fatalf("database %q: %v", name, err)
		}
		if decl.name != name {
			t.Fatalf("name = %q, want %q", decl.name, name)
		}
	}

	if _, err := parseClusterBlock(t, `sqlite {
	database "two words" {
		attach app /tmp/app.db
	}
}`); err == nil {
		t.Fatal("a database name with a space must be rejected")
	}
}
