package database

import (
	"context"
	"path/filepath"
	"testing"
)

// The tests in this file cover what the driver already provides: the JSON1
// functions, FTS5, the math and soundex builtins, dbstat, rtree, geopoly and
// sqlite-vec. None of them is configured by caddy-sqlite; they are asserted
// here so a driver bump that drops one fails the suite instead of surfacing as
// a runtime "no such module".

func TestFTS5VirtualTable(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "fts.db"))

	if _, err := db.Exec(`CREATE VIRTUAL TABLE docs USING fts5(title, body)`); err != nil {
		t.Fatalf("create fts5: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO docs (title, body) VALUES ('buy milk', 'shopping'), ('walk dog', 'outside')`); err != nil {
		t.Fatalf("seed fts5: %v", err)
	}

	var title string
	if err := db.QueryRow(`SELECT title FROM docs WHERE docs MATCH 'milk' ORDER BY rank`).
		Scan(&title); err != nil {
		t.Fatalf("fts5 match: %v", err)
	}
	if title != "buy milk" {
		t.Errorf("fts5 match = %q, want buy milk", title)
	}
}

func TestMathAndSoundexBuiltins(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "math.db"))

	var p float64
	if err := db.QueryRow(`SELECT pow(2, 10)`).Scan(&p); err != nil {
		t.Fatalf("pow: %v", err)
	}
	if p != 1024 {
		t.Errorf("pow(2, 10) = %v, want 1024", p)
	}

	var sx string
	if err := db.QueryRow(`SELECT soundex('Robert')`).Scan(&sx); err != nil {
		t.Fatalf("soundex: %v", err)
	}
	if sx != "R163" {
		t.Errorf("soundex('Robert') = %q, want R163", sx)
	}
}

func TestDBStatVirtualTable(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "stat.db"))

	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t (v) VALUES ('x')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var pages int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dbstat`).Scan(&pages); err != nil {
		t.Fatalf("dbstat: %v", err)
	}
	if pages == 0 {
		t.Error("dbstat reported no pages")
	}
}

func TestJSONFunctions(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "json.db"))

	cases := []struct {
		name string
		sql  string
		want any
	}{
		{"json_extract nested", `SELECT json_extract('{"a":{"b":2}}', '$.a.b')`, int64(2)},
		{"json_extract array", `SELECT json_extract('[10,20,30]', '$[1]')`, int64(20)},
		{"arrow operator is text", `SELECT '{"a":1}' -> '$.a'`, "1"},
		{"double arrow is text", `SELECT '{"a":"x"}' ->> '$.a'`, "x"},
		{"json_valid", `SELECT json_valid('{"a":1}')`, int64(1)},
		{"json_valid rejects", `SELECT json_valid('{a:1}')`, int64(0)},
		{"json_type", `SELECT json_type('{"a":[1]}', '$.a')`, "array"},
		{"json_array_length", `SELECT json_array_length('[1,2,3]')`, int64(3)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got any
			if err := db.QueryRow(c.sql).Scan(&got); err != nil {
				t.Fatalf("%s: %v", c.sql, err)
			}
			if got != c.want {
				t.Errorf("%s = %#v, want %#v", c.sql, got, c.want)
			}
		})
	}
}

func TestJSONGroupAndSetOps(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "json2.db"))

	var grouped string
	if err := db.QueryRow(
		`SELECT json_group_array(json_object('id', id)) FROM (SELECT 1 AS id UNION ALL SELECT 2)`).
		Scan(&grouped); err != nil {
		t.Fatalf("json_group_array: %v", err)
	}
	if grouped != `[{"id":1},{"id":2}]` {
		t.Errorf("json_group_array = %s", grouped)
	}

	var patched string
	if err := db.QueryRow(`SELECT json_patch('{"a":1,"b":2}', '{"b":3}')`).Scan(&patched); err != nil {
		t.Fatalf("json_patch: %v", err)
	}
	if patched != `{"a":1,"b":3}` {
		t.Errorf("json_patch = %s", patched)
	}
}

func TestRtreeRangeQuery(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "rtree.db"))

	if _, err := db.Exec(`CREATE VIRTUAL TABLE box USING rtree(id, minX, maxX, minY, maxY)`); err != nil {
		t.Fatalf("create rtree: %v", err)
	}
	for i, row := range []struct {
		id                     int64
		minX, maxX, minY, maxY float64
	}{
		{1, 0, 10, 0, 10},
		{2, 20, 30, 20, 30},
		{3, 100, 110, 100, 110},
	} {
		if _, err := db.Exec(`INSERT INTO box VALUES (?, ?, ?, ?, ?)`,
			row.id, row.minX, row.maxX, row.minY, row.maxY); err != nil {
			t.Fatalf("insert rtree row %d: %v", i, err)
		}
	}

	rows, err := db.Query(`SELECT id FROM box WHERE minX >= 20 AND maxX <= 30 ORDER BY id`)
	if err != nil {
		t.Fatalf("rtree range: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("rtree range ids = %v, want [2]", ids)
	}
}

func TestGeopolyWithin(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "geopoly.db"))

	if _, err := db.Exec(`CREATE VIRTUAL TABLE geo USING geopoly()`); err != nil {
		t.Fatalf("create geopoly: %v", err)
	}
	const inside = `[[0,0],[10,0],[10,10],[0,10],[0,0]]`
	const outside = `[[20,20],[30,20],[30,30],[20,20]]`
	if _, err := db.Exec(`INSERT INTO geo(_shape) VALUES (?), (?)`, inside, outside); err != nil {
		t.Fatalf("insert geopoly: %v", err)
	}

	var area float64
	if err := db.QueryRow(`SELECT geopoly_area(_shape) FROM geo LIMIT 1`).Scan(&area); err != nil {
		t.Fatalf("geopoly_area: %v", err)
	}
	if area != 100 {
		t.Errorf("geopoly_area = %v, want 100", area)
	}

	// The stored shape is the second argument here. In this build
	// geopoly_within(literal, _shape) is the direction that answers true;
	// geopoly_within(_shape, literal) answers false for the same pair, the
	// reverse of the SQLite documentation. Asserted so a driver bump that
	// changes it is visible.
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM geo WHERE geopoly_within('[[1,1],[2,1],[2,2],[1,2],[1,1]]', _shape)`).
		Scan(&n); err != nil {
		t.Fatalf("geopoly_within: %v", err)
	}
	if n != 1 {
		t.Errorf("geopoly_within matched %d rows, want 1", n)
	}
}

