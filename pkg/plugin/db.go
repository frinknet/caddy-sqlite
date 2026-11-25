package plugin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"go.uber.org/zap"

	"github.com/frinknet/caddy-sqlite/pkg/database"
)

const (
	// defaultOptimizeInterval is SQLite's own recommendation for PRAGMA
	// optimize: about once a day, bounded by analysis_limit.
	defaultOptimizeInterval = 24 * time.Hour

	defaultBatchSize    = 128
	defaultBatchTimeout = 5 * time.Millisecond
	defaultCacheTTL     = 5 * time.Second
	defaultCacheMax     = 1000

	// defaultCluster is the runtime name used for the global block's databases,
	// so a Caddyfile with only `db` blocks keeps one pool. It may not be used as
	// a cluster name.
	defaultCluster = "default"

	// reservedConnectionSchema is reserved for a future per-connection space.
	// It is rejected so a config cannot depend on behaviour that does not
	// exist yet.
	reservedConnectionSchema = "_"
)

// AttachConfig is one declared database. Its name is the schema every query uses to
// address it, and its path is the file attached under that schema.
//
// The tuning knobs are per database. A nil pointer means "inherit the global
// default"; the pointer fields are set only when the block names them.
type AttachConfig struct {
	Name       string
	Path       string
	MigrateDir string
	ReadOnly   bool
	Optimize   time.Duration
	Backup     *database.BackupConfig

	BatchSize    *int
	BatchTimeout *time.Duration
	CacheTTL     *time.Duration
	CacheMax     *int
	Timeout      *time.Duration
}

// EngineConfig holds the process-wide defaults that every declared database
// inherits for the knobs it does not set. The pool and the cache themselves are
// always process-wide; their per-database policy lives in AttachConfig.
type EngineConfig struct {
	BatchSize    int
	BatchTimeout time.Duration
	CacheTTL     time.Duration
	CacheMax     int
	Timeout      time.Duration
}

// profile resolves a database's effective profile by applying its overrides on
// top of the engine defaults.
func (c EngineConfig) profile(db *AttachConfig) database.Profile {
	p := database.Profile{
		BatchSize:    c.BatchSize,
		BatchTimeout: c.BatchTimeout,
		CacheTTL:     c.CacheTTL,
		CacheMax:     c.CacheMax,
		Timeout:      c.Timeout,
	}
	if db == nil {
		return p
	}
	p.ReadOnly = db.ReadOnly
	if db.BatchSize != nil {
		p.BatchSize = *db.BatchSize
	}
	if db.BatchTimeout != nil {
		p.BatchTimeout = *db.BatchTimeout
	}
	if db.CacheTTL != nil {
		p.CacheTTL = *db.CacheTTL
	}
	if db.CacheMax != nil {
		p.CacheMax = *db.CacheMax
	}
	if db.Timeout != nil {
		p.Timeout = *db.Timeout
	}
	return p
}

type pendingConfig struct {
	engine EngineConfig
	dbs    []*AttachConfig
}

var (
	pendingMu sync.Mutex
	pending   *pendingConfig
)

var identifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseGlobalOption is the UnmarshalGlobalFunc for `sqlite`. It parses the
// engine knobs and every `db` declaration, stores them in `pending`, and
// returns an httpcaddyfile.App so the adapter injects the app into AppsRaw.
func ParseGlobalOption(d *caddyfile.Dispenser, _ any) (any, error) {
	d.Next()

	p := &pendingConfig{
		engine: EngineConfig{
			BatchSize:    defaultBatchSize,
			BatchTimeout: defaultBatchTimeout,
			CacheTTL:     defaultCacheTTL,
			CacheMax:     defaultCacheMax,
		},
	}

	for n := d.Nesting(); d.NextBlock(n); {
		switch d.Val() {
		case "batch_size":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			v, err := strconv.Atoi(d.Val())
			if err != nil || v < 1 || v > 4096 {
				return nil, d.Errf("batch_size must be 1..4096")
			}
			p.engine.BatchSize = v
		case "batch_timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur <= 0 || dur > time.Second {
				return nil, d.Errf("batch_timeout must be >0 and <=1s")
			}
			p.engine.BatchTimeout = dur
		case "cache_ttl":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur < 0 {
				return nil, d.Errf("cache_ttl: %v", err)
			}
			p.engine.CacheTTL = dur
		case "cache_max":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			v, err := strconv.Atoi(d.Val())
			if err != nil || v < 0 {
				return nil, d.Errf("cache_max: %v", err)
			}
			p.engine.CacheMax = v
		case "timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur < 0 {
				return nil, d.Errf("timeout: %v", err)
			}
			p.engine.Timeout = dur
		case "database":
			decl, err := parseClusterBody(d)
			if err != nil {
				return nil, err
			}
			recordCluster(decl)
		default:
			return nil, d.Errf("sqlite: unknown option %q", d.Val())
		}
	}

	pendingMu.Lock()
	pending = p
	pendingMu.Unlock()

	return httpcaddyfile.App{
		Name:  "sqlite",
		Value: []byte("{}"),
	}, nil
}

