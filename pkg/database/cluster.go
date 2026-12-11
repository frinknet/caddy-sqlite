package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/frinknet/caddy-sqlite/pkg/cache"
)

// ScratchSchema is how the shared scratch space is addressed in SQL. SQLite
// reserves `temp` for its own per-connection schema and refuses to attach
// anything under that name, so the shared space is attached under
// scratchAttachName and statements naming `temp` are rewritten to it.
const ScratchSchema = "temp"

// scratchAttachName is the schema the shared in-memory database is attached as.
const scratchAttachName = "scratch"

// ScratchAttachName reports the schema the shared scratch is attached under.
func ScratchAttachName() string { return scratchAttachName }

// scratchRefRe matches a `temp.`-qualified name, keeping the qualifier's
// leading boundary so `x.temp.y` is not rewritten.
var scratchRefRe = regexp.MustCompile(`(?i)\btemp\.`)

// ScratchURI is the shared in-memory database a cluster attaches as its scratch
// space. `cache=shared` is what makes every connection in the pool see the same
// tables; the name is unique per cluster so two clusters never share one.

func ScratchURI(cluster string) string {
	return "file:" + url.PathEscape(cluster) + "scratch?mode=memory&cache=shared"
}

// Cluster is the engine: one pool whose connections carry every declared
// database as an attached schema, one batcher per writable schema, and one
// shared cache with a generation counter per schema.
//
// Reads run on the pool, so any query may join across schemas. Writes are
// routed to the batcher of the schema named in the statement, which keeps every
// batch inside one file: SQLite cannot make a transaction spanning attached
// databases atomic in WAL mode, so that routing is what preserves atomicity.
//
// A cached read is keyed by the generations of the schemas its SQL names, so a
// write to one schema only evicts the entries that read it. A query that names
// no schema reads the scratch schema and is keyed by the cluster-wide counter.
type Cluster struct {
	anchor  *sql.DB
	profile Profile
	perDB   map[string]Profile

	mu       sync.Mutex
	writable map[string]bool
	batchers map[string]*Batcher

	cache   *cache.LRU
	flight  singleflight.Group
	scratch string
	gens    map[string]*atomic.Uint64
	anon    atomic.Uint64

	closed atomic.Bool
}

// OpenCluster opens the pool and attaches every entry. Entries with ReadOnly
// set are mounted mode=ro, so a write reaching that schema fails with SQLite's
// own error. Only schemas listed in writable get a batcher; writes naming
// anything else are refused before reaching SQLite.
//
// profile holds the defaults; a non-nil entry in perDB overrides it for that
// schema. A schema absent from both uses profile.
// OpenCluster opens a cluster's pool. SQLite creates the per-connection temp
// schema itself, so nothing has to be prepared for it.
func OpenCluster(ctx context.Context, attaches []Attach, writable []string, profile Profile, perDB map[string]Profile) (*Cluster, error) {
	anchor, err := OpenDB(ctx, OpenConfig{Path: ":memory:", Attach: attaches})
	if err != nil {
		return nil, err
	}
	if perDB == nil {
		perDB = map[string]Profile{}
	}
	c := &Cluster{
		anchor:   anchor,
		profile:  profile,
		perDB:    perDB,
		writable: map[string]bool{},
		batchers: map[string]*Batcher{},
		gens:     map[string]*atomic.Uint64{},
	}
	// A cluster that attaches the shared scratch has `temp` in its SQL
	// rewritten to the attach name; one that does not leaves SQL alone.
	for _, a := range attaches {
		if a.Schema == scratchAttachName {
			c.scratch = scratchAttachName
		}
	}
	for _, s := range writable {
		gen := new(atomic.Uint64)
		c.gens[s] = gen
		c.writable[s] = true
		p := c.profileFor([]string{s}, ScratchSchema)
		if p.BatchSize > 0 {
			c.batchers[s] = NewBatcher(anchor, gen, BatchConfig{
				Size:          p.BatchSize,
				Timeout:       p.BatchTimeout,
				CommitTimeout: p.Timeout,
			})
		}
	}
	if profile.CacheTTL > 0 && profile.CacheMax > 0 {
		c.cache = cache.New(profile.CacheMax)
		for s := range c.gens {
			c.cache.SetScopeLimit(s, c.scopeLimit(s))
		}
	}
	return c, nil
}

