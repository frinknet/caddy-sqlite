package plugin

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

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

func (b *sqliteBackend) Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*graphql.Table, error) {
	out := make(map[string]*graphql.Table)
	for _, schema := range schemas {
		rows, err := db.QueryContext(ctx,
			"SELECT name, type FROM "+quoteIdentSQLite(schema)+".sqlite_master "+
				"WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' ORDER BY name")
		if err != nil {
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		var names, kinds []string
		for rows.Next() {
			var name, kind string
			if err := rows.Scan(&name, &kind); err != nil {
				rows.Close()
				return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
			}
			names, kinds = append(names, name), append(kinds, kind)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		rows.Close()
		for i, name := range names {
			t := &graphql.Table{Schema: schema, Name: name, View: kinds[i] == "view"}
			if err := introspectTableColumns(ctx, db, schema, name, t); err != nil {
				return nil, err
			}
			if err := introspectTableForeignKeys(ctx, db, schema, name, t); err != nil {
				return nil, err
			}
			out[strings.ToLower(t.Qualified())] = t
		}
	}
	return out, nil
}

func introspectTableColumns(ctx context.Context, db *sql.DB, schema, table string, t *graphql.Table) error {
	rows, err := db.QueryContext(ctx,
		`SELECT name, type, "notnull", pk FROM pragma_table_info(?, ?)`,
		table, schema)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	defer rows.Close()
	for rows.Next() {
		var c graphql.Column
		var typ sql.NullString
		if err := rows.Scan(&c.Name, &typ, &c.NotNull, &c.PK); err != nil {
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		c.Type = typ.String
		t.Columns = append(t.Columns, c)
	}
	return rows.Err()
}

func introspectTableForeignKeys(ctx context.Context, db *sql.DB, schema, table string, t *graphql.Table) error {
	rows, err := db.QueryContext(ctx,
		`SELECT "from", "table", "to" FROM pragma_foreign_key_list(?, ?)`,
		table, schema)
	if err != nil {
		return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
	}
	defer rows.Close()
	for rows.Next() {
		var fk graphql.ForeignKey
		var to sql.NullString
		if err := rows.Scan(&fk.Column, &fk.RefTable, &to); err != nil {
			return fmt.Errorf("graphql: introspect %s: %w", t.Qualified(), err)
		}
		fk.RefColumn = to.String
		if fk.RefColumn == "" {
			fk.RefColumn = "rowid"
		}
		t.ForeignKeys = append(t.ForeignKeys, fk)
	}
	return rows.Err()
}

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

func (r *sqliteRuntime) Watch(schema string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	ch <- struct{}{} // signal immediately for the initial subscription
	return ch
}

var _ gqlplugin.Backend = (*sqliteBackend)(nil)
var _ graphql.Runtime = (*sqliteRuntime)(nil)

func quoteIdentSQLite(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func init() {
	caddy.RegisterModule(new(sqliteBackend))
}