func TestVec0VirtualTable(t *testing.T) {
	db := openFile(t, filepath.Join(t.TempDir(), "vec.db"))

	if _, err := db.Exec(`CREATE VIRTUAL TABLE v USING vec0(embedding float[3])`); err != nil {
		t.Fatalf("create vec0: %v", err)
	}
	for i, vec := range []string{`[1,0,0]`, `[0,1,0]`, `[0,0,1]`} {
		if _, err := db.Exec(`INSERT INTO v(rowid, embedding) VALUES (?, ?)`, i+1, vec); err != nil {
			t.Fatalf("insert vec %d: %v", i, err)
		}
	}

	rows, err := db.Query(
		`SELECT rowid, distance FROM v WHERE embedding MATCH '[1,0,0]' AND k = 3 ORDER BY distance`)
	if err != nil {
		t.Fatalf("vec0 knn: %v", err)
	}
	defer rows.Close()
	var best int64
	var bestDistance float64
	n := 0
	for rows.Next() {
		var id int64
		var d float64
		if err := rows.Scan(&id, &d); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if n == 0 {
			best, bestDistance = id, d
		}
		n++
	}
	if n != 3 {
		t.Fatalf("vec0 returned %d rows, want 3", n)
	}
	if best != 1 || bestDistance > 1e-6 {
		t.Errorf("nearest rowid = %d at distance %v, want 1 at 0", best, bestDistance)
	}

	var length int
	if err := db.QueryRow(`SELECT vec_length(embedding) FROM v WHERE rowid = 1`).Scan(&length); err != nil {
		t.Fatalf("vec_length: %v", err)
	}
	if length != 3 {
		t.Errorf("vec_length = %d, want 3", length)
	}
}

// A virtual table lives inside the attached file, so it is addressed by its
// schema like any other table and read through the same cache as a normal
// query. This is the path a handler takes.
func TestClusterReadsVirtualTablesThroughSchema(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")

	app := openFile(t, appPath)
	if _, err := app.Exec(`CREATE VIRTUAL TABLE box USING rtree(id, minX, maxX)`); err != nil {
		t.Fatalf("create rtree: %v", err)
	}
	if _, err := app.Exec(`INSERT INTO box VALUES (1, 0, 5), (2, 50, 55)`); err != nil {
		t.Fatalf("seed rtree: %v", err)
	}
	if _, err := app.Exec(`CREATE VIRTUAL TABLE v USING vec0(embedding float[2])`); err != nil {
		t.Fatalf("create vec0: %v", err)
	}
	if _, err := app.Exec(`INSERT INTO v(rowid, embedding) VALUES (1, '[1,0]')`); err != nil {
		t.Fatalf("seed vec0: %v", err)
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
		rows, err := c.QueryCached(context.Background(),
			`SELECT id FROM app.box WHERE minX >= 50`, nil)
		if err != nil {
			t.Fatalf("rtree through cluster (pass %d): %v", i, err)
		}
		if len(rows) != 1 || rows[0]["id"] != int64(2) {
			t.Fatalf("rtree rows (pass %d) = %+v", i, rows)
		}
	}

	rows, err := c.QueryCached(context.Background(),
		`SELECT rowid FROM app.v WHERE embedding MATCH '[1,0]' AND k = 1`, nil)
	if err != nil {
		t.Fatalf("vec0 through cluster: %v", err)
	}
	if len(rows) != 1 || rows[0]["rowid"] != int64(1) {
		t.Fatalf("vec0 rows = %+v", rows)
	}
}

// JSON1 is what the `json` output format and any JSON column in a user's schema
// rely on; assert it is reachable through a cluster too, since that is the only
// path the handler uses.
func TestClusterJSONThroughSchema(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.db")

	app := openFile(t, appPath)
	if _, err := app.Exec(`CREATE TABLE docs (id INTEGER PRIMARY KEY, body TEXT)`); err != nil {
		t.Fatalf("create docs: %v", err)
	}
	if _, err := app.Exec(
		`INSERT INTO docs (body) VALUES ('{"user":{"name":"ada","tags":["x","y"]}}')`); err != nil {
		t.Fatalf("seed docs: %v", err)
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
		`SELECT json_extract(body, '$.user.name') AS name, body ->> '$.user.tags[1]' AS tag FROM app.docs`, nil)
	if err != nil {
		t.Fatalf("json through cluster: %v", err)
	}
	if len(rows) != 1 || rows[0]["name"] != "ada" || rows[0]["tag"] != "y" {
		t.Fatalf("json rows = %+v", rows)
	}
}
