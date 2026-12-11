//go:build caddygraphql

package plugin

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/caddyserver/caddy/v2"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	gqlplugin "github.com/frinknet/caddy-graphql/pkg/plugin"

	sqlitedb "github.com/frinknet/caddy-sqlite/pkg/database"
)

// sqliteBackend adapts a caddy-sqlite cluster to gqlplugin.Backend so the
// graphql handler can borrow this plugin's pool through Caddy's own module
// namespace (graphql.backends.sqlite).
//
// Module ID: graphql.backends.sqlite
type sqliteBackend struct {
	// Database is the attached database name (schema).
	Database string `json:"database,omitempty"`

	cluster *sqlitedb.Cluster
}

// CaddyModule returns the Caddy module information.
func (sqliteBackend) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "graphql.backends.sqlite",
		New: func() caddy.Module { return new(sqliteBackend) },
	}
}

// Provision opens the named cluster from the sqlite app.
func (b *sqliteBackend) Provision(ctx caddy.Context) error {
	appIface, err := ctx.App("sqlite")
	if err != nil {
		return err
	}
	engine, ok := appIface.(*Engine)
	if !ok {
		return fmt.Errorf("graphql: unexpected sqlite app type %T", appIface)
	}
	site, err := engine.Cluster(b.Database)
	if err != nil {
		return err
	}
	b.cluster = site.Cluster()
	return nil
}

func (b *sqliteBackend) Dialect() graphql.Dialect { return graphql.SQLite }

func (b *sqliteBackend) CanonicalSchema(n string) (string, bool) {
	return b.cluster.CanonicalSchema(n)
}

func (b *sqliteBackend) Anchor() *sql.DB { return b.cluster.Anchor() }

func (b *sqliteBackend) Runtime() graphql.Runtime {
	return &sqliteRuntime{cluster: b.cluster}
}

// sqliteRuntime adapts a caddy-sqlite cluster to graphql.Runtime.
type sqliteRuntime struct {
	cluster *sqlitedb.Cluster
}

func (r *sqliteRuntime) Query(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	return r.cluster.QueryCached(ctx, sqlText, args)
}

func (r *sqliteRuntime) Write(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*graphql.BatchResult, error) {
	res, err := r.cluster.WriteStmt(ctx, schema, sqlText, args, returnsRows)
	if err != nil {
		return nil, err
	}
	return &graphql.BatchResult{Rows: res.Rows, HasRows: res.HasRows, Affected: res.Affected}, nil
}

func (r *sqliteRuntime) GenFor(schema string) uint64 { return r.cluster.GenFor(schema) }

var _ gqlplugin.Backend = (*sqliteBackend)(nil)
var _ graphql.Runtime = (*sqliteRuntime)(nil)

func init() {
	caddy.RegisterModule(new(sqliteBackend))
}