// profileFor merges the per-schema profiles of every schema a statement names.
// TTL takes the minimum because an entry must not outlive its shortest-lived
// source; timeout takes the maximum so a join is not clipped by its strictest
// participant; cache size and batch policy come from the first named schema and
// are only consulted for single-schema statements.
func (c *Cluster) profileFor(schemas []string, execSchema string) Profile {
	p := c.profile
	p.CacheMax = 0
	minTTL, maxTimeout := time.Duration(-1), c.profile.Timeout
	for _, s := range schemas {
		q := c.profileOf(s)
		if q.CacheTTL > 0 && (minTTL < 0 || q.CacheTTL < minTTL) {
			minTTL = q.CacheTTL
		}
		if q.Timeout > maxTimeout {
			maxTimeout = q.Timeout
		}
	}
	if minTTL >= 0 {
		p.CacheTTL = minTTL
	} else {
		p.CacheTTL = 0
	}
	p.Timeout = maxTimeout
	if execSchema != "" {
		e := c.profileOf(execSchema)
		p.BatchSize = e.BatchSize
		p.BatchTimeout = e.BatchTimeout
		p.ReadOnly = e.ReadOnly
		p.CacheMax = e.CacheMax
	}
	return p
}

// scopeLimit is how many cache entries one schema may hold. It is the schema's
// own cache_max, still bounded by the global one, so a database can claim a
// smaller share without hiding the process-wide ceiling.
func (c *Cluster) scopeLimit(schema string) int {
	limit := c.profileOf(schema).CacheMax
	if limit <= 0 || limit > c.profile.CacheMax {
		limit = c.profile.CacheMax
	}
	return limit
}

// cacheScope picks the budget a cached read is charged to: the first schema its
// SQL names, or the scratch schema for an unqualified statement. A join is
// charged to one schema on purpose; its invalidation already covers every schema
// it names, so charging it to each would let one row count against two budgets.
func (c *Cluster) cacheScope(schemas []string) string {
	if len(schemas) > 0 {
		return schemas[0]
	}
	return ScratchSchema
}

func (c *Cluster) profileOf(schema string) Profile {
	if p, ok := c.perDB[schema]; ok {
		return p
	}
	return c.profile
}

// genFor returns the generation counter of a schema, creating one on demand so
// a lazily declared schema (the scratch schema) still has a counter.
func (c *Cluster) genFor(schema string) *atomic.Uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.gens[schema]; ok {
		return g
	}
	g := new(atomic.Uint64)
	c.gens[schema] = g
	return g
}

// knownSchemas narrows a raw token scan to the schemas this cluster actually
// carries, so a table alias (`n.id`) or a quoted name that merely looks like
// `x.y` does not become a phantom dependency. Matching is case-insensitive, as
// SQLite's schema name resolution is.
func (c *Cluster) knownSchemas(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	c.mu.Lock()
	out := make([]string, 0, len(raw))
	for _, name := range raw {
		if strings.EqualFold(name, ScratchSchema) {
			out = append(out, ScratchSchema)
			continue
		}
		for declared := range c.gens {
			if strings.EqualFold(declared, name) {
				out = append(out, declared)
				break
			}
		}
	}
	c.mu.Unlock()
	return out
}

func (c *Cluster) schemasOf(sqlText string) []string {
	return c.knownSchemas(Schemas(sqlText))
}

func (c *Cluster) bump(schema string) {
	if schema == "" {
		c.anon.Add(1)
		return
	}
	c.genFor(schema).Add(1)
}

func (c *Cluster) bumpAll() {
	c.mu.Lock()
	gens := make([]*atomic.Uint64, 0, len(c.gens))
	for _, g := range c.gens {
		gens = append(gens, g)
	}
	c.mu.Unlock()
	for _, g := range gens {
		g.Add(1)
	}
	c.anon.Add(1)
}

func (c *Cluster) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	var errs []error
	c.mu.Lock()
	for _, b := range c.batchers {
		errs = append(errs, b.Close())
	}
	c.batchers = map[string]*Batcher{}
	c.mu.Unlock()
	if c.anchor != nil {
		errs = append(errs, c.anchor.Close())
	}
	return errors.Join(errs...)
}

// Gen reports a process-wide counter bumped by every commit, whatever schema
// it wrote. For anything narrower, use the generation of the schemas the
// statement actually names; cached reads fold those.
func (c *Cluster) Gen() uint64 { return c.anon.Load() }

// GenFor reports the generation counter of one schema.
func (c *Cluster) GenFor(schema string) uint64 { return c.genFor(schema).Load() }

// Anchor exposes the pool. Maintenance work must not use it: migrations,
// backups and optimization run against each file on its own handle.
func (c *Cluster) Anchor() *sql.DB { return c.anchor }

// CanonicalSchema resolves a schema name to its declared spelling, matching
// the way SQLite compares schema names: case-insensitively. The scratch
// schema is always available, whatever its case.
func (c *Cluster) CanonicalSchema(name string) (string, bool) {
	if strings.EqualFold(name, ScratchSchema) {
		return ScratchSchema, true
	}
	for k := range c.perDB {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

// Writable reports whether a schema accepts writes.
func (c *Cluster) Writable(schema string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writable[schema]
}

func (p Profile) deadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, p.Timeout)
}