func parseAttachBlock(d *caddyfile.Dispenser) (*AttachConfig, error) {
	var name string
	if !d.NextArg() {
		return nil, d.ArgErr()
	}
	name = d.Val()

	if !identifierRe.MatchString(name) {
		return nil, d.Errf("attach name %q must be an identifier (letters, digits, underscore)", name)
	}
	if strings.EqualFold(name, "main") {
		return nil, d.Errf("attach name %q is reserved by SQLite", name)
	}
	if name == reservedConnectionSchema {
		return nil, d.Errf("attach name %q is reserved for the per-connection space", name)
	}
	if strings.EqualFold(name, database.ScratchSchema) {
		return nil, d.Errf("attach %q: the shared scratch space is declared with a `temp { ... }` block, not an attach", name)
	}
	if !d.NextArg() {
		return nil, d.ArgErr()
	}
	path := d.Val()

	cfg := &AttachConfig{Name: name, Path: path}
	for n := d.Nesting(); d.NextBlock(n); {
		switch d.Val() {
		case "migrate":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			cfg.MigrateDir = d.Val()
		case "readonly":
			cfg.ReadOnly = true
		case "optimize":
			// Bare `optimize` takes the default interval; `optimize 0` turns it
			// off. SQLite's own guidance is to run PRAGMA optimize about once a
			// day, so that is the default rather than "off".
			if !d.NextArg() {
				cfg.Optimize = defaultOptimizeInterval
				continue
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur < 0 {
				return nil, d.Errf("optimize: %v", err)
			}
			cfg.Optimize = dur
		case "batch_size":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			v, err := strconv.Atoi(d.Val())
			if err != nil || v < 1 || v > 4096 {
				return nil, d.Errf("db %q: batch_size must be 1..4096", name)
			}
			cfg.BatchSize = &v
		case "batch_timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur <= 0 || dur > time.Second {
				return nil, d.Errf("db %q: batch_timeout must be >0 and <=1s", name)
			}
			cfg.BatchTimeout = &dur
		case "cache_ttl":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur < 0 {
				return nil, d.Errf("db %q: cache_ttl: %v", name, err)
			}
			cfg.CacheTTL = &dur
		case "cache_max":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			v, err := strconv.Atoi(d.Val())
			if err != nil || v < 0 {
				return nil, d.Errf("db %q: cache_max: %v", name, err)
			}
			cfg.CacheMax = &v
		case "timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil || dur < 0 {
				return nil, d.Errf("db %q: timeout: %v", name, err)
			}
			cfg.Timeout = &dur
		case "backup":
			b := &database.BackupConfig{Name: name}
			for nn := d.Nesting(); d.NextBlock(nn); {
				switch d.Val() {
				case "method":
					if !d.NextArg() {
						return nil, d.ArgErr()
					}
					if d.Val() != "vacuum_into" {
						return nil, d.Errf("backup: unsupported method %q (only vacuum_into)", d.Val())
					}
					b.Method = d.Val()
				case "schedule":
					args := d.RemainingArgs()
					if len(args) == 0 {
						return nil, d.ArgErr()
					}
					b.Schedule = joinArgs(args)
				case "dir":
					if !d.NextArg() {
						return nil, d.ArgErr()
					}
					b.Dir = d.Val()
				case "retain":
					if !d.NextArg() {
						return nil, d.ArgErr()
					}
					v, err := strconv.Atoi(d.Val())
					if err != nil || v < 0 {
						return nil, d.Errf("retain: %v", err)
					}
					b.Retain = v
				default:
					return nil, d.Errf("backup: unknown option %q", d.Val())
				}
			}
			cfg.Backup = b
		default:
			return nil, d.Errf("attach: unknown option %q", d.Val())
		}
	}
	if cfg.ReadOnly && (cfg.Optimize > 0 || cfg.Backup != nil) {
		return nil, d.Errf("attach %q: backup and optimize cannot be used with read_only", name)
	}
	return cfg, nil
}

