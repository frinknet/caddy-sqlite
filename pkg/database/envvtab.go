package database

import (
	"os"
	"sort"
	"strings"

	"modernc.org/sqlite/vtab"
)

// The env module exposes the process environment as a table:
//
//	CREATE VIRTUAL TABLE env USING env();
//	SELECT value FROM env WHERE name = 'HOME';
//
// It takes no arguments and reads the environment when the table is created, so
// it is a snapshot: a variable set after the connection opened is not visible.
// Rows are sorted by name, which makes a scan deterministic.
//
// The environment is whatever the Caddy process was started with, so treat it as
// configuration, not as a secret store: a handler that selects from env can read
// every variable the process has.
const envModuleName = "env"

type envModule struct{}

func (m envModule) Create(ctx vtab.Context, args []string) (vtab.Table, error) {
	return m.Connect(ctx, args)
}

func (envModule) Connect(ctx vtab.Context, _ []string) (vtab.Table, error) {
	if err := ctx.Declare("CREATE TABLE x(name TEXT, value TEXT)"); err != nil {
		return nil, err
	}
	return &envTable{rows: environRows()}, nil
}

func environRows() [][2]string {
	env := os.Environ()
	rows := make([][2]string, 0, len(env))
	for _, kv := range env {
		name, value, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		rows = append(rows, [2]string{name, value})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
	return rows
}

type envTable struct {
	rows [][2]string
}

func (t *envTable) BestIndex(*vtab.IndexInfo) error { return nil }

func (t *envTable) Open() (vtab.Cursor, error) { return &envCursor{t: t}, nil }

func (t *envTable) Disconnect() error { return nil }
func (t *envTable) Destroy() error    { return nil }

type envCursor struct {
	t   *envTable
	pos int
}

func (c *envCursor) Filter(int, string, []vtab.Value) error {
	c.pos = 0
	return nil
}

func (c *envCursor) Next() error { c.pos++; return nil }

func (c *envCursor) Eof() bool { return c.pos >= len(c.t.rows) }

func (c *envCursor) Column(col int) (vtab.Value, error) {
	switch col {
	case 0:
		return c.t.rows[c.pos][0], nil
	case 1:
		return c.t.rows[c.pos][1], nil
	}
	return nil, nil
}

func (c *envCursor) Rowid() (int64, error) { return int64(c.pos + 1), nil }

func (c *envCursor) Close() error { return nil }
