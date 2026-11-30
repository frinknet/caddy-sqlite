caddy-sqlite — Specification

A Caddy module that exposes SQLite database files over an HTTP request handler, with connection pooling, read caching, per-table change notification, per-schema generation counters, migrations, maintenance, and HTTP user-defined functions. It is the reference backend for `caddy-graphql`, but this document describes `caddy-sqlite` on its own terms: what it does, how it does it, and what it exposes to other Caddy modules.

---

## 1. Overview

`caddy-sqlite` is a Caddy app (`sqlite`) plus a Caddy HTTP handler (`http.handlers.sqlite`). It:

1. Opens one SQLite pool per declared cluster.
2. Attaches every declared database file to every connection in that pool under its declared schema name.
3. Optionally attaches a shared in-memory scratch schema.
4. Routes reads through the pool (cached or direct) and writes to a per-schema batcher.
5. Registers `sqlite3_update_hook` on every pooled connection, so it knows which table changed on every write.
6. Maintains a per-schema generation counter that is bumped on every commit, and a per-table watcher that is signalled by the update hook, so caches and subscribers detect change cheaply and at table granularity.
7. Runs migrations at startup and optional maintenance (optimize, backup) on a schedule.
8. Exposes its cluster to other Caddy modules through a small interface (`Site`), which `caddy-graphql` consumes.

The handler serves one SQL statement per request: it binds named or positional parameters from the request, runs the statement through the cluster, and renders the result as JSON or as a templated body.

---

## 2. Assumptions

`caddy-sqlite` assumes it is the **only writer** to every attached database file. The update hook (§10) sees every write that goes through the module's pool; a write from another process is invisible to it, and will not invalidate the cache or signal `Watch`. A deployment that shares a file with another writer must either accept stale cache entries until the TTL expires, or disable the cache.

This assumption is what allows per-table invalidation: if every write is seen, the hook's database and table name are sufficient to evict exactly the entries that read the changed table. Without it, only `PRAGMA data_version` (a per-database poll) would cover external writes, at the cost of per-table granularity.

---

## 3. Packages and Files

| File | Responsibility |
|---|---|
| `sqlite.go` | Package entry; `init()` calling `RegisterHTTPFuncs` and registering the update-hook factory. |
| `pkg/database/store.go` | `OpenDB`, `OpenConfig`, `Attach`, `attachConnector`, DSN construction. |
| `pkg/database/pool.go` | `Pool`, `DB`, `Profile`, `ScanRows`, per-database cache and batcher. |
| `pkg/database/cluster.go` | `Cluster`, `OpenCluster`, schema attachment, generation counters, per-table watchers, cache scoping, `QueryCached`, `QueryDirect`, `QueryStream`, `WriteStmt`, `Watch`, scratch rewrite. |
| `pkg/database/hook.go` | `registerUpdateHook`, the callback that parses database and table names and signals `watch`. |
| `pkg/database/batch.go` | `Batcher`, `BatchConfig`, `BatchResult`. |
| `pkg/database/exec.go` | `commitBatch`, `execOne`. |
| `pkg/database/classify.go` | `Classify`, `Plan`, `WriteTarget`, `Schemas`, `NamedPlaceholders`. |
| `pkg/database/functions.go` | `RegisterHTTPFuncs`, `http_get`, `http_post`. |
| `pkg/database/migrate.go` | `Apply`, `ApplyConn`, `qualifyScratch`. |
| `pkg/database/backup.go` | `BackupConfig`, `NewBackupScheduler`. |
| `pkg/plugin/db.go` | The `sqlite` Caddy app: Caddyfile parsing, `Engine`, `clusterRuntime`, provisioning, maintenance, `Cluster(name)` lookup. |
| `pkg/plugin/handler.go` | The `http.handlers.sqlite` handler: query + bind + output. |
| `pkg/plugin/bind.go` | Placeholder binding from the request. |
| `pkg/plugin/output.go` | JSON, template, and dynamic output modes. |
| `pkg/plugin/response.go` | Response shaping. |
| `pkg/plugin/template.go` | Template execution. |
| `pkg/plugin/dynamic.go` | Dynamic content-negotiation output. |
| `pkg/plugin/cluster.go` | Site-level `database` block parsing; cluster declaration. |
| `pkg/cache/key.go` | `Key(gen, sql, args)`. |
| `pkg/cache/lru.go` | `LRU`, `New`, `Get`, `Put`, `PutScoped`, `SetScopeLimit`, `EvictByScope`. |