// mergeDBs folds every declared database into one list, rejecting a name or a
// file declared twice. The global block and a site-level `database` block
// directive both contribute; the merge is where two sites that disagree about
// one file become a startup error instead of a silent last-wins.
func mergeDBs(groups ...[]*AttachConfig) ([]*AttachConfig, error) {
	var out []*AttachConfig
	seenName := map[string]bool{}
	seenPath := map[string]string{}
	for _, g := range groups {
		for _, cfg := range g {
			if seenName[cfg.Name] {
				return nil, fmt.Errorf("sqlite: db %q declared twice", cfg.Name)
			}
			seenName[cfg.Name] = true
			if other, ok := seenPath[cfg.Path]; ok {
				return nil, fmt.Errorf("sqlite: db %q and %q both point to %q", cfg.Name, other, cfg.Path)
			}
			seenPath[cfg.Path] = cfg.Name
			out = append(out, cfg)
		}
	}
	return out, nil
}

func joinArgs(args []string) string {
	out := ""
	for i, a := range args {
		if i > 0 {
			out += " "
		}
		out += a
	}
	return out
}

// Engine is the app: it owns the cluster, applies migrations, and starts the
// per-database maintenance jobs.
type Engine struct {
	engine EngineConfig
	log    *zap.Logger

	// clusters holds one runtime per declared cluster. Each has its own pool,
	// cache and scratch, so a schema is visible only inside the cluster that
	// declares it. A Caddyfile with no cluster uses one implicit
	// cluster named after the default, so older configs keep working.
	clusters map[string]*clusterRuntime
	order    []*clusterRuntime
	fallback *clusterRuntime
	byName   map[string]*clusterRuntime
}

// clusterRuntime is one cluster: its pool, cache and scheduled work.
type clusterRuntime struct {
	name        string
	dbs         []*AttachConfig
	cluster     *database.Cluster
	stops       []func()
	handles     []*sql.DB
	handlesByDB map[string]*sql.DB
}

func (Engine) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "sqlite",
		New: func() caddy.Module { return new(Engine) },
	}
}

func (m *Engine) Start() error { return nil }

func (m *Engine) Stop() error { return nil }

func (m *Engine) Provision(ctx caddy.Context) error {
	m.log = ctx.Logger(m)

	pendingMu.Lock()
	p := pending
	pending = nil
	pendingMu.Unlock()

	if p == nil {
		// A config whose databases are all declared with site-level
		// site-level `database` blocks still needs an app; it just has no defaults.
		p = &pendingConfig{engine: EngineConfig{
			BatchSize:    defaultBatchSize,
			BatchTimeout: defaultBatchTimeout,
			CacheTTL:     defaultCacheTTL,
			CacheMax:     defaultCacheMax,
		}}
	}
	m.engine = p.engine

	clusters := takeClusters()
	if len(clusters) == 0 && len(p.dbs) == 0 {
		return fmt.Errorf("sqlite: no database declared: add a `sqlite { database <name> { attach ... } }` block in a site or the global block")
	}

	// Two sites naming one cluster share it: their databases join one pool,
	// one cache and one scratch. The first declaration fixes the defaults, and
	// a conflicting database declaration is an error below.
	m.clusters = map[string]*clusterRuntime{}
	m.byName = map[string]*clusterRuntime{}
	grouped := map[string]*clusterDecl{}
	var groupOrder []string
	for _, decl := range clusters {
		if g, ok := grouped[decl.name]; ok {
			g.dbs = append(g.dbs, decl.dbs...)
			continue
		}
		grouped[decl.name] = decl
		groupOrder = append(groupOrder, decl.name)
	}
	for _, name := range groupOrder {
		decl := grouped[name]
		merged, err := mergeDBs(decl.dbs)
		if err != nil {
			m.cleanup()
			return fmt.Errorf("cluster %q: %w", name, err)
		}
		r, err := m.openSite(ctx, name, decl.defaults, merged, decl.scratch)
		if err != nil {
			m.cleanup()
			return err
		}
		m.clusters[name] = r
	}
	if len(p.dbs) > 0 {
		if _, ok := m.clusters[defaultCluster]; ok {
			m.cleanup()
			return fmt.Errorf("sqlite: cluster %q is reserved for the global block's databases", defaultCluster)
		}
		r, err := m.openSite(ctx, defaultCluster, m.engine, p.dbs, nil)
		if err != nil {
			m.cleanup()
			return err
		}
		m.clusters[defaultCluster] = r
		m.fallback = r
	}

	// openSite already registered every runtime in m.order, so a failure part
	// way through still closes the pools opened so far.
	for _, r := range m.clusters {
		for _, cfg := range r.dbs {
			if prev, ok := m.byName[cfg.Name]; ok && prev != r {
				m.cleanup()
				return fmt.Errorf("sqlite: schema %q is declared by databases %q and %q; a schema name must belong to one database",
					cfg.Name, prev.name, r.name)
			}
			m.byName[cfg.Name] = r
		}
	}
	sort.Slice(m.order, func(i, j int) bool { return m.order[i].name < m.order[j].name })
	return nil
}

