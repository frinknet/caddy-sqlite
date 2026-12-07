package database

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/caddyserver/caddy/v2"
	"modernc.org/sqlite/vtab"
)

// fileSystems is the Caddy filesystem registry, set once during Engine
// provisioning. Virtual table modules resolve <fsname>:path through it.
var fileSystems caddy.FileSystems

// SetFileSystems registers the Caddy filesystem registry so virtual table
// modules can resolve <fsname>:path references. Called once during provision.
func SetFileSystems(fsys caddy.FileSystems) {
	fileSystems = fsys
}

// ResolvePath splits an optional <fsname>: prefix from a path and returns the
// corresponding fs.FS. Unprefixed paths use the default filesystem (the OS fs).
func ResolvePath(path string) (fs.FS, string, error) {
	var fsys fs.FS
	name := path
	if i := strings.Index(path, ":"); i >= 0 {
		fsname := path[:i]
		if fileSystems != nil {
			if f, ok := fileSystems.Get(fsname); ok {
				fsys = f
				name = path[i+1:]
			}
		}
	}
	if fsys == nil {
		if fileSystems != nil {
			fsys = fileSystems.Default()
		} else {
			fsys = osFS{}
		}
	}
	return fsys, name, nil
}

// osFS is a read-only fs.FS backed by the local OS filesystem, used as the
// fallback when the Caddy filesystem registry is not yet registered (tests).
type osFS struct{}

func (osFS) Open(name string) (fs.File, error)          { return os.Open(name) }
func (osFS) Stat(name string) (fs.FileInfo, error)      { return os.Stat(name) }
func (osFS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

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
	fsys, fsPath, err := ResolvePath(path)
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(fsys, fsPath)
	if err != nil {
		return nil, fmt.Errorf("fsdir: %w", err)
	}
	if err := ctx.Declare(
		"CREATE TABLE x(name TEXT, path TEXT, size INTEGER, mtime INTEGER, is_dir INTEGER)"); err != nil {
		return nil, err
	}
	return &fsdirTable{path: fsPath, entries: entries, fsys: fsys}, nil
}

type fsdirTable struct {
	path    string
	entries []fs.DirEntry
	fsys    fs.FS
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