---

## 4. Caddy Surface

### 4.1 Modules

| Module ID | Type | Purpose |
|---|---|---|
| `sqlite` | App | Owns clusters; declares databases. |
| `http.handlers.sqlite` | HTTP handler | Runs one statement per request against a named cluster. |

### 4.2 Global block

```
sqlite {
    batch_size    128
    batch_timeout 5ms
    cache_ttl     5s
    cache_max     1000
    timeout       30s
    database <name> { ... }
}
```

All five knobs are engine defaults inherited by every database that does not override them. `database` blocks declared inside the global block are collected into the implicit `default` cluster.

### 4.3 Site-level block

```
sqlite {
    database <name> { ... }
}
```

A site-level `sqlite` block also declares a database. The two forms are interchangeable in shape: the same `database <name> { attach … }` grammar is accepted inside the global `sqlite` block and inside a site's `sqlite` block. The difference is which cluster the declaration lands in and how name collisions are resolved:

- The global block's databases form the `default` cluster.
- Each site-level block declares databases for that site; when two sites declare a database with the **same name**, they join the **same cluster** and share one pool, one cache, one scratch, and one namespace. The first declaration fixes the profile defaults; a database with the same name but a different path, or a schema name that collides with one already owned by another cluster, is a provisioning error.
- A cluster declared at the site level is not visible to a site that does not name it.

### 4.4 Database declaration

```
database <name> {
    attach <schema> <path> {
        migrate  <dir>
        readonly
        optimize <duration|default|0>
        backup { ... }
        batch_size    <n>
        batch_timeout <duration>
        cache_ttl     <duration>
        cache_max     <n>
        timeout       <duration>
    }
    temp {
        migrate <dir>
    }
}
```

- `<name>` must match `[A-Za-z_][A-Za-z0-9_]*`, must not equal `main` (reserved by SQLite), must not equal `_` (reserved for a future per-connection space), and must not equal `temp` (use the `temp` block instead).
- `<schema>` is the attach name; it is the schema every query uses. `<path>` is the file; `{env.NAME}` is expanded at provision, and a missing variable is a config error.
- `readonly` mounts the file `mode=ro`. `migrate`, `optimize`, `backup` are rejected in combination with `readonly`.
- `optimize` with no argument takes the default interval (24 h); `optimize 0` turns it off.

### 4.5 Handler block

```
sqlite {
    database <name>
    query    "<sql>"
    bind     <name> <value>
    output   json|template|dynamic|none
    status   <code>
    continue
}
```

- `database` names the cluster; empty means the `default` cluster (global-block databases).
- `query` is one statement.
- `bind` may be repeated; the value is a Caddy placeholder resolved from the request.
- `output` selects the response shape.
- `continue` tells the handler to run `next` after the statement, so a later handler owns the response.

---

## 5. Opening a Database (`store.go`)

### 5.1 `OpenDB`

```go
type OpenConfig struct {
    Path     string
    ReadOnly bool
    Attach   []Attach
}

type Attach struct {
    Schema   string
    Path     string
    ReadOnly bool
}
```

`OpenDB` builds a DSN (see 5.2), opens the pool, applies `SetMaxOpenConns`/`SetMaxIdleConns`/`SetConnMaxLifetime`, pings, and — if the database is writable — runs a probe transaction that creates and rolls back `__caddy_sqlite_probe__`.

### 5.2 DSN

The DSN is a `file:` URI with pragmas:

- Always: `busy_timeout(5000)`, `cache_size(-32000)`, `foreign_keys(ON)`, `temp_store(MEMORY)`.
- Read-only: `mode=ro`.
- Read-write: `journal_mode(WAL)`, `synchronous(NORMAL)`, `wal_autocheckpoint(2000)`, `mmap_size(268435456)` (omitted for `:memory:`).
- In-memory (`:memory:` or contains `:memory:`): `file::memory:` with `cache=shared`.
- A path already prefixed `file:` is passed through with the query parameters appended.

### 5.3 Connection pool sizing

`MaxOpenConns = MaxIdleConns = min(NumCPU, 8)*2 + 1`. `ConnMaxLifetime = 0` (no expiry).

### 5.4 Attach connector

When `Attach` is non-empty, `OpenDB` reuses the registered `modernc.org/sqlite` driver instance (so user-defined functions and the update hook are not lost) and wraps it in an `attachConnector`. For each new connection, the connector:

1. Runs `ATTACH DATABASE ? AS "<schema>"` for every entry.
2. Registers the update hook (§10) on the connection.
3. Hands the connection to `database/sql`.

SQLite's `ATTACH` and the update hook are per-connection state; doing both here is what makes a schema visible to the whole pool and the hook see every write.

`attachURI` passes through any path already containing `?` (the shared in-memory scratch), so escaping cannot fold the query into the path.

---

## 6. The Cluster (`cluster.go`)

A `Cluster` owns:

- one anchor `*sql.DB` whose connections carry every declared schema,
- one `Batcher` per writable schema (if the profile opts in),
- one `cache.LRU` (if the profile opts in),
- one `atomic.Uint64` generation counter per schema (created on demand),
- one `watchRegistry` keyed by `schema.table`, fed by the update hook,
- one cluster-wide `atomic.Uint64` counter (`anon`) used for statements that name no schema.

### 6.1 `OpenCluster`

```go
func OpenCluster(ctx, attaches []Attach, writable []string, profile Profile, perDB map[string]Profile) (*Cluster, error)
```

- Opens the anchor with `Path: ":memory:"` and every attach.
- Records which schemas are writable.
- Creates a per-schema generation counter for each writable schema.
- For each writable schema whose merged profile has `BatchSize > 0`, starts a `Batcher` sharing that schema's counter.
- If the global profile has `CacheTTL > 0` and `CacheMax > 0`, creates the LRU and sets each schema's scope limit.
- Creates the `watchRegistry` and wires it into the update hook registered on each connection.

### 6.2 Profiles

`Profile{BatchSize, BatchTimeout, CacheTTL, CacheMax, ReadOnly, Timeout}`. `profileFor(schemas, execSchema)` merges the per-schema profiles of every schema a statement names:

- `CacheTTL`: **minimum** of the named schemas' TTLs (an entry must not outlive its shortest-lived source).
- `Timeout`: **maximum** (a join is not clipped by its strictest participant).
- `ReadOnly`, `BatchSize`, `BatchTimeout`, `CacheMax`: taken from `execSchema` only, because they only make sense for single-schema statements.

### 6.3 Generation counters

- `GenFor(schema)` returns the schema's counter (creating it on demand).
- `Gen()` returns the cluster-wide `anon` counter.
- Every commit bumps the counter of the schema the write named (see §9), or `anon` for scratch writes.
- `foldGens(schemas)` folds the generations of every named schema into one hash for cache keys. A statement naming no schema uses `anon`.

The generation counter is the **coarse** signal: it changes when any write commits to that schema, and it is what the subscription loop polls as a fallback. The **fine** signal is the per-table watcher (§10), which fires when the update hook sees a write to a specific table.

### 6.4 Reads

```go
func (c *Cluster) QueryCached(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryDirect(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryStream(ctx, sqlText, args) (*sql.Rows, context.CancelFunc, error)
```