// openSite builds one site's runtime: migrations, maintenance, and a pool that
// attaches only the databases handed to it. The runtime is registered with the
// engine as soon as its pool exists, so a later failure still closes it.
func (m *Engine) openSite(ctx context.Context, name string, defaults EngineConfig, dbs []*AttachConfig, scratch *scratchConfig) (*clusterRuntime, error) {
	r := &clusterRuntime{name: name, dbs: dbs}

	seenName := map[string]bool{}
	seenPath := map[string]string{}
	var attaches []database.Attach
	var writable []string
	for _, cfg := range dbs {
		if seenName[cfg.Name] {
			return nil, fmt.Errorf("sqlite: db %q declared twice", cfg.Name)
		}
		seenName[cfg.Name] = true
		if other, ok := seenPath[cfg.Path]; ok {
			return nil, fmt.Errorf("sqlite: db %q and %q both point to %q", cfg.Name, other, cfg.Path)
		}
		seenPath[cfg.Path] = cfg.Name

		path, err := expandEnv(cfg.Path)
		if err != nil {
			return nil, fmt.Errorf("db %q: %w", cfg.Name, err)
		}
		if path == "" {
			return nil, fmt.Errorf("db %q: path resolved empty", cfg.Name)
		}
		cfg.Path = path

		if cfg.MigrateDir != "" {
			if err := m.migrate(ctx, cfg); err != nil {
				return nil, err
			}
		}
		attaches = append(attaches, database.Attach{
			Schema:   cfg.Name,
			Path:     path,
			ReadOnly: cfg.ReadOnly,
		})
		if !cfg.ReadOnly {
			writable = append(writable, cfg.Name)
		}
	}

	// A cluster with no `temp` block has no scratch schema: nothing is
	// attached, and `temp.x` in SQL fails with SQLite's own no-such-table.
	var scratchPath string
	if scratch != nil {
		scratchPath = database.ScratchURI(name)
		attaches = append(attaches, database.Attach{
			Schema: database.ScratchAttachName(),
			Path:   scratchPath,
		})
		writable = append(writable, database.ScratchAttachName())
	}

	perDB := make(map[string]database.Profile, len(dbs))
	for _, cfg := range dbs {
		perDB[cfg.Name] = defaults.profile(cfg)
	}
	cluster, err := database.OpenCluster(ctx, attaches, writable, defaults.profile(nil), perDB)
	if err != nil {
		return nil, err
	}
	r.cluster = cluster
	m.order = append(m.order, r)

	// The scratch space is shared by every connection, so its tables are
	// created once here rather than replayed per connection.
	if scratch != nil && scratch.MigrateDir != "" {
		conn, err := cluster.Anchor().Conn(ctx)
		if err != nil {
			r.close(m.log)
			return nil, fmt.Errorf("temp: migrate: %w", err)
		}
		applyErr := database.ApplyConn(ctx, conn, os.DirFS(scratch.MigrateDir), ".", database.ScratchAttachName())
		conn.Close()
		if applyErr != nil {
			r.close(m.log)
			return nil, fmt.Errorf("cluster %q: temp: migrate %q: %w", name, scratch.MigrateDir, applyErr)
		}
	}

	for _, cfg := range dbs {
		if err := r.startMaintenance(cfg, m.log); err != nil {
			r.close(m.log)
			return nil, err
		}
	}
	return r, nil
}

