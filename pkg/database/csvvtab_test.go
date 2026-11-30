package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var registerVTabOnce sync.Once

// registerVTabForTest is the same call the root package makes at init. It is
// idempotent per process, and the test binary does not link the root package.
func registerVTabForTest(t *testing.T) {
	t.Helper()
	var err error
	registerVTabOnce.Do(func() { err = RegisterVTabModules() })
	if err != nil {
		t.Fatalf("register vtab modules: %v", err)
	}
}

func writeCSV(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "report.csv")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	return path
}

func TestCSVModuleReadsHeaderAndRows(t *testing.T) {
	registerVTabForTest(t)
	path := writeCSV(t, "id,status,note\n1,500,\"boom, loudly\"\n2,200,ok\n")

	db := openFile(t, filepath.Join(t.TempDir(), "csv.db"))
	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE report USING csv(%q)`, path)); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	rows, err := db.Query(`SELECT id, status, note FROM report ORDER BY id`)
	if err != nil {
		t.Fatalf("query csv: %v", err)
	}
	defer rows.Close()

	var got []string
	for rows.Next() {
		var id, status, note string
		if err := rows.Scan(&id, &status, &note); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, id+"/"+status+"/"+note)
	}
	want := []string{`1/500/boom, loudly`, `2/200/ok`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestCSVModuleFiltersInSQLite(t *testing.T) {
	registerVTabForTest(t)
	path := writeCSV(t, "id,status\n1,500\n2,200\n3,500\n")

	db := openFile(t, filepath.Join(t.TempDir(), "csv2.db"))
	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE report USING csv(%q)`, path)); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM report WHERE status = '500'`).Scan(&n); err != nil {
		t.Fatalf("filtered query: %v", err)
	}
	if n != 2 {
		t.Fatalf("filtered count = %d, want 2", n)
	}
}

func TestCSVModuleNamesEmptyHeaderFields(t *testing.T) {
	registerVTabForTest(t)
	path := writeCSV(t, "id,,note\n1,a,b\n")

	db := openFile(t, filepath.Join(t.TempDir(), "csv3.db"))
	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE report USING csv(%q)`, path)); err != nil {
		t.Fatalf("create virtual table: %v", err)
	}

	var col2 string
	if err := db.QueryRow(`SELECT col_2 FROM report`).Scan(&col2); err != nil {
		t.Fatalf("query col_2: %v", err)
	}
	if col2 != "a" {
		t.Fatalf("col_2 = %q, want a", col2)
	}
}

func TestCSVModuleReportsMissingFile(t *testing.T) {
	registerVTabForTest(t)
	db := openFile(t, filepath.Join(t.TempDir(), "csv4.db"))

	if _, err := db.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE report USING csv(%q)`,
		filepath.Join(t.TempDir(), "absent.csv"))); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

// The handler's path: a schema-qualified cluster read, twice, so the cache is
// exercised on a virtual table as well.
func TestCSVModuleThroughCluster(t *testing.T) {
	registerVTabForTest(t)
	path := writeCSV(t, "id,status\n1,500\n")
	appPath := filepath.Join(t.TempDir(), "app.db")

	app := openFile(t, appPath)
	if _, err := app.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE report USING csv(%q)`, path)); err != nil {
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

	for i := 0; i < 2; i++ {
		rows, err := c.QueryCached(context.Background(), `SELECT id FROM app.report`, nil)
		if err != nil {
			t.Fatalf("cluster query (pass %d): %v", i, err)
		}
		if len(rows) != 1 || rows[0]["id"] != "1" {
			t.Fatalf("cluster rows (pass %d) = %+v", i, rows)
		}
	}
}