- All three call `rewriteScratch` first (see 6.5).
- All three apply the merged profile's `Timeout` as a `context.WithTimeout`.
- `QueryCached`: if the cluster has no cache, falls back to `QueryDirect`. Otherwise computes `cache.Key(foldGens(schemas), sqlText, args)`, checks the LRU, and on miss uses a per-cluster `singleflight` so concurrent identical reads share one query. Caches results only if the row count is ≤ 100 and the merged TTL is > 0. The cache scope is `cacheScope(schemas)` — the first named schema, or the scratch schema for an unqualified statement.
- `QueryStream`: opens rows with the merged deadline; the caller owns `Close` and the returned `cancel`.

### 6.5 Scratch rewrite

SQLite reserves `temp` for its own per-connection database, so the shared scratch space is attached as `scratch`. A cluster whose attaches include the scratch records `c.scratch = "scratch"`; every read and write passes through `rewriteScratch`, which rewrites `temp.` to `scratch.` using `scratchRefRe = (?i)temp\.` with the leading boundary preserved, so `x.temp.y` is not rewritten. A cluster without a scratch block leaves SQL unchanged; `temp.x` then fails with SQLite's own "no such table".

### 6.6 Writes

```go
func (c *Cluster) WriteStmt(ctx, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error)
```

- Rewrites scratch, applies the merged deadline.
- If `schema` is empty or `ScratchSchema`, runs `execDirect` on the anchor and bumps `ScratchSchema`.
- Otherwise checks `c.writable[schema]`; if not writable, returns `sqlite: schema "<name>" is not writable`.
- If a batcher exists for the schema, submits; the batcher bumps the schema's generation on commit.
- If no batcher (the profile did not opt in), runs `execDirect` on the anchor and bumps the schema's generation.

The update hook fires on the writing connection during execution and signals the per-table watchers, regardless of whether the write went through a batcher.

### 6.7 `Watch`

```go
func (c *Cluster) Watch(ctx context.Context, schema string) <-chan struct{}
```

Returns a channel that receives a value when any table in `schema` changes. The channel is buffered (capacity 1); a signal that arrives while the buffer is full is dropped, so a slow consumer does not block the writer. The channel is closed when `ctx` is done.

A write to `schema.notes` signals every watcher of `schema`; a write to `schema.tags` also signals every watcher of `schema`. This is the coarse contract: a watcher of a schema wakes on any change to that schema. A consumer that needs table granularity calls `WatchTable(schema, table)` (§6.8).

### 6.8 `WatchTable`

```go
func (c *Cluster) WatchTable(ctx context.Context, schema, table string) <-chan struct{}
```

Returns a channel that receives a value when `schema.table` changes. This is the fine contract, driven directly by the update hook's database and table name arguments. A consumer that re-runs a selection against one table uses `WatchTable`; a consumer that re-runs a selection spanning several tables uses `Watch` on the schema, or combines several `WatchTable` channels.

### 6.9 Lifecycle

`Close()` stops every batcher, closes the watch registry (which closes every watcher channel), and closes the anchor. `closed` is an `atomic.Bool` so `Close` is idempotent.

`Anchor()` exposes the pool for introspection and maintenance. It is explicitly documented as unsuitable for normal use: migrations, backups, and optimization each run on their own handle.

---

## 7. `Batcher` (`batch.go`, `exec.go`)

```go
type BatchConfig struct { Size int; Timeout time.Duration }
type BatchResult struct { Rows []map[string]any; HasRows bool; Affected int64 }
type Batcher struct { /* unexported */ }
```

`NewBatcher(db, gen, cfg)` starts one goroutine. `Submit` enqueues a request and waits for its reply. The goroutine collects one batch (up to `Size` requests, or until `Timeout` elapses), opens **one transaction**, executes each statement in it, commits, and — only on commit success — bumps `gen`. It then sends each caller its reply.

**Consequences (documented, not incidental):**