// migrate opens the file read-write, applies pending migrations, and closes it.
// A database declared readonly is migrated here and only then attached mode=ro,
// so the migration runs exactly once and serving stays read-only.
func (m *Engine) migrate(ctx context.Context, cfg *AttachConfig) error {
	db, err := database.OpenDB(ctx, database.OpenConfig{Path: cfg.Path})
	if err != nil {
		return fmt.Errorf("db %q: migrate: %w", cfg.Name, err)
	}
	defer db.Close()

	if err := database.Apply(ctx, db, os.DirFS(cfg.MigrateDir), "."); err != nil {
		return fmt.Errorf("db %q: migrate: %w", cfg.Name, err)
	}
	return nil
}

// maintenanceDB returns the handle kept for a database's scheduled work, or nil.
func (r *clusterRuntime) maintenanceDB(cfg *AttachConfig) *sql.DB {
	if db, ok := r.handlesByDB[cfg.Name]; ok {
		return db
	}
	return nil
}

func (r *clusterRuntime) startMaintenance(cfg *AttachConfig, log *zap.Logger) error {
	if cfg.Optimize <= 0 && cfg.Backup == nil {
		return nil
	}
	db, err := database.OpenDB(context.Background(), database.OpenConfig{Path: cfg.Path})
	if err != nil {
		return fmt.Errorf("db %q: maintenance handle: %w", cfg.Name, err)
	}
	r.handles = append(r.handles, db)
	if r.handlesByDB == nil {
		r.handlesByDB = map[string]*sql.DB{}
	}
	r.handlesByDB[cfg.Name] = db

	if cfg.Optimize > 0 && !cfg.ReadOnly {
		stop := make(chan struct{})
		go runOptimize(stop, db, cfg.Optimize, log)
		r.stops = append(r.stops, func() { close(stop) })
	}
	if cfg.Backup != nil && !cfg.ReadOnly {
		sched, err := database.NewBackupScheduler(*cfg.Backup, db, log)
		if err != nil {
			return fmt.Errorf("db %q: %w", cfg.Name, err)
		}
		r.stops = append(r.stops, sched.Close)
	}
	return nil
}

func (m *Engine) Cleanup() error {
	m.cleanup()
	return nil
}

func (m *Engine) cleanup() {
	for _, r := range m.order {
		r.close(m.log)
	}
	m.clusters = nil
	m.order = nil
	m.fallback = nil
	m.byName = nil
}

// close stops one site's scheduled work, runs its final maintenance and closes
// its handles and pool.
func (r *clusterRuntime) close(log *zap.Logger) {
	for _, stop := range r.stops {
		stop()
	}
	r.stops = nil
	// SQLite recommends running PRAGMA optimize when a connection is about to
	// close; this is that moment. Only for databases that opted in.
	for _, cfg := range r.dbs {
		if cfg.Optimize <= 0 || cfg.ReadOnly {
			continue
		}
		db := r.maintenanceDB(cfg)
		if db == nil {
			continue
		}
		if err := maintainOnce(context.Background(), db); err != nil && log != nil {
			log.Warn("final maintenance failed", zap.String("db", cfg.Name), zap.Error(err))
		}
	}
	for _, db := range r.handles {
		db.Close()
	}
	r.handles = nil
	if r.cluster != nil {
		r.cluster.Close()
		r.cluster = nil
	}
}

