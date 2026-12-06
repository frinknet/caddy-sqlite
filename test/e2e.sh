#!/bin/sh
# e2e test runner — runs Caddy in Docker, exercises every endpoint, checks results.
set -eu

TMP=$(mktemp -d /tmp/caddy-e2e-XXXXXX)
PORT=9099
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${E2E_IMAGE:-${SLUG}:test}"
CONTAINER_NAME="caddysqlite-e2e-runner"
DEFAULT_NAME="caddysqlite-e2e-default"
DEFAULT_PORT=9098
PASS=0
FAIL=0

cleanup() {
	docker rm -f "$CONTAINER_NAME" "$DEFAULT_NAME" 2>/dev/null || true
	rm -rf "$TMP"
}
trap cleanup EXIT

# ── Migrations for each declared database ──────────────
mkdir -p "$TMP/migrations" "$TMP/extra-migrations" "$TMP/ro-migrations" "$TMP/bk-migrations" "$TMP/site-migrations" "$TMP/scratch-migrations"

cat > "$TMP/migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS items (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    label  TEXT,
    tag_id INTEGER
);
-- Virtual tables are created here rather than by a route: the module prepares
-- every handler's SQL at provision time, so a route that reads a virtual table
-- needs it to exist before the first request.
CREATE VIRTUAL TABLE IF NOT EXISTS box USING rtree(id, minX, maxX);
CREATE VIRTUAL TABLE IF NOT EXISTS vec_items USING vec0(embedding float[3]);
CREATE VIRTUAL TABLE IF NOT EXISTS report USING csv('/data/ext.csv');
CREATE VIRTUAL TABLE IF NOT EXISTS files USING fsdir('/data');
CREATE VIRTUAL TABLE IF NOT EXISTS env USING env();
-- FTS5 is a driver build option, but its table still has to exist before the
-- first request: every handler's SQL is prepared at provision time.
CREATE VIRTUAL TABLE IF NOT EXISTS docs USING fts5(title, body);
SQL

cat > "$TMP/extra-migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS tags (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
SQL

# This database is declared readonly: the engine migrates it once on open and
# then serves it mode=ro, so the seed row proves the migration ran.
cat > "$TMP/ro-migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS snapshots (id INTEGER PRIMARY KEY, label TEXT);
INSERT INTO snapshots (label) VALUES ('seed');
SQL

cat > "$TMP/bk-migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS bk_items (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT);
SQL

cat > "$TMP/scratch-migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS hits (id INTEGER PRIMARY KEY AUTOINCREMENT, path TEXT);
-- An unqualified CREATE VIRTUAL TABLE: the migration points the target at the
-- scratch schema and leaves the module argument alone.
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(body);
SQL

# A site-level database with a long TTL, so it outlives a shorter-TTL
# neighbour's writes within one test run.
cat > "$TMP/site-migrations/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS site_items (id INTEGER PRIMARY KEY, label TEXT);
INSERT INTO site_items (id, label) VALUES (1, 'site-first');
SQL

# ── CSV file read through the csv virtual table ────────
cat > "$TMP/ext.csv" << 'CSV'
id,status,note
1,500,"boom, loudly"
2,200,ok
CSV

# ── Template file for the {{ sqlite }} function ────────
mkdir -p "$TMP/tpl"
cat > "$TMP/tpl/index.html" << 'TPL'
{{ range sqlite "default" "SELECT id, label FROM e2e.items WHERE label = 'first'" }}{{ .label }}{{ end }}
TPL

# ── Reusable REST snippet under test ───────────────────
mkdir -p "$TMP/snippets"
cp www/rest.caddyfile "$TMP/snippets/rest.caddyfile"
# The snippet's handlers name `database main`; this site's schemas live in the
# global block, which is the `default` database.
sed -i 's/database main/database default/' "$TMP/snippets/rest.caddyfile"

# Pre-create the backup dir so it stays host-owned: the container writes
# root-owned files into it, and only a writable directory lets the user
# delete them again at cleanup.
mkdir -p "$TMP/backups"

# ── Create test Caddyfile ──────────────────────────────
cat > "$TMP/Caddyfile" << 'CADDY'
{
	admin off
	debug

	# The app exists as soon as any site declares a database, but a global
	# assertion keeps the app provisioned even for the plain-HTTP sites below.
	sqlite {
	}

	sqlite {
		batch_size    8
		batch_timeout 2ms
		cache_ttl     5s
		cache_max     100
		timeout       30s

		database default {
			attach e2e /data/test.db {
				migrate  /data/migrations
				optimize 1h
			}

			attach extra /data/extra.db {
				migrate /data/extra-migrations
			}

			attach ro /data/ro.db {
				migrate  /data/ro-migrations
				readonly
			}

			attach bk /data/bk.db {
				migrate /data/bk-migrations
				backup {
					schedule @every 1s
					dir      /data/backups
					retain   2
				}
			}

			temp {
				migrate /data/scratch-migrations
			}
		}
	}
}

# Snippets are defined at the top level, outside any site block.
import /data/snippets/rest.caddyfile