- A batch is one transaction. Two statements that land in different batches are **not** atomic. A GraphQL `insert_many`, which issues one insert per object, is not atomic on `caddy-sqlite`.
- `returnsRows = true` runs the statement with `QueryContext` inside the transaction and scans the rows before commit. This is what makes `RETURNING` work through the batcher.
- On commit failure, every reply in the batch gets the commit error unless it already had a statement error; the generation is not bumped.
- The update hook fires per statement during `execOne`, so per-table watchers are signalled before the commit completes. This is deliberate: a watcher that re-queries before the commit will see the old data, but the generation counter has not moved yet, so a cache miss will re-query and re-cache against the pre-commit state. To avoid that, `commitBatch` signals the watchers **after** commit, coalescing the per-statement signals into one per table for the batch.
- On `Close`, the input channel is closed, the run loop finishes the current batch, and `done` closes.

---

## 8. `cache.LRU` (`pkg/cache`)

- `New(max)` creates an LRU bounded by entry count.
- `Key(gen, sql, args)` hashes the three into a `uint64`.
- `Get` returns a value if present and not expired.
- `Put(key, v, ttl)` inserts unscoped.
- `PutScoped(key, scope, v, ttl)` inserts and charges the entry against `scope`'s budget.
- `SetScopeLimit(scope, n)` caps one scope's share of the global max.
- `EvictByScope(scope)` evicts every entry in `scope`; used when the update hook fires for a table in that schema and the caller wants per-table granularity.

A cached value's expiry is min(the TTL passed to `Put`/`PutScoped`, its scope's policy). Invalidation is by generation (coarse) or by `EvictByScope` (fine, when the caller has a table-to-scope mapping).

---

## 9. Statement Classification (`classify.go`)

```go
type Plan struct { IsWrite, ReturnsRows, Cacheable bool }
func Classify(sqlText string) (Plan, error)
func WriteTarget(sqlText string) (string, error)
func Schemas(sqlText string) []string
func NamedPlaceholders(sqlText string) []string
```

### 9.1 `Classify`

Strips comments, reads the first keyword, and returns:

| First keyword | Plan |
|---|---|
| `SELECT`, `EXPLAIN`, `VALUES` | `ReturnsRows: true, Cacheable: true` unless the SQL contains `HTTP_POST`, in which case `Cacheable: false`. |
| `PRAGMA` | write if `=` appears or the pragma is in `sideEffectPragmas`; otherwise readable and cacheable. |
| `INSERT`, `UPDATE`, `DELETE`, `REPLACE`, `UPSERT` | write; `ReturnsRows` if `RETURNING` appears. |
| `CREATE`, `DROP`, `ALTER`, `VACUUM`, `ANALYZE`, `REINDEX`, `ATTACH`, `DETACH` | write. |
| `WITH` | write if a write keyword appears anywhere after; otherwise readable and cacheable unless `HTTP_POST` appears. |
| anything else | error. |

`sideEffectPragmas` covers `wal_checkpoint`, `optimize`, `incremental_vacuum`, `shrink_memory`, `cache_spill`, `analysis_limit`, `soft_heap_limit`.

`hasSideEffectingUDF` is a case-insensitive substring scan for `HTTP_POST`. It is deliberately conservative: a literal `SELECT 'http_post'` loses caching (slower, not wrong). `http_get` does **not** mark a statement uncacheable.

### 9.2 `WriteTarget`

Returns the schema a write names, empty if unqualified, and an error if it names more than one. It scans for the object after `INTO` / `UPDATE` / `DELETE FROM` / `CREATE …` / `DROP …` / `ALTER TABLE` / `REINDEX` / `ANALYZE`, plus `VACUUM <schema>` directly. `PRAGMA` writes report `ScratchSchema`.

### 9.3 `Schemas`

Returns the distinct `x.` prefixes in a statement, in first-appearance order, after comment- and literal-stripping. The scan cannot distinguish a schema from a table alias; callers intersect the result with the schemas they actually carry (`Cluster.knownSchemas`).

### 9.4 `NamedPlaceholders`

Returns the distinct `:name`, `@name`, `$name` placeholders after stripping comments and string/identifier literals. Used at provision to compare against the declared `bind` names.

---

## 10. Update Hook (`hook.go`)

### 10.1 Registration

