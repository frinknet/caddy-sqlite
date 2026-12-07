package database

import (
	"encoding/csv"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"modernc.org/sqlite/vtab"
)

// The csv module exposes a CSV file as a table, the one SQLite extension users
// ask for most and the one a pure-Go driver cannot load.
//
// It is a declared table, not an eponymous one: the driver's vtab bridge always
// installs xCreate, so SQLite never treats a module as an eponymous
// table-valued function and `FROM csv(...)` is not available. The file is fixed
// when the table is created and the declaration is stored in the database:
//
//	CREATE VIRTUAL TABLE report USING csv('/srv/www/report.csv');
//	SELECT * FROM report WHERE status = '500';
//
// A path that has to change per request is therefore not this module's job; put
// the file at a stable path, or read it with http_get.
//
// Every column is TEXT and the header row names them; an empty header field
// becomes col_N. There is no constraint pushdown: a WHERE clause is evaluated
// by SQLite over the scan. That is the right trade for a file that is read once
// per query and is not indexed.
//
// The path is whatever the SQL says, so a bound placeholder is a file read with
// the privileges of the Caddy process. Treat a user-controlled path as
// untrusted input, the same way http_get treats a URL.
const csvModuleName = "csv"

// RegisterVTabModules installs the virtual table modules this package provides.
// Like the UDFs it must run before any database is opened: a module registered
// later reaches only connections opened afterwards.
func RegisterVTabModules() error {
	for name, m := range map[string]vtab.Module{
		csvModuleName:   csvModule{},
		fsdirModuleName: fsdirModule{},
		envModuleName:   envModule{},
	} {
		if err := vtab.RegisterModule(nil, name, m); err != nil {
			return fmt.Errorf("register %s: %w", name, err)
		}
	}
	return nil
}

type csvModule struct{}

// Create is Connect: the module carries no state beyond the path, so a created
// table and a connected one are the same thing.
func (m csvModule) Create(ctx vtab.Context, args []string) (vtab.Table, error) {
	return m.Connect(ctx, args)
}

func (csvModule) Connect(ctx vtab.Context, args []string) (vtab.Table, error) {
	path, err := modulePathArg(args, csvModuleName)
	if err != nil {
		return nil, err
	}
	header, err := csvHeader(path)
	if err != nil {
		return nil, err
	}
	if err := ctx.Declare(csvDeclare(header)); err != nil {
		return nil, err
	}
	return &csvTable{path: path}, nil
}

// modulePathArg reads a single path out of the module arguments. argv is the
// module name, the database name, the table name, then the arguments the SQL
// passed.
//
// A module argument arrives as SQLite wrote it, quotes included, so a path given
// as csv('/srv/report.csv') or csv("/srv/report.csv") has to be unquoted here.
func modulePathArg(args []string, module string) (string, error) {
	if len(args) < 4 {
		return "", fmt.Errorf("%s: expected a file path, use %s('path')", module, module)
	}
	path := unquoteSQL(args[3])
	if path == "" {
		return "", fmt.Errorf("%s: file path is empty", module)
	}
	return path, nil
}

// unquoteSQL removes one layer of SQL quoting and undoes the doubled quote that
// escapes a quote inside a quoted literal.
func unquoteSQL(s string) string {
	if len(s) < 2 {
		return s
	}
	q := s[0]
	if (q != '"' && q != '\'') || s[len(s)-1] != q {
		return s
	}
	body := s[1 : len(s)-1]
	return strings.ReplaceAll(body, string([]byte{q, q}), string([]byte{q}))
}

func csvHeader(path string) ([]string, error) {
	fsys, fsPath, err := ResolvePath(path)
	if err != nil {
		return nil, err
	}
	f, err := fsys.Open(fsPath)
	if err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	defer f.Close()

	header, err := csv.NewReader(f).Read()
	if err != nil {
		return nil, fmt.Errorf("csv: read header of %s: %w", path, err)
	}
	return header, nil
}

// csvDeclare builds the CREATE TABLE the module declares. Names are quoted
// because a header is free text; an empty one becomes col_N so the column is
// still addressable.
func csvDeclare(header []string) string {
	cols := make([]string, len(header))
	for i, name := range header {
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		cols[i] = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	if len(cols) == 0 {
		cols = []string{`"col_1"`}
	}
	return "CREATE TABLE x(" + strings.Join(cols, ", ") + ")"
}

type csvTable struct {
	path string
}

func (t *csvTable) BestIndex(*vtab.IndexInfo) error { return nil }

func (t *csvTable) Open() (vtab.Cursor, error) {
	fsys, fsPath, err := ResolvePath(t.path)
	if err != nil {
		return nil, err
	}
	f, err := fsys.Open(fsPath)
	if err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	// A header was read at connect time to name the columns; skip it here.
	if _, err := r.Read(); err != nil {
		f.Close()
		return nil, fmt.Errorf("csv: read header of %s: %w", t.path, err)
	}
	return &csvCursor{r: r, f: f}, nil
}

func (t *csvTable) Disconnect() error { return nil }
func (t *csvTable) Destroy() error    { return nil }

type csvCursor struct {
	r    *csv.Reader
	f    fs.File
	rows []string
	pos  int
}

// Filter positions the cursor on the first row: SQLite reads xEof before it
// calls xNext, so the first record has to be read here.
func (c *csvCursor) Filter(int, string, []vtab.Value) error {
	c.pos = 0
	return c.read()
}

func (c *csvCursor) Next() error { return c.read() }

func (c *csvCursor) read() error {
	rec, err := c.r.Read()
	if err == io.EOF {
		c.rows = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("csv: %w", err)
	}
	c.rows = rec
	c.pos++
	return nil
}

func (c *csvCursor) Eof() bool { return c.rows == nil }

func (c *csvCursor) Column(col int) (vtab.Value, error) {
	if col < 0 || col >= len(c.rows) {
		return nil, nil
	}
	return c.rows[col], nil
}

func (c *csvCursor) Rowid() (int64, error) { return int64(c.pos), nil }

func (c *csvCursor) Close() error {
	if c.f != nil {
		return c.f.Close()
	}
	return nil
}
