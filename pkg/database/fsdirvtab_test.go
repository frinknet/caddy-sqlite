package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestFSDirModuleListsDirectory(t *testing.T) {
	registerVTabForTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	db := openFile(t, filepath.Join(t.TempDir(), "fs.db"))
	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE files USING fsdir(%q)`, dir)); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	rows, err := db.Query(`SELECT name, size, is_dir FROM files ORDER BY name`)
	if err != nil {
		t.Fatalf("query fsdir: %v", err)
	}
	defer rows.Close()

	type row struct {
		name  string
		size  int64
		isDir int64
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.name, &r.size, &r.isDir); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}
	want := []row{{"a.txt", 5, 0}, {"sub", 0, 1}}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rows = %+v, want %+v", got, want)
		}
	}
}

func TestFSDirModuleReportsMissingDirectory(t *testing.T) {
	registerVTabForTest(t)
	db := openFile(t, filepath.Join(t.TempDir(), "fs2.db"))

	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE files USING fsdir(%q)`,
		filepath.Join(t.TempDir(), "absent"))); err == nil {
		t.Fatal("expected an error for a missing directory")
	}
}

func TestFSDirModuleThroughCluster(t *testing.T) {
	registerVTabForTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	appPath := filepath.Join(t.TempDir(), "app.db")

	app := openFile(t, appPath)
	if _, err := app.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE files USING fsdir(%q)`, dir)); err != nil {
		t.Fatalf("create app vtab: %v", err)
	}
	app.Close()

	c, err := OpenCluster(context.Background(),
		[]Attach{{Schema: "app", Path: appPath}}, nil,
		Profile{CacheTTL: 5e9, CacheMax: 32}, nil)
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	defer c.Close()

	rows, err := c.QueryCached(context.Background(),
		`SELECT name, is_dir FROM app.files WHERE is_dir = 0`, nil)
	if err != nil {
		t.Fatalf("cluster query: %v", err)
	}
	if len(rows) != 1 || rows[0]["name"] != "a.txt" {
		t.Fatalf("cluster rows = %+v", rows)
	}
}

func TestEnvModuleReadsEnvironment(t *testing.T) {
	registerVTabForTest(t)
	t.Setenv("CADDYSQLITE_TEST_ENV", "present")

	db := openFile(t, filepath.Join(t.TempDir(), "env.db"))
	if _, err := db.Exec(`CREATE VIRTUAL TABLE env USING env()`); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	var value string
	if err := db.QueryRow(`SELECT value FROM env WHERE name = 'CADDYSQLITE_TEST_ENV'`).
		Scan(&value); err != nil {
		t.Fatalf("query env: %v", err)
	}
	if value != "present" {
		t.Fatalf("env value = %q, want present", value)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM env`).Scan(&n); err != nil {
		t.Fatalf("count env: %v", err)
	}
	if n == 0 {
		t.Fatal("env table is empty")
	}
}

func TestEnvModuleIsSortedByName(t *testing.T) {
	registerVTabForTest(t)
	db := openFile(t, filepath.Join(t.TempDir(), "env2.db"))
	if _, err := db.Exec(`CREATE VIRTUAL TABLE env USING env()`); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	rows, err := db.Query(`SELECT name FROM env`)
	if err != nil {
		t.Fatalf("query env: %v", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, name)
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Fatalf("env names are not sorted: %q before %q", names[i-1], names[i])
		}
	}
}