`registerUpdateHook(conn, registry)` is called by `attachConnector.Connect` on every new connection, after every `ATTACH`. It calls the `modernc.org/sqlite` driver's update-hook registration, passing a callback closed over the cluster's `watchRegistry`.

The hook is per-connection state and is only visible to writes made on that connection. Because every pooled connection registers it, and because `caddy-sqlite` assumes it is the only writer (§2), every write the module performs is seen.

### 10.2 Callback

The callback receives:

- the operation (`SQLITE_INSERT`, `SQLITE_UPDATE`, `SQLITE_DELETE`),
- the **database name** (the attached schema),
- the **table name**,
- the rowid.

It signals the watchers registered for `schema.table` and the watchers registered for `schema`. A signal is a non-blocking send on a buffered channel (capacity 1); a signal that finds the buffer full is dropped, because the watcher will re-query on the next signal and a coalesced signal is sufficient.

### 10.3 What the hook does not see

The SQLite documentation states the update hook is not invoked for:

- **`WITHOUT ROWID` tables** — the hook does not fire at all.
- Rows removed by **`ON CONFLICT REPLACE`**.
- Rows removed by the **truncate optimization**.
- Internal system tables such as `sqlite_sequence`.

These are recorded in §15. A schema that uses `WITHOUT ROWID` tables gets no per-table invalidation for those tables; the coarse generation counter and the TTL still apply.

### 10.4 Signal timing

The hook fires during statement execution, before the batcher's commit. To avoid a watcher re-querying against uncommitted state, `commitBatch` records which tables changed during the batch and signals the watchers **after** commit, one signal per table. A direct write (`execDirect`) signals immediately after the statement succeeds, because there is no batch to wait for.

---

## 11. HTTP User-Defined Functions (`functions.go`)

`RegisterHTTPFuncs` registers two scalar functions on the `modernc.org/sqlite` driver:

- `http_get(url)` → body as `TEXT`, or `NULL` on transport failure.
- `http_post(url, body [, content_type])` → body as `TEXT`, or `NULL` on transport failure. `content_type` defaults to `application/json`.

Bodies are capped at 1 MiB. The shared client has a 5 s timeout and keep-alive. Arity and type errors return a SQL error; transport failures return `NULL`.

`RegisterHTTPFuncs` must be called before any `DB` is opened. `sqlite.go`'s `init()` does so.

**`regexp` is registered by `RegisterRegexpFunc`**, also from `init()`. SQLite's `REGEXP` operator is `regexp(Y, X)` for `X REGEXP Y`, so the pattern is the first argument. The implementation is Caddy's own matcher (`caddyhttp.MatchRegexp`, RE2): case-sensitive by default, `(?i)` for a case-insensitive match, a pattern that does not compile is a SQL error, and a `NULL` text yields `NULL`.

---

## 12. Migrations (`migrate.go`)

```go
func Apply(ctx, db *sql.DB, fsys fs.FS, dir string) error
func ApplyConn(ctx, conn *sql.Conn, fsys fs.FS, dir, schema string) error
```

`Apply` runs migrations on `db`; `ApplyConn` runs them on one borrowed connection and rewrites unqualified `CREATE`/`DROP` targets to the scratch schema via `qualifyScratch`.

Both read `PRAGMA user_version` as the current version, list `*.sql` files in `dir` whose name starts with an integer, sort by that integer, and for each version greater than the current one: `BEGIN`, execute the file, `PRAGMA user_version = N`, `COMMIT`. Any failure rolls back and returns a wrapped error naming the file.

The scratch schema is migrated once, through `cluster.Anchor().Conn(ctx)`, because it is shared by every connection.

---

## 13. Maintenance (`pkg/plugin/db.go`)

Each writable database may opt into:

- **Optimize**: a ticker at `cfg.Optimize` that calls `maintainOnConn`. `maintainOnConn` runs `PRAGMA wal_checkpoint(PASSIVE)`, sets `PRAGMA analysis_limit=400`, runs `PRAGMA optimize`, all on one connection (because `analysis_limit` is connection state). A final pass runs on close.
- **Backup**: `database.NewBackupScheduler(BackupConfig, db, log)` using `VACUUM INTO` on a cron schedule with a retention count.