// Site returns the runtime a handler or template provisioned in the site keyed
// by d runs against. An unknown key (a config with no site-level declarations)
// falls back to the global block's databases, which is the only site a
// global-only Caddyfile has.
// Cluster returns the runtime a handler asked for by name. An empty name means
// "the site's only cluster", and falls back to the global block's databases.
func (m *Engine) Cluster(name string) (*clusterRuntime, error) {
	if name == "" {
		// An unnamed handler means the global block's databases: that is the
		// only cluster it can mean without a name, and it keeps a Caddyfile
		// that never mentions clusters working unchanged.
		if m.fallback != nil {
			return m.fallback, nil
		}
		if len(m.order) == 1 {
			return m.order[0], nil
		}
		return nil, fmt.Errorf("sqlite: several databases are declared; name one with `database <name>` in the sqlite block (have %s)", m.clusterNames())
	}
	if r, ok := m.clusters[name]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("sqlite: unknown database %q: declare it with `sqlite { database %s { ... } }` (have %s)", name, name, m.clusterNames())
}

func (m *Engine) clusterNames() string {
	names := make([]string, 0, len(m.order))
	for _, r := range m.order {
		names = append(names, r.name)
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// Owner names the site whose cluster carries a schema, for error messages.
func (m *Engine) Owner(name string) (*clusterRuntime, bool) {
	r, ok := m.byName[name]
	return r, ok
}

// CanonicalSchema resolves a schema name to the declared spelling within one
// site's runtime, matching the way SQLite compares schema names:
// case-insensitively. The scratch schema is always available, whatever its case.
func (r *clusterRuntime) CanonicalSchema(name string) (string, bool) {
	if strings.EqualFold(name, database.ScratchSchema) {
		return database.ScratchSchema, true
	}
	for _, cfg := range r.dbs {
		if strings.EqualFold(cfg.Name, name) {
			return cfg.Name, true
		}
	}
	return "", false
}

// AttachConfig returns the declaration for a schema.
func (r *clusterRuntime) AttachConfig(name string) (*AttachConfig, bool) {
	for _, cfg := range r.dbs {
		if cfg.Name == name {
			return cfg, true
		}
	}
	return nil, false
}

// Cluster is the pool this site reads and writes through.
func (r *clusterRuntime) Cluster() *database.Cluster { return r.cluster }

const (
	// optimizeAnalysisLimit bounds how much of each index ANALYZE may read. Our
	// request path is cached and index-driven, so planner statistics matter
	// mostly for the first miss after a cache window: a few hundred rows per
	// index is already representative for the query shapes this module serves
	// (equality and range lookups, small ORDER BYs), and it keeps the pass short
	// while requests are in flight. Higher buys nothing our plans can use.
	optimizeAnalysisLimit = 400
)

// maintainOnConn runs the maintenance pair this module actually needs, on one
// borrowed connection. Both statements share it because analysis_limit is
// connection state.
//
// The checkpoint comes first so the ANALYZE reads the main file rather than a
// WAL that has been accumulating since the last one. PASSIVE rather than
// TRUNCATE: it never blocks readers or the writer, and the WAL is already bounded
// by wal_autocheckpoint=2000, so the goal is folding committed pages back into
// the main file (cheaper cold reads, smaller VACUUM INTO backups), not shrinking
// a file that will regrow. A busy result is not an error: the next pass catches up.
func maintainOnConn(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA analysis_limit=%d", optimizeAnalysisLimit)); err != nil {
		return fmt.Errorf("analysis_limit: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA optimize"); err != nil {
		return fmt.Errorf("optimize: %w", err)
	}
	return nil
}

// maintainOnce borrows a connection for one maintenance pass.
func maintainOnce(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return maintainOnConn(ctx, conn)
}

func runOptimize(stop chan struct{}, db *sql.DB, every time.Duration, log *zap.Logger) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := maintainOnce(context.Background(), db); err != nil && log != nil {
				log.Warn("maintenance failed", zap.Error(err))
			}
		}
	}
}

var envRe = regexp.MustCompile(`\{env\.([A-Za-z_][A-Za-z0-9_]*)\}`)

func expandEnv(s string) (string, error) {
	var missing string
	out := envRe.ReplaceAllStringFunc(s, func(m string) string {
		name := m[5 : len(m)-1]
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		if missing == "" {
			missing = name
		}
		return m
	})
	if missing != "" {
		return "", fmt.Errorf("environment variable %q is not set", missing)
	}
	return out, nil
}

var (
	_ caddy.Provisioner  = (*Engine)(nil)
	_ caddy.CleanerUpper = (*Engine)(nil)
	_ caddy.App          = (*Engine)(nil)
)