:80 {
	# The REST snippet needs the method matchers declared once per site.
	@get    method GET
	@post   method POST
	@put    method PUT
	@patch  method PATCH
	@delete method DELETE

	import rest tags extra.tags name

	# DDL through a handler: writes must name their schema, and output none
	# answers with a bare status.
	route /setup {
		sqlite {
			database default
			query  "CREATE TABLE IF NOT EXISTS e2e.items (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT, tag_id INTEGER)"
			output none
			status 204
		}
	}

	# Positional binds
	route /insert {
		sqlite {
			database default
			query  "INSERT INTO e2e.items (label) VALUES (json_extract(?, '$.label'))"
			bind   1 {http.request.body}
			output json
		}
	}

	# Named binds
	# SQLite schema names are case-insensitive; the module resolves them to the
	# declared spelling.
	route /case-insert {
		sqlite {
			database default
			query  "INSERT INTO E2E.items (label) VALUES (json_extract(?, '$.label'))"
			bind   1 {http.request.body}
			output json
		}
	}

	route /named-insert {
		sqlite {
			database default
			query  "INSERT INTO e2e.items (label, tag_id) VALUES (json_extract(:body, '$.label'), :tag) RETURNING id, label"
			bind   body {http.request.body}
			bind   tag  {http.request.uri.query.tag}
			output json
			status 201
		}
	}

	# Cached read
	route /items {
		sqlite {
			database default
			query  "SELECT id, label FROM e2e.items ORDER BY id"
			output json
		}
	}

	# Cross-schema join: items live in e2e, tags in extra
	route /joined {
		sqlite {
			database default
			query  "SELECT i.id, i.label, t.name AS tag
			        FROM e2e.items i LEFT JOIN extra.tags t ON t.id = i.tag_id
			        ORDER BY i.id"
			output json
		}
	}

	route /count {
		sqlite {
			database default
			query  "SELECT COUNT(*) AS cnt FROM e2e.items"
			output json
		}
	}

	# Read-only schema, migrated on open then frozen
	route /ro {
		sqlite {
			database default
			query  "SELECT id, label FROM ro.snapshots ORDER BY id"
			output json
		}
	}

	# The database's shared scratch: `temp` is attached for this database because
	# the global block declares `temp { migrate ... }`, so the table exists.
	route /scratch-hit {
		sqlite {
			database default
			query  "INSERT INTO temp.hits (path) VALUES (?) RETURNING id"
			bind   1 {http.request.uri.path}
			output json
		}
	}

	route /scratch-count {
		sqlite {
			database default
			query  "SELECT COUNT(*) AS hits FROM temp.hits"
			output json
		}
	}



	# Fire-and-forget: no response here, the next handler answers
	route /queued {
		sqlite {
			database default
			query    "INSERT INTO e2e.items (label) VALUES (json_extract(:body, '$.label'))"
			bind     body {http.request.body}
			continue
		}
		respond "queued" 202
	}

	# Status codes
	route /insert-returning {
		sqlite {
			database default
			query  "INSERT INTO e2e.items (label) VALUES (json_extract(:body, '$.label')) RETURNING id, label"
			bind   body {http.request.body}
			output json
			status 201
		}
	}

	route /health {
		sqlite {
			database default
			query  "SELECT 'alive' AS health"
			output json
		}
	}

	# Extensions the driver is built with: rtree, geopoly, JSON1 and sqlite-vec.
	# Nothing here is configured by the module, so these routes are what fail if
	# a driver bump drops one.
	# A virtual table created at request time: the write classifier has to see
	# the schema in `CREATE VIRTUAL TABLE`, which is a different keyword sequence
	# from `CREATE TABLE`.
	route /ext-create {
		sqlite {
			database default
			query  "CREATE VIRTUAL TABLE IF NOT EXISTS e2e.box2 USING rtree(id, minX, maxX)"
			output none
			status 204
		}
	}

	route /ext-seed {
		sqlite {
			database default
			query  "INSERT INTO e2e.box (id, minX, maxX) VALUES (1, 0, 10), (2, 20, 30), (3, 100, 110)"
			output none
			status 204
		}
	}

	route /ext-seed-vec {
		sqlite {
			database default
			query  "INSERT INTO e2e.vec_items (rowid, embedding) VALUES (1, '[1,0,0]'), (2, '[0,1,0]')"
			output none
			status 204
		}
	}

	route /ext-rtree {
		sqlite {
			database default
			query  "SELECT id FROM e2e.box WHERE minX >= 20 AND maxX <= 30 ORDER BY id"
			output json
		}
	}

	route /ext-vec {
		sqlite {
			database default
			query  "SELECT rowid, distance FROM e2e.vec_items WHERE embedding MATCH '[1,0,0]' AND k = 2 ORDER BY distance"
			output json
		}
	}

	route /ext-csv {
		sqlite {
			database default
			query  "SELECT id, status, note FROM e2e.report ORDER BY id"
			output json
		}
	}

	# The scratch's own virtual table. The migration's unqualified CREATE is
	# pointed at the scratch schema, so this is the path that breaks if that
	# rewrite or the `temp.` rewrite in a handler regresses.
	route /ext-scratch-fts-count {
		sqlite {
			database default
			query  "SELECT name FROM temp.sqlite_master WHERE type = 'table'"
			output json
			cache  0
		}
	}

	route /ext-scratch-fts-write {
		sqlite {
			database default
			query  "INSERT INTO temp.fts (rowid, body) VALUES (1, 'quick brown fox')"
			output none
			status 204
		}
	}

	route /ext-fsdir {
		sqlite {
			database default
			query  "SELECT name, is_dir FROM e2e.files WHERE name = 'ext.csv'"
			output json
		}
	}

	route /ext-env {
		sqlite {
			database default
			query  "SELECT name, value FROM e2e.env WHERE name = 'PATH'"
			output json
		}
	}

	route /ext-fts-create {
		sqlite {
			database default
			query  "CREATE VIRTUAL TABLE IF NOT EXISTS e2e.docs USING fts5(title, body)"
			output none
			status 204
		}
	}

	route /ext-fts-seed {
		sqlite {
			database default
			query  "INSERT INTO e2e.docs (title, body) VALUES ('buy milk', 'shopping list'), ('walk dog', 'outside now')"
			output none
			status 204
		}
	}

	route /ext-fts {
		sqlite {
			database default
			query  "SELECT title FROM e2e.docs WHERE docs MATCH 'milk' ORDER BY rank"
			output json
		}
	}

	route /ext-math {
		sqlite {
			database default
			query  "SELECT round(pow(2, 10)) AS p, soundex('Robert') AS sx"
			output json
		}
	}

	route /ext-json {
		sqlite {
			database default
			query  "SELECT json_extract('{\"a\":{\"b\":2}}', '$.a.b') AS b, '{\"a\":\"x\"}' ->> '$.a' AS a, json_valid('{a:1}') AS bad"
			output json
		}
	}

	route /ext-geopoly {
		sqlite {
			database default
			query  "SELECT geopoly_area(geopoly_blob('[[0,0],[10,0],[10,10],[0,10],[0,0]]')) AS area"
			output json
		}
	}

	# UDFs
	route /http-get {
		sqlite {
			database default
			query  "SELECT http_get(json_extract(?, '$.url')) AS result"
			bind   1 {http.request.body}
			output json
		}
	}

	route /http-post {
		sqlite {
			database default
			query  "SELECT http_post(json_extract(?, '$.url'), json_extract(?, '$.data')) AS result"
			bind   1 {http.request.body}
			bind   2 {http.request.body}
			output json
		}
	}

	# regexp UDF backing the REGEXP operator
	route /regexp {
		sqlite {
			database default
			query  "SELECT 'abc123' REGEXP ? AS matched, 'abc' REGEXP '^a' AS anchored"
			bind   1 {http.request.uri.query.pattern}
			output json
		}
	}

	# Output formats
	route /dynamic {
		sqlite {
			database default
			query  "SELECT 'text/plain' AS content_type, 'from-dynamic' AS content, 201 AS http_code"
			output dynamic
		}
	}

	route /items-xml {
		sqlite {
			database default
			query  "SELECT id, label FROM e2e.items ORDER BY id"
			output xml
		}
	}

	route /items-plain {
		sqlite {
			database default
			query  "SELECT id, label FROM e2e.items ORDER BY id"
			output plain
		}
	}

	route /items-csv {
		sqlite {
			database default
			query  "SELECT id, label FROM e2e.items ORDER BY id"
			output csv
		}
	}

	route /backed-up {
		sqlite {
			database default
			query  "INSERT INTO bk.bk_items (label) VALUES (json_extract(?, '$.label'))"
			bind   1 {http.request.body}
			output json
		}
	}

	# {{ sqlite }} template function
	handle_path /tpl/* {
		templates {
			extensions {
				sqlite
			}
		}
		file_server {
			root /data/tpl
		}
	}
}

# Two extra sites, each declaring its own database: its own pool, cache and
# in-memory scratch. Neither attaches the global block's schemas (e2e, extra,
# ro, bk), so neither can query them.
http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			cache_ttl 60s
			cache_max 50

			attach site /data/site.db {
				migrate /data/site-migrations
			}
		}
	}

	handle /items {
		sqlite {
			database alpha
			query  "SELECT id, label FROM site.site_items ORDER BY id"
			output json
		}
	}
}

http://site-b.localhost:8082 {
	sqlite {
		database beta {
			cache_ttl 60s

			attach own /data/site-own.db {
				migrate /data/site-migrations
			}
		}
	}

	handle /items {
		sqlite {
			database beta
			query  "SELECT id, label FROM own.site_items ORDER BY id"
			output json
		}
	}
}

CADDY

# ── Test 0: the image runs the versions go.mod pins ────
# The container and `go test` must resolve the same dependencies: a newer
# driver in the image is exactly how user-defined functions disappeared once.
echo ""
echo "=== Test 0: dependency versions ==="
for mod in "modernc.org/sqlite" "github.com/caddyserver/caddy/v2"; do
	want=$(awk -v m="$mod" '$1 == m && $2 ~ /^v/ {print $2}' go.mod)
	got=$(docker run --rm --entrypoint /bin/cat "$IMAGE" /usr/share/licenses/versions.txt 2>/dev/null \
		| awk -v m="$mod" '$1 == "dep" && $2 == m {print $3}')
	if [ -n "$want" ] && [ "$want" = "$got" ]; then
		echo "  PASS: $mod $got matches go.mod"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $mod: go.mod pins ${want:-nothing}, image has ${got:-nothing}"
		FAIL=$((FAIL + 1))
	fi
done

echo "=== Starting Caddy container ==="
docker run -d \
	--name "$CONTAINER_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile:ro" \
	-v "$TMP:/data" \
	-p "$PORT:80" \
	-p "8081:8081" \
	-p "8082:8082" \
	"$IMAGE" \
	run --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1

echo "=== Waiting for Caddy ==="
READY=0
for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf http://127.0.0.1:$PORT/health >/dev/null 2>&1; then
		echo "Caddy ready after ${i}s"
		READY=1
		break
	fi
	sleep 1
done
# A container that never answers is a config or startup failure, and its logs are
# the only thing that says which. Print them instead of failing every later test
# with a connection error.
if [ "$READY" -eq 0 ]; then
	echo "  FAIL: Caddy never answered on port $PORT"
	docker logs "$CONTAINER_NAME" 2>&1 | tail -20 | sed 's/^/    /'
	FAIL=$((FAIL + 1))
	echo ""
	echo "=========================================="
	echo "  PASS: $PASS   FAIL: $FAIL"
	echo "=========================================="
	exit 1
fi

check() {
	local desc="$1" expected="$2" actual="$3"
	if echo "$actual" | grep -q "$expected"; then
		echo "  PASS: $desc"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $desc"
		echo "    expected to contain: $expected"
		echo "    got: $actual"
		FAIL=$((FAIL + 1))
	fi
}

# ── Test 1: DDL through a handler ──────────────────────
echo ""
echo "=== Test 1: setup ==="
RESP=$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/setup)
check "setup returns 204" '204' "$RESP"

# ── Test 2: positional binds ───────────────────────────
echo ""
echo "=== Test 2: positional binds ==="
RESP=$(curl -sf -X POST -d '{"label":"first"}' http://127.0.0.1:$PORT/insert)
check "insert first" '"affected":1' "$RESP"
RESP=$(curl -sf -X POST -d '{"label":"second"}' http://127.0.0.1:$PORT/insert)
check "insert second" '"affected":1' "$RESP"

# ── Test 3: cached read ────────────────────────────────
echo ""
echo "=== Test 3: cached read ==="
RESP=$(curl -sf http://127.0.0.1:$PORT/items)
check "rows returned" '"rows":' "$RESP"
check "first row present" '"first"' "$RESP"
check "second row present" '"second"' "$RESP"

RESP=$(curl -sf http://127.0.0.1:$PORT/count)
check "count is 2" '"cnt":2' "$RESP"

# ── Test 3b: idle pooled connections still serve reads ───
# A connection left idle past the pool's idle window is closed and reopened on
# the next use; the read must still return the committed rows.
echo ""
echo "=== Test 3b: idle connection reuse ==="
sleep 2
RESP=$(curl -sf http://127.0.0.1:$PORT/items)
check "rows after idle window" '"first"' "$RESP"
check "second row after idle window" '"second"' "$RESP"
RESP=$(curl -sf http://127.0.0.1:$PORT/count)
check "count after idle window" '"cnt":2' "$RESP"

# ── Test 4: named binds + status code ──────────────────
echo ""
echo "=== Test 4: named binds ==="
RESP=$(curl -sS -o /tmp/e2e-named.json -w '%{http_code}' -X POST \
	-d '{"label":"named"}' "http://127.0.0.1:$PORT/named-insert?tag=1")
check "named insert returns 201" '201' "$RESP"
check "named insert body" '"named"' "$(cat /tmp/e2e-named.json)"
rm -f /tmp/e2e-named.json

# ── Test 4b: case-insensitive schema ───────────────────
RESP=$(curl -sf -X POST -d '{"label":"cased"}' http://127.0.0.1:$PORT/case-insert)
check "case-variant schema writes" '"affected":1' "$RESP"
RESP=$(curl -sf http://127.0.0.1:$PORT/items)
check "row landed in the declared schema" '"cased"' "$RESP"

# ── Test 5: cross-schema join ──────────────────────────
echo ""
echo "=== Test 5: cross-schema join ==="
RESP=$(curl -sS -X POST -d '{"name":"blue"}' http://127.0.0.1:$PORT/api/tags)
check "tag created via REST snippet" '"blue"' "$RESP"
RESP=$(curl -sf http://127.0.0.1:$PORT/joined)
check "join returns the tag name" '"blue"' "$RESP"

# ── Test 6: read-only schema ───────────────────────────
echo ""
echo "=== Test 6: read-only schema ==="
RESP=$(curl -sf http://127.0.0.1:$PORT/ro)
check "read-only schema was migrated on open" '"seed"' "$RESP"

# ── Test 7: in-memory scratch ──────────────────────────
echo ""
echo "=== Test 7: scratch ==="
RESP=$(curl -sf http://127.0.0.1:$PORT/scratch-hit)
check "scratch write returns an id" '"id":' "$RESP"
RESP=$(curl -sf http://127.0.0.1:$PORT/scratch-count)
check "scratch is shared across requests" '"hits":1' "$RESP"

# ── Test 8: continue passes the request on ─────────────
echo ""
echo "=== Test 8: continue ==="
RESP=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -d '{"label":"bg"}' http://127.0.0.1:$PORT/queued)
check "next handler answers" '202' "$RESP"
sleep 1
RESP=$(curl -sf http://127.0.0.1:$PORT/items)
check "background write landed" '"bg"' "$RESP"

# ── Test 9: UDFs ───────────────────────────────────────
echo ""
echo "=== Test 9: UDFs ==="
RESP=$(curl -sf -X POST -d '{"url":"http://127.0.0.1:80/health"}' http://127.0.0.1:$PORT/http-get)
check "http_get returns the health body" 'alive' "$RESP"
RESP=$(curl -sf -X POST -d '{"url":"http://127.0.0.1:80/health","data":"{}"}' http://127.0.0.1:$PORT/http-post)
check "http_post returns the health body" 'alive' "$RESP"
RESP=$(curl -sf -G --data-urlencode 'pattern=[0-9]+' http://127.0.0.1:$PORT/regexp)
check "REGEXP matches via the UDF" '"matched":1' "$RESP"
check "REGEXP anchors" '"anchored":1' "$RESP"

# ── Test 10: output formats ────────────────────────────
echo ""
echo "=== Test 10: output formats ==="
RESP=$(curl -sS -i http://127.0.0.1:$PORT/dynamic)
check "dynamic status" '201' "$RESP"
check "dynamic content type" 'Content-Type: text/plain' "$RESP"
check "dynamic body" 'from-dynamic' "$RESP"

RESP=$(curl -sf http://127.0.0.1:$PORT/items-xml)
check "xml rows" '<rows>' "$RESP"
check "xml row data" '<label>first</label>' "$RESP"

RESP=$(curl -sf http://127.0.0.1:$PORT/items-plain)
check "plain text" 'first' "$RESP"

RESP=$(curl -sf http://127.0.0.1:$PORT/items-csv)
check "csv header" 'id,label' "$RESP"
check "csv data" '1,first' "$RESP"

# ── Test 11: per-site databases ────────────────────────
echo ""
echo "=== Test 11: sqlite database blocks ==="
RESP=$(curl -sf -H 'Host: site-a.localhost' http://127.0.0.1:8081/items)
check "database alpha serves its own schema" '"site-first"' "$RESP"

RESP=$(curl -sf -H 'Host: site-b.localhost' http://127.0.0.1:8082/items)
check "database beta serves its own schema" '"site-first"' "$RESP"

# A route naming another database's schema is refused when the config is
# adapted, so the leak cannot become a request-time surprise.
cat > "$TMP/Caddyfile.cross" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			attach site /data/site.db
		}
	}
	handle {
		sqlite {
			database alpha
			query  "SELECT id, label FROM e2e.items"
			output json
		}
	}
}

http://site-b.localhost:8082 {
	sqlite {
		database beta {
			attach e2e /data/test.db
		}
	}
	respond "b"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.cross:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "a route cannot query another database's schema" 'not declared by this database' "$RESP"

# The same schema name in two databases is allowed: each cluster attaches its
# own file, so the name resolves only inside its own cluster.
cat > "$TMP/Caddyfile.dup" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			attach site /data/site.db
		}
	}
	respond "a"
}

http://site-b.localhost:8082 {
	sqlite {
		database beta {
			attach site /data/site-own.db
			attach other /data/other.db
		}
	}
	respond "b"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.dup:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "a schema name may repeat across databases" 'Valid configuration' "$RESP"

# Two sites may share a database name: the schemas join one pool.
cat > "$TMP/Caddyfile.shared" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database shared {
			attach site /data/site.db
		}
	}
	respond "a"
}

http://site-b.localhost:8082 {
	sqlite {
		database shared {
			attach other /data/other.db
		}
	}
	respond "b"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.shared:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "two sites may share one database" 'Valid configuration' "$RESP"

# Two sites declaring one schema name inside the shared database is an error.
cat > "$TMP/Caddyfile.dupdb" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database shared {
			attach site /data/site.db
		}
	}
	respond "a"
}

http://site-b.localhost:8082 {
	sqlite {
		database shared {
			attach site /data/site-own.db
		}
	}
	respond "b"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.dupdb:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "one database cannot declare a schema twice" 'declared twice' "$RESP"

# With several databases in the config, a route that names none is an error:
# the handler cannot guess which one it means.
cat > "$TMP/Caddyfile.noname" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			attach site /data/site.db
		}
	}
	handle {
		sqlite {
			query  "SELECT id FROM site.site_items"
			output json
		}
	}
}

http://site-b.localhost:8082 {
	sqlite {
		database beta {
			attach own /data/site-own.db
		}
	}
	respond "b"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.noname:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "a route must name its database when several exist" 'several databases are declared' "$RESP"

# A handler naming a database that does not exist is a config error.
cat > "$TMP/Caddyfile.nodb" << 'CADDY'
{
	admin off
	sqlite {
	}
}

http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			attach site /data/site.db
		}
	}
	handle {
		sqlite {
			database nope
			query  "SELECT 1"
			output json
		}
	}
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.nodb:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "an unknown database is rejected at provision" 'unknown database' "$RESP"

# A database with a bad knob must fail parsing, not start silently.
cat > "$TMP/Caddyfile.badknob" << 'CADDY'
{
	admin off
}

http://site-a.localhost:8081 {
	sqlite {
		database alpha {
			attach site /data/site.db {
				migrate /data/site-migrations
				batch_size 0
			}
	}
	}
	respond "ok"
}
CADDY
RESP=$(docker run --rm -v "$TMP:/data" -v "$TMP/Caddyfile.badknob:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "invalid per-database knob is rejected" 'batch_size' "$RESP"

# ── Test 12: template function ─────────────────────────
echo ""
echo "=== Test 12: template function ==="
RESP=$(curl -sf http://127.0.0.1:$PORT/tpl/index.html)
check "template ran sqlite" 'first' "$RESP"

# ── Test 13: REST snippet ──────────────────────────────
echo ""
echo "=== Test 13: REST snippet ==="
RESP=$(curl -sf http://127.0.0.1:$PORT/api/tags)
check "list" '"rows":' "$RESP"

RESP=$(curl -sS -X POST -d '{"name":"red"}' http://127.0.0.1:$PORT/api/tags)
check "create returns the row" '"red"' "$RESP"
ID=$(echo "$RESP" | grep -o '"id":[0-9]*' | head -1 | cut -d: -f2)
check "created row has an id" '^[0-9]' "$ID"

RESP=$(curl -sf http://127.0.0.1:$PORT/api/tags/$ID)
check "fetch returns the row" '"red"' "$RESP"

RESP=$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/api/tags/99999)
check "missing row returns 404" '404' "$RESP"

RESP=$(curl -sf -X PATCH -d '{"name":"crimson"}' http://127.0.0.1:$PORT/api/tags/$ID)
check "patch updates the row" '"crimson"' "$RESP"

RESP=$(curl -sf -X PUT -d '{"name":"scarlet"}' http://127.0.0.1:$PORT/api/tags/$ID)
check "put replaces the row" '"scarlet"' "$RESP"

RESP=$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE http://127.0.0.1:$PORT/api/tags/$ID)
check "delete returns 204" '204' "$RESP"

RESP=$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/api/tags/$ID)
check "deleted row is gone" '404' "$RESP"

RESP=$(curl -sS -o /dev/null -w '%{http_code}' -X PUT http://127.0.0.1:$PORT/api/tags)
check "unmatched method returns 405" '405' "$RESP"

# ── Test 14: scheduled backup ──────────────────────────
echo ""
echo "=== Test 14: scheduled backup ==="
BK_COUNT=0
for i in 1 2 3 4 5 6 7 8 9 10; do
	BK_COUNT=$(ls "$TMP/backups" 2>/dev/null | grep -c '^bk-.*\.db$' || true)
	if [ "$BK_COUNT" -ge 1 ]; then
		break
	fi
	sleep 0.5
done

RESP=$(curl -sf -X POST -d '{"label":"bk-seed"}' http://127.0.0.1:$PORT/backed-up)
check "backed-up database accepts writes" '"affected":1' "$RESP"
sleep 2.5

NEWEST=$(ls -t "$TMP/backups" 2>/dev/null | grep '^bk-.*\.db$' | head -1)
BK_COUNT=$(ls "$TMP/backups" 2>/dev/null | grep -c '^bk-.*\.db$' || true)
echo "  backups on disk: $BK_COUNT (newest: ${NEWEST:-none})"
check "backup file written" 'bk-' "$NEWEST"

if [ -n "$NEWEST" ] && grep -qa 'SQLite format 3' "$TMP/backups/$NEWEST"; then
	echo "  PASS: backup is a SQLite database"
	PASS=$((PASS + 1))
else
	echo "  FAIL: backup is not a SQLite database"
	FAIL=$((FAIL + 1))
fi

if [ -n "$NEWEST" ] && grep -qa 'bk-seed' "$TMP/backups/$NEWEST"; then
	echo "  PASS: backup contains committed rows"
	PASS=$((PASS + 1))
else
	echo "  FAIL: backup does not contain committed rows"
	FAIL=$((FAIL + 1))
fi

if [ "$BK_COUNT" -le 2 ]; then
	echo "  PASS: retention keeps at most 2 backups"
	PASS=$((PASS + 1))
else
	echo "  FAIL: retention kept $BK_COUNT backups"
	FAIL=$((FAIL + 1))
fi

if [ "$BK_COUNT" -ge 2 ]; then
	echo "  PASS: backups repeat on schedule"
	PASS=$((PASS + 1))
else
	echo "  FAIL: expected a second scheduled backup, saw $BK_COUNT"
	FAIL=$((FAIL + 1))
fi

# ── Test 14b: extensions compiled into the driver ──────
# rtree, geopoly, JSON1 and sqlite-vec are driver build options, not module
# configuration. A driver bump that drops one must fail here.
echo ""
echo "=== Test 14b: driver extensions ==="
check "virtual table created at request time" '204' \
	"$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-create)"
check "rtree seed" '204' "$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-seed)"
check "vec0 seed" '204' "$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-seed-vec)"
check "rtree range returns only the matching row" '"id":2' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-rtree 2>/dev/null || true)"
check "vec0 nearest neighbour is rowid 1" '"rowid":1' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-vec 2>/dev/null || true)"
check "csv virtual table returns its rows" '"note":"boom, loudly"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-csv 2>/dev/null || true)"
check "fsdir lists a known file" '"name":"ext.csv"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-fsdir 2>/dev/null || true)"
check "fsdir reports a file as not a directory" '"is_dir":0' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-fsdir 2>/dev/null || true)"
check "env exposes the process environment" '"name":"PATH"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-env 2>/dev/null || true)"
check "json_extract and ->> work" '"b":2' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-json 2>/dev/null || true)"
check "json_valid rejects malformed json" '"bad":0' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-json 2>/dev/null || true)"
check "geopoly_area is the square's area" '"area":100' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-geopoly 2>/dev/null || true)"
check "fts5 virtual table is created at request time" '204' \
	"$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-fts-create)"
check "fts5 table accepts rows" '204' \
	"$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-fts-seed)"
check "fts5 matches a token" '"title":"buy milk"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-fts 2>/dev/null || true)"
check "math builtins are linked in" '"p":1024' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-math 2>/dev/null || true)"
check "soundex is linked in" '"sx":"R163"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-math 2>/dev/null || true)"
check "virtual table in the scratch exists" '"name":"fts"' \
	"$(curl -sf http://127.0.0.1:$PORT/ext-scratch-fts-count 2>/dev/null || true)"
check "virtual table in the scratch accepts a write" '204' \
	"$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:$PORT/ext-scratch-fts-write)"

# ── Test 14c: idle connection reopens a swapped file ───
# A connection idle past the pool's 60s window is closed; a file swapped under
# the live pool must be served from a reopened connection, not the old handle.
echo ""
echo "=== Test 14c: swapped file under a live pool ==="
SWAP_NAME="caddysqlite-e2e-swap"
SWAP_PORT=9096
docker rm -f "$SWAP_NAME" >/dev/null 2>&1 || true
mkdir -p "$TMP/swap"
cat > "$TMP/swap/0001_init.sql" << 'SQL'
CREATE TABLE IF NOT EXISTS items (id INTEGER PRIMARY KEY, label TEXT);
INSERT INTO items (label) VALUES ('before');
SQL
cat > "$TMP/swap.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		cache_ttl 0
		database default {
			attach e2e /data/swap/test.db {
				migrate /data/swap
			}
		}
	}
}
:80 {
	handle /items {
		sqlite {
			database default
			query  "SELECT label FROM e2e.items ORDER BY id"
			output json
		}
	}
}
CADDY
docker run -d --name "$SWAP_NAME" \
	-v "$TMP/swap.Caddyfile:/etc/caddy/Caddyfile:ro" \
	-v "$TMP:/data" \
	-p "$SWAP_PORT:80" \
	"$IMAGE" run --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1
for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf "http://127.0.0.1:$SWAP_PORT/items" >/dev/null 2>&1; then
		break
	fi
	sleep 1
done
check "read before swap" '"before"' "$(curl -sf "http://127.0.0.1:$SWAP_PORT/items")"

# Swap the file underneath the live pool, then wait past the 60s idle window.
# Build a fresh DB with the new row in a scratch container, then move it in.
docker run --rm -v "$TMP:/data" caddy:2.11.9-builder-alpine \
	sh -c "apk add --no-cache sqlite >/dev/null 2>&1 && sqlite3 /data/swap/new.db \"CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT); INSERT INTO items (label) VALUES ('after');\""
mv "$TMP/swap/test.db" "$TMP/swap/test.db.old"
mv "$TMP/swap/new.db" "$TMP/swap/test.db"
rm -f "$TMP/swap/test.db-wal" "$TMP/swap/test.db-shm" "$TMP/swap/test.db.old-wal" "$TMP/swap/test.db.old-shm"
sleep 62
check "read after idle window sees swapped file" '"after"' "$(curl -sf "http://127.0.0.1:$SWAP_PORT/items")"
docker rm -f "$SWAP_NAME" >/dev/null 2>&1 || true

# ── Test 15: provision-time validation ─────────────────
echo ""
echo "=== Provision-time validation ==="

neg() {
	local desc="$1" file="$2" expect="$3"
	local out status
	set +e
	out=$(docker run --rm -v "$file:/etc/caddy/Caddyfile:ro" -v "$TMP:/data" "$IMAGE" \
		validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1)
	status=$?
	set -e
	if [ "$status" -ne 0 ] && echo "$out" | grep -q "$expect"; then
		echo "  PASS: $desc"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $desc"
		echo "    expected non-zero exit containing: $expect"
		echo "    got exit=$status: $out"
		FAIL=$((FAIL + 1))
	fi
}

cat > "$TMP/neg-unqualified.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query  "INSERT INTO items (label) VALUES ('x')"
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-readonly-write.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach ro /data/ro.db {
				readonly
			}
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query  "INSERT INTO ro.snapshots (label) VALUES ('x')"
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-unknown-schema.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query  "INSERT INTO nope.t (x) VALUES (1)"
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-two-schemas.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app   /data/test.db
			attach extra /data/extra.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query  "INSERT INTO app.items (id) SELECT id FROM extra.tags; DELETE FROM extra.tags"
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-readonly-backup.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach ro /data/ro.db {
				readonly
				backup {
					schedule @daily
					dir      /data/backups
				}
			}
		}
	}
}
CADDY

cat > "$TMP/neg-bind-missing.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query "UPDATE app.items SET label = :label WHERE id = :id"
			bind  label {http.request.body}
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-bind-unused.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query "UPDATE app.items SET label = :label WHERE id = :id"
			bind  label {http.request.body}
			bind  id    {http.request.uri.query.id}
			bind  extra {http.request.uri.query.extra}
			output json
		}
	}
}
CADDY

cat > "$TMP/neg-use.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			use    app
			query  "SELECT 1"
			output json
		}
	}
}
CADDY

cat > "$TMP/pos-env-var.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach envtest /data/{$CADDYSQLITE_E2E_DB}.db
		}
	}
}
:8080 {
	respond "ok"
}
CADDY

cat > "$TMP/neg-method.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db {
				backup {
					method   cp
					schedule @daily
					dir      /data/backups
				}
			}
		}
	}
}
CADDY

cat > "$TMP/neg-continue-output.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		database default {
			attach app /data/test.db
		}
	}
}
:8080 {
	route /x {
		sqlite {
			query    "INSERT INTO app.items (label) VALUES ('x')"
			output   json
			continue
		}
		respond "ok"
	}
}
CADDY

neg "unqualified write fails" "$TMP/neg-unqualified.Caddyfile" 'must name a schema'
neg "write to read-only schema fails" "$TMP/neg-readonly-write.Caddyfile" 'read-only database'
neg "unknown schema fails" "$TMP/neg-unknown-schema.Caddyfile" 'unknown database'
neg "write naming two schemas fails" "$TMP/neg-two-schemas.Caddyfile" 'one schema'
neg "readonly + backup fails" "$TMP/neg-readonly-backup.Caddyfile" 'cannot be used with read_only'
neg "use is gone" "$TMP/neg-use.Caddyfile" 'unknown option'
neg "placeholder with no bind fails" "$TMP/neg-bind-missing.Caddyfile" 'no bind declares it'
neg "unused bind fails" "$TMP/neg-bind-unused.Caddyfile" 'never used by the sql'
RESP=$(docker run --rm -e CADDYSQLITE_E2E_DB=envtest -v "$TMP/pos-env-var.Caddyfile:/etc/caddy/Caddyfile:ro" -v "$TMP:/data" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "attach path expands {\$VAR} at parse" 'Valid configuration' "$RESP"
neg "unsupported backup method fails" "$TMP/neg-method.Caddyfile" 'unsupported method'
neg "continue with output fails" "$TMP/neg-continue-output.Caddyfile" 'cannot be combined with output'

# A defaults-only global block declares no databases anywhere: per the README it
# only asserts the app exists, so the config must validate rather than abort
# with "no database declared".
cat > "$TMP/pos-bare-global.Caddyfile" << 'CADDY'
{
	admin off
	sqlite {
		batch_size    128
		batch_timeout 1ms
		cache_ttl     5s
		cache_max     1000
		timeout       30s
	}
}
:8080 {
	respond "ok"
}
CADDY
RESP=$(docker run --rm -v "$TMP/pos-bare-global.Caddyfile:/etc/caddy/Caddyfile:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1 || true)
check "a defaults-only global sqlite block validates" 'Valid configuration' "$RESP"

# ── Test 16: the image boots on its shipped config ─────
# Every other test mounts a generated Caddyfile, so only this one exercises
# /srv/www/Caddyfile and the snippet location the image actually ships. A
# broken import there kills the container before it serves anything.
echo ""
echo "=== Test 16: shipped default config ==="
docker rm -f "$DEFAULT_NAME" >/dev/null 2>&1 || true
docker run -d --name "$DEFAULT_NAME" -p "127.0.0.1:$DEFAULT_PORT:80" "$IMAGE" >/dev/null 2>&1 || true

for i in 1 2 3 4 5 6 7 8 9 10; do
	if curl -sf "http://127.0.0.1:$DEFAULT_PORT/" >/dev/null 2>&1; then
		break
	fi
	sleep 1
done

if [ "$(docker inspect -f '{{.State.Running}}' "$DEFAULT_NAME" 2>/dev/null || echo missing)" = "true" ]; then
	echo "  PASS: container stays up on its shipped config"
	PASS=$((PASS + 1))
else
	echo "  FAIL: container exited on its shipped config"
	docker logs "$DEFAULT_NAME" 2>&1 | tail -5 | sed 's/^/    /'
	FAIL=$((FAIL + 1))
fi

BODY=$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/" 2>/dev/null || true)
if [ "$BODY" = "$(cat www/index.html)" ]; then
	echo "  PASS: demo page served byte for byte"
	PASS=$((PASS + 1))
else
	echo "  FAIL: demo page differs from www/index.html"
	FAIL=$((FAIL + 1))
fi

check "REST snippet answers /api/notes" '"rows":' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"
check "aggregate answers /api/health" '"notes":' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/health" 2>/dev/null || true)"
check "Caddyfile is not downloadable" '404' \
	"$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$DEFAULT_PORT/Caddyfile" 2>/dev/null || true)"
check "migrations are not downloadable" '404' \
	"$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$DEFAULT_PORT/migrations/0001_init.sql" 2>/dev/null || true)"
check "demo write returns 201" '201' \
	"$(curl -sS -o /dev/null -w '%{http_code}' -X POST -d '{"body":"shipped"}' \
		"http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"
check "demo list shows the write" '"shipped"' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"

docker rm -f "$DEFAULT_NAME" >/dev/null 2>&1 || true

# ── Summary ────────────────────────────────────────────
echo ""
echo "=========================================="
echo "  PASS: $PASS   FAIL: $FAIL"
echo "=========================================="
[ "$FAIL" -eq 0 ] && echo "ALL TESTS PASSED" || echo "SOME TESTS FAILED"
exit $FAIL