Both require their own handle (`OpenDB`), never the anchor. `readonly` rejects both at config time.

---

## 14. Caddy App (`pkg/plugin/db.go`)

### 14.1 Parsing

The `sqlite` global option and site-level directive both use `ParseGlobalOption`. Databases from both are collected, merged by name (a name declared twice within one cluster is an error), and grouped into clusters by the cluster name.

### 14.2 `Engine`

```go
type Engine struct {
    engine   EngineConfig
    log      *zap.Logger
    clusters map[string]*clusterRuntime
    order    []*clusterRuntime
    fallback *clusterRuntime
    byName   map[string]*clusterRuntime
}
```

- `Provision` merges pending declarations, opens each cluster with `openSite`, records the global-block cluster as `fallback`, and rejects a schema name owned by two clusters.
- `openSite` expands env vars, runs migrations on each declared database (read-only databases are migrated first, then attached `mode=ro`), attaches the scratch if a `temp` block exists, calls `OpenCluster`, migrates the scratch, and starts maintenance.
- `Cleanup` stops maintenance, runs a final optimize on opted-in databases, closes handles and the cluster.
- `Cluster(name)` returns a `*clusterRuntime`. An empty name means the `default` (global) cluster, or the site's only cluster if there is exactly one.
- `Owner(name)` returns the cluster that owns a schema name.
- `clusterRuntime.CanonicalSchema(name)` resolves a schema name case-insensitively; `temp` always resolves to `temp`.
- `clusterRuntime.AttachConfig(name)` returns the declaration.
- `clusterRuntime.Cluster()` returns the `*database.Cluster`.

### 14.3 Caddy module lifecycle

`Provision` runs on every reload. `Start` and `Stop` are no-ops. `Cleanup` is called on teardown. A failed `Provision` calls `cleanup` before returning.

---

## 15. Backend Contract Surface

`caddy-sqlite` exposes, to other modules, one value per cluster. `pkg/plugin/db.go` returns it from `Engine.Cluster(name)`; a consumer wraps it in its own `Site`:

```go
type Site struct {
    Dialect         func() Dialect
    CanonicalSchema func(string) (string, bool)
    Anchor          func() *sql.DB
    Runtime         func() Runtime
}
```

### 15.1 `Dialect` (as implemented by SQLite)

| Method | Return |
|---|---|
| `Name()` | `"sqlite"` |
| `QuoteIdent(s)` | `"` doubling |
| `QuoteLit(s)` | `'` doubling |
| `ILike()` | `LIKE` |
| `Similar()` | `""` |
| `Regex(ci)` | `REGEXP` (case-sensitive; `(?i)` for ci) |
| `Placeholder(n)` | `?` |
| `JSONObject(pairs)` | `json_object(...)` |
| `JSONArray(expr)` | `json_group_array(expr)` |
| `DecodeJSON(v)` | `string` or `[]byte` → bytes; `ok=false` for NULL |
| `SupportsReturning()` | `true` |
| `ReturningClause()` | `RETURNING *` |
| `LastInsertIDExpr()` | `""` |
| `Introspect(ctx, db, schemas)` | `introspectSQLite` |

### 15.2 `Runtime`

| Method | Behaviour |
|---|---|
| `Query(ctx, sql, args)` | `Cluster.QueryDirect` (not `QueryCached`). |
| `Write(ctx, schema, sql, args, returnsRows)` | `Cluster.WriteStmt`. |
| `GenFor(schema)` | per-schema counter. |
| `Watch(ctx, schema)` | per-schema channel, fed by the update hook. |
| `WatchTable(ctx, schema, table)` | per-table channel, fed by the update hook. |

`QueryDirect` is a deliberate choice by the current integration: the consumer does not rely on the cache. A consumer that wants the cache can call `QueryCached` directly on the cluster instead.

