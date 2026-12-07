package database

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2"
)

type fakeFS struct {
	root string
}

func (f fakeFS) Open(name string) (fs.File, error) {
	return os.Open(filepath.Join(f.root, name))
}
func (f fakeFS) Stat(name string) (fs.FileInfo, error) {
	return os.Stat(filepath.Join(f.root, name))
}
func (f fakeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return os.ReadDir(filepath.Join(f.root, name))
}

type fakeFileSystems struct {
	m map[string]fs.FS
}

func (f fakeFileSystems) Register(k string, v fs.FS)   {}
func (f fakeFileSystems) Unregister(k string)          {}
func (f fakeFileSystems) Get(k string) (fs.FS, bool) { v, ok := f.m[k]; return v, ok }
func (f fakeFileSystems) Default() fs.FS               { return f.m["default"] }

var _ caddy.FileSystems = fakeFileSystems{}

func TestResolvePathUnprefixed(t *testing.T) {
	SetFileSystems(nil)
	dir := t.TempDir()
	fsys, name, err := ResolvePath(dir)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	if name != dir {
		t.Fatalf("name = %q, want %q", name, dir)
	}
	if _, err := fs.Stat(fsys, name); err != nil {
		t.Fatalf("stat: %v", err)
	}
}

func TestResolvePathPrefixed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys := fakeFS{root: dir}
	SetFileSystems(fakeFileSystems{m: map[string]fs.FS{"app": fsys, "default": fsys}})

	resolved, name, err := ResolvePath("app:hello.txt")
	if err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if name != "hello.txt" {
		t.Fatalf("name = %q, want hello.txt", name)
	}
	if _, err := fs.Stat(resolved, name); err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Unknown prefix falls back to default without error.
	resolved2, name2, err := ResolvePath("nope:hello.txt")
	if err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if !strings.HasSuffix(name2, "nope:hello.txt") {
		t.Fatalf("name = %q, want to keep the unknown prefix as path", name2)
	}
	if _, err := fs.Stat(resolved2, name2); os.IsNotExist(err) {
		// expected: default fs has no such file
	} else if err != nil {
		t.Fatalf("stat: %v", err)
	}

	SetFileSystems(nil)
}

func TestFSDirWithPrefixedPath(t *testing.T) {
	registerVTabForTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	fsys := fakeFS{root: dir}
	SetFileSystems(fakeFileSystems{m: map[string]fs.FS{"app": fsys, "default": fsys}})
	defer SetFileSystems(nil)

	db := openFile(t, filepath.Join(t.TempDir(), "fs.db"))
	if _, err := db.Exec(`CREATE VIRTUAL TABLE files USING fsdir('app:')`); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	var names []string
	rows, err := db.Query(`SELECT name FROM files ORDER BY name`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, name)
	}
	if len(names) != 1 || names[0] != "a.txt" {
		t.Fatalf("names = %+v, want [a.txt]", names)
	}
}
