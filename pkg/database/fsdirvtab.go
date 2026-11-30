package database

import (
	"fmt"
	"os"
	"path/filepath"

	"modernc.org/sqlite/vtab"
)

// The fsdir module lists a directory as a table. The path is fixed when the
// table is created, so a directory that is stable for the life of the database
// is what it is for:
//
//	CREATE VIRTUAL TABLE files USING fsdir('/srv/www');
//	SELECT name, size FROM files WHERE is_dir = 0 ORDER BY name;
//
// Columns are name, path, size, mtime (Unix seconds) and is_dir (1 for a
// directory). Entries are sorted by name, which is what os.ReadDir returns, so
// a scan is deterministic without an ORDER BY. There is no constraint pushdown.
//
// A symlink is reported as the link, not its target: size and mtime come from
// lstat, and is_dir is false for a link to a directory.
const fsdirModuleName = "fsdir"

type fsdirModule struct{}

func (m fsdirModule) Create(ctx vtab.Context, args []string) (vtab.Table, error) {
	return m.Connect(ctx, args)
}

func (fsdirModule) Connect(ctx vtab.Context, args []string) (vtab.Table, error) {
	path, err := modulePathArg(args, fsdirModuleName)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("fsdir: %w", err)
	}
	if err := ctx.Declare(
		"CREATE TABLE x(name TEXT, path TEXT, size INTEGER, mtime INTEGER, is_dir INTEGER)"); err != nil {
		return nil, err
	}
	return &fsdirTable{path: path, entries: entries}, nil
}

type fsdirTable struct {
	path    string
	entries []os.DirEntry
}

func (t *fsdirTable) BestIndex(*vtab.IndexInfo) error { return nil }

func (t *fsdirTable) Open() (vtab.Cursor, error) { return &fsdirCursor{t: t}, nil }

func (t *fsdirTable) Disconnect() error { return nil }
func (t *fsdirTable) Destroy() error    { return nil }

type fsdirCursor struct {
	t    *fsdirTable
	pos  int
	rec  fsdirRow
	done bool
}

type fsdirRow struct {
	name  string
	path  string
	size  int64
	mtime int64
	isDir int64
}

func (c *fsdirCursor) Filter(int, string, []vtab.Value) error {
	c.pos = 0
	c.done = false
	return c.read()
}

func (c *fsdirCursor) Next() error { return c.read() }

func (c *fsdirCursor) read() error {
	if c.pos >= len(c.t.entries) {
		c.done = true
		c.rec = fsdirRow{}
		return nil
	}
	entry := c.t.entries[c.pos]
	c.pos++

	// A directory entry that has been removed since the read still has a name;
	// report it with zeroes rather than failing the whole scan.
	info, err := entry.Info()
	if err != nil {
		c.rec = fsdirRow{name: entry.Name(), path: filepath.Join(c.t.path, entry.Name())}
		return nil
	}
	c.rec = fsdirRow{
		name:  entry.Name(),
		path:  filepath.Join(c.t.path, entry.Name()),
		size:  info.Size(),
		mtime: info.ModTime().Unix(),
	}
	if entry.IsDir() {
		c.rec.isDir = 1
	}
	return nil
}

func (c *fsdirCursor) Eof() bool { return c.done }

func (c *fsdirCursor) Column(col int) (vtab.Value, error) {
	switch col {
	case 0:
		return c.rec.name, nil
	case 1:
		return c.rec.path, nil
	case 2:
		return c.rec.size, nil
	case 3:
		return c.rec.mtime, nil
	case 4:
		return c.rec.isDir, nil
	}
	return nil, nil
}

func (c *fsdirCursor) Rowid() (int64, error) { return int64(c.pos), nil }

func (c *fsdirCursor) Close() error { return nil }