`Watch` and `WatchTable` are the interface `caddy-graphql` subscribes through. A consumer that only knows `GenFor` still works: `GenFor` remains the coarse fallback. A consumer that implements `Watcher` selects on `Watch` or `WatchTable` and gets per-table, push-driven invalidation.

### 15.3 `Anchor`

`Cluster.Anchor()` returns the anchor pool for introspection. The consumer passes it to `Dialect.Introspect`; the consumer must not run request-path SQL on it.

### 15.4 `CanonicalSchema`

Case-insensitive; `temp` always resolves to `temp`; every other name resolves to its declared spelling if it belongs to this cluster.

### 15.5 `BackendKey`

`caddy-sqlite` does **not** set `BackendKey`. The consumer sets it at provision, typically to a value unique per borrowed cluster. `BackendKey` is therefore a property of the consumer's view, not of `caddy-sqlite`.

---

## 16. Known Gaps and Implementation Choices

- **`Query` is `QueryDirect`, not `QueryCached`.** A consumer that polls does not get cache deduplication through the `Runtime` interface. The cache is still available via `Cluster.QueryCached`.
- **`insert_many` is not atomic.** Each statement is its own batcher submission; the batcher commits per batch. A failure mid-loop leaves earlier inserts committed.
- **`regexp` is RE2 and case-sensitive.** The UDF backs SQLite's `REGEXP` operator; a case-insensitive match is written `(?i)pattern`, not by a dialect flag. A pattern that does not compile is a SQL error.
- **The scratch schema is not introspected or exposed.** It is attached only when the config declares a `temp` block, is addressed in SQL only as `temp.*`, and is rewritten to `scratch.*` internally. It is not in `Cluster.knownSchemas` unless a write names it, and `Introspect` on a file schema never sees it.
- **`Classify` for `WITH` is textual.** A CTE that mentions a write keyword anywhere is classified as a write; a read-only CTE that happens to contain `UPDATE` inside a string literal will be misclassified. This is conservative, not wrong.
- **`WriteTarget` is a token scan, not a parser.** A schema name appearing in a comment or a string is not detected; a write naming one schema in a CTE and another in the main body is a config-time error, not a runtime one.
- **`Schemas` cannot tell a schema from a table alias.** A statement `SELECT n.id FROM notes n` reports `n` as a possible schema; `Cluster.knownSchemas` filters it against the declared set.
- **The global block's cluster is named `default`.** A site-level cluster may not use that name. A Caddyfile that never names a cluster, and declares only site-level databases, gets each site its own cluster named after the site; `Engine.Cluster("")` resolves to the site's only cluster when there is exactly one.
- **Databases with the same name in different sites share a namespace.** A site-level `database app { … }` in two vhosts joins one cluster and one pool; the first declaration fixes the profile defaults, and a conflicting path or a schema name that collides with another cluster is a provisioning error.
- **`BatchResult.HasRows` is `true` even for empty results** on the `RETURNING` path (it means "the statement had a result set", not "at least one row"). A consumer that needs the distinction must check `len(Rows)`.
- **The update hook does not fire for `WITHOUT ROWID` tables, for rows removed by `ON CONFLICT REPLACE`, for deletes using the truncate optimization, or for internal system tables.** A schema using `WITHOUT ROWID` gets no per-table invalidation; the coarse generation counter and the TTL still apply.
- **The update hook is per-connection.** It sees every write made through `caddy-sqlite`'s pool, and no write made by another process. This is the assumption in §2; a deployment that cannot guarantee it must disable the cache or accept stale entries until TTL expiry.
- **`Watch` and `WatchTable` are additive.** A consumer that only knows `GenFor` still works. A consumer that implements `Watcher` gets push-driven, per-table invalidation via the update hook, but the hook's documented exceptions apply.
- **Signal coalescing.** A watcher channel is buffered (capacity 1) and a signal that arrives while full is dropped. A slow consumer may miss intermediate signals; it will re-query on the next signal it receives, so the cache stays correct, but it may re-query less often than the number of writes.