// foldGens folds the generation of every schema a statement names into a
// single value, so a commit to one schema only changes the keys of the entries
// that read it. A statement naming no schema reads the scratch schema and uses
// the cluster-wide counter.
func (c *Cluster) foldGens(schemas []string) uint64 {
	h := fnv.New64a()
	if len(schemas) == 0 {
		fmt.Fprintf(h, "%s:%d\x00", ScratchSchema, c.anon.Load())
		return h.Sum64()
	}
	for _, s := range schemas {
		fmt.Fprintf(h, "%s:%d\x00", strings.ToLower(s), c.genFor(s).Load())
	}
	return h.Sum64()
}

// rewriteScratch points `temp.`-qualified names at the cluster's shared scratch
// schema. SQLite reserves `temp` for its own per-connection database, so the
// shared space is attached under a different name and SQL is translated here.
func (c *Cluster) rewriteScratch(sqlText string) string {
	if c.scratch == "" {
		return sqlText
	}
	return scratchRefRe.ReplaceAllString(sqlText, "${1}"+c.scratch+".")
}

func (c *Cluster) QueryCached(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	sqlText = c.rewriteScratch(sqlText)
	schemas := c.schemasOf(sqlText)
	profile := c.profileFor(schemas, "")
	ctx, cancel := profile.deadline(ctx)
	defer cancel()

	if c.cache == nil {
		return queryRows(ctx, c.anchor, sqlText, args)
	}
	key := cache.Key(c.foldGens(schemas), sqlText, args)
	scope := c.cacheScope(schemas)
	if v, ok := c.cache.Get(key); ok {
		return v.([]map[string]any), nil
	}
	ch := c.flight.DoChan(strconv.FormatUint(key, 16), func() (any, error) {
		if v, ok := c.cache.Get(key); ok {
			return v, nil
		}
		rows, err := queryRows(ctx, c.anchor, sqlText, args)
		if err != nil {
			return nil, err
		}
		if len(rows) <= 100 && profile.CacheTTL > 0 {
			c.cache.PutScoped(key, scope, rows, profile.CacheTTL)
		}
		return rows, nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]map[string]any), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Cluster) QueryDirect(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	sqlText = c.rewriteScratch(sqlText)
	ctx, cancel := c.profileFor(c.schemasOf(sqlText), "").deadline(ctx)
	defer cancel()
	return queryRows(ctx, c.anchor, sqlText, args)
}

// QueryStream runs a read and hands back the open rows, bounded by the
// configured timeout. The caller must close the rows and call cancel when done
// reading, so the deadline outlives the stream.
func (c *Cluster) QueryStream(ctx context.Context, sqlText string, args []any) (*sql.Rows, context.CancelFunc, error) {
	sqlText = c.rewriteScratch(sqlText)
	ctx, cancel := c.profileFor(c.schemasOf(sqlText), "").deadline(ctx)
	rows, err := c.anchor.QueryContext(ctx, sqlText, args...)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return rows, cancel, nil
}

// WriteStmt routes a write to the batcher of the schema it names. Scratch
// writes (empty schema, or ScratchSchema) run unbatched: there is no file to
// group commits on.
func (c *Cluster) WriteStmt(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error) {
	sqlText = c.rewriteScratch(sqlText)
	ctx, cancel := c.profileFor([]string{schema}, schema).deadline(ctx)
	defer cancel()

	if schema == "" || schema == ScratchSchema {
		res, err := execDirect(ctx, c.anchor, sqlText, args, returnsRows)
		if err != nil {
			return nil, err
		}
		c.bump(ScratchSchema)
		return res, nil
	}

	c.mu.Lock()
	batcher := c.batchers[schema]
	allowed := c.writable[schema]
	c.mu.Unlock()

	if !allowed {
		return nil, fmt.Errorf("sqlite: schema %q is not writable", schema)
	}
	if batcher != nil {
		return batcher.Submit(ctx, sqlText, args, returnsRows)
	}
	res, err := execDirect(ctx, c.anchor, sqlText, args, returnsRows)
	if err != nil {
		return nil, err
	}
	c.bump(schema)
	return res, nil
}

func queryRows(ctx context.Context, db *sql.DB, sqlText string, args []any) ([]map[string]any, error) {
	stmt, err := db.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanRows(rows)
}

func execDirect(ctx context.Context, db *sql.DB, sqlText string, args []any, returnsRows bool) (*BatchResult, error) {
	if returnsRows {
		stmt, err := db.PrepareContext(ctx, sqlText)
		if err != nil {
			return nil, err
		}
		defer stmt.Close()
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		data, err := ScanRows(rows)
		if err != nil {
			return nil, err
		}
		return &BatchResult{Rows: data, HasRows: true}, nil
	}
	stmt, err := db.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	res, err := stmt.ExecContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	return &BatchResult{Affected: n}, nil
}
