package plugin

import (
	"context"
	"fmt"
	"html/template"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"

	"github.com/frinknet/caddy-sqlite/pkg/database"
)

// SQLiteTemplateFuncs runs SQL from templates. A template function receives no
// route context, so the cluster is an explicit argument rather than inferred.
type SQLiteTemplateFuncs struct {
	engine *Engine
}

func (SQLiteTemplateFuncs) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.templates.functions.sqlite",
		New: func() caddy.Module { return new(SQLiteTemplateFuncs) },
	}
}

func (m *SQLiteTemplateFuncs) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	if d.NextArg() {
		return d.ArgErr()
	}
	if d.NextBlock(d.Nesting()) {
		return d.Err("sqlite template function takes no options")
	}
	return nil
}

func (m *SQLiteTemplateFuncs) Provision(ctx caddy.Context) error {
	appIface, err := ctx.App("sqlite")
	if err != nil {
		return err
	}
	engine, ok := appIface.(*Engine)
	if !ok {
		return fmt.Errorf("sqlite: unexpected app type %T", appIface)
	}
	m.engine = engine
	return nil
}

func (m *SQLiteTemplateFuncs) CustomTemplateFunctions() template.FuncMap {
	return template.FuncMap{
		"sqlite": m.query,
	}
}

// query runs one statement in a named cluster and returns the resulting rows.
// The first argument is the cluster name, the second the SQL, and anything
// after that is a bind value, positionally:
//
//	{{ range sqlite "main" "SELECT label FROM app.notes WHERE id > ?" 10 }}
//
// The cluster has to be named because one config can hold several, and a
// template function receives no route context to infer one from. Reads share
// the cache with handlers; writes route to the schema's batcher and bump the
// generation counter. Non-RETURNING writes return an empty slice so templates
// always have something iterable.
func (m *SQLiteTemplateFuncs) query(name string, sqlText string, args ...any) (any, error) {
	site, err := m.engine.Cluster(name)
	if err != nil {
		return nil, err
	}
	cluster := site.Cluster()
	plan, err := database.Classify(sqlText)
	if err != nil {
		return nil, err
	}

	if plan.IsWrite {
		schema, err := database.WriteTarget(sqlText)
		if err != nil {
			return nil, err
		}
		if schema == "" {
			return nil, fmt.Errorf("sqlite: writes must name a schema (use `temp.` for the in-memory scratch)")
		}
		canonical, ok := site.CanonicalSchema(schema)
		if !ok {
			return nil, fmt.Errorf("sqlite: unknown database %q", schema)
		}
		res, err := cluster.WriteStmt(context.Background(), canonical, sqlText, args, plan.ReturnsRows)
		if err != nil {
			return nil, err
		}
		if res.HasRows {
			return res.Rows, nil
		}
		return []map[string]any{}, nil
	}

	return cluster.QueryCached(context.Background(), sqlText, args)
}

var (
	_ caddy.Module      = (*SQLiteTemplateFuncs)(nil)
	_ caddy.Provisioner = (*SQLiteTemplateFuncs)(nil)
)
