package plugin

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

// clusterDecl is one declared cluster: a name, its cluster-wide defaults, and
// the databases attached to it. A cluster is one pool, one cache and one
// in-memory scratch, and nothing is shared with another cluster.
type clusterDecl struct {
	name     string
	defaults EngineConfig
	dbs      []*AttachConfig

	// scratch is set when the cluster declares a `temp { ... }` block. A
	// cluster without one has no scratch schema at all.
	scratch *scratchConfig
}

// scratchConfig is a cluster's shared in-memory space. It is attached to every
// connection in the cluster's pool, so all of them see the same tables, and it
// dies with the cluster.
type scratchConfig struct {
	MigrateDir string
}

var (
	clusterMu    sync.Mutex
	clusterDecls []*clusterDecl
)

// recordCluster files a declaration. The Caddyfile adapter walks the whole
// config before the app is provisioned, so by the time Provision runs every
// declaration has arrived, from the global block and from every site.
func recordCluster(decl *clusterDecl) {
	clusterMu.Lock()
	clusterDecls = append(clusterDecls, decl)
	clusterMu.Unlock()
}

// takeClusters drains the recorded clusters. Provision runs once per config
// load, so the list is consumed rather than read, which keeps a reload from
// seeing the previous config's clusters.
func takeClusters() []*clusterDecl {
	clusterMu.Lock()
	defer clusterMu.Unlock()
	out := clusterDecls
	clusterDecls = nil
	return out
}

// parseClusterBody parses a `database <name> { <defaults> attach ... }` segment.
// The dispenser must sit on the `cluster` token; the whole segment is taken as
// one unit and reparsed, so the body is read by the ordinary block loop rather
// than by walking the caller's cursor.
func parseClusterBody(d *caddyfile.Dispenser) (*clusterDecl, error) {
	seg, name, ok := clusterSegment(d)
	if !ok {
		if len(seg) < 2 {
			return nil, errNoClusterBlock
		}
		return nil, noBlockError{name: seg[1].Text}
	}
	sub := caddyfile.NewDispenser(seg)
	if !sub.Next() {
		return nil, sub.ArgErr()
	}
	if !sub.NextArg() {
		return nil, sub.ArgErr()
	}
	// A cluster name is any non-empty string without whitespace: it is only
	// ever a map key and a label in errors, never SQL.
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return nil, sub.Errf("database name %q must not contain whitespace", name)
	}

	decl := &clusterDecl{
		name: name,
		defaults: EngineConfig{
			BatchSize:    defaultBatchSize,
			BatchTimeout: defaultBatchTimeout,
			CacheTTL:     defaultCacheTTL,
			CacheMax:     defaultCacheMax,
		},
	}

	for n := sub.Nesting(); sub.NextBlock(n); {
		switch sub.Val() {
		case "batch_size":
			if !sub.NextArg() {
				return nil, sub.ArgErr()
			}
			v, err := strconv.Atoi(sub.Val())
			if err != nil || v < 1 || v > 4096 {
				return nil, sub.Errf("database %q: batch_size must be 1..4096", name)
			}
			decl.defaults.BatchSize = v
		case "batch_timeout":
			if !sub.NextArg() {
				return nil, sub.ArgErr()
			}
			dur, err := caddy.ParseDuration(sub.Val())
			if err != nil || dur <= 0 || dur > time.Second {
				return nil, sub.Errf("database %q: batch_timeout must be >0 and <=1s", name)
			}
			decl.defaults.BatchTimeout = dur
		case "cache_ttl":
			if !sub.NextArg() {
				return nil, sub.ArgErr()
			}
			dur, err := caddy.ParseDuration(sub.Val())
			if err != nil || dur < 0 {
				return nil, sub.Errf("database %q: cache_ttl: %v", name, err)
			}
			decl.defaults.CacheTTL = dur
		case "cache_max":
			if !sub.NextArg() {
				return nil, sub.ArgErr()
			}
			v, err := strconv.Atoi(sub.Val())
			if err != nil || v < 0 {
				return nil, sub.Errf("database %q: cache_max: %v", name, err)
			}
			decl.defaults.CacheMax = v
		case "timeout":
			if !sub.NextArg() {
				return nil, sub.ArgErr()
			}
			dur, err := caddy.ParseDuration(sub.Val())
			if err != nil || dur < 0 {
				return nil, sub.Errf("database %q: timeout: %v", name, err)
			}
			decl.defaults.Timeout = dur
		case "temp":
			cfg, err := parseScratchBlock(sub)
			if err != nil {
				return nil, err
			}
			decl.scratch = cfg
		case "attach":
			cfg, err := parseAttachBlock(sub)
			if err != nil {
				return nil, err
			}
			decl.dbs = append(decl.dbs, cfg)
		default:
			return nil, sub.Errf("database %q: unknown option %q", name, sub.Val())
		}
	}

	if len(decl.dbs) == 0 {
		return nil, sub.Errf("database %q declares no schema: add `attach <name> <file>`", name)
	}
	if _, err := mergeDBs(decl.dbs); err != nil {
		return nil, sub.Errf("database %q: %v", name, err)
	}
	return decl, nil
}

// clusterSegment takes the whole `database <name> { ... }` segment and returns it
// with its name. ok is false when the segment carries no block, which means the
// caller is selecting a cluster rather than declaring one.
func clusterSegment(d *caddyfile.Dispenser) (caddyfile.Segment, string, bool) {
	seg := d.NextSegment()
	if !segmentHasBlock(seg) || len(seg) < 2 {
		return seg, "", false
	}
	return seg, seg[1].Text, true
}

// segmentHasBlock reports whether a cluster segment carries a `{ ... }` body.
func segmentHasBlock(seg caddyfile.Segment) bool {
	for _, t := range seg {
		if t.Text == "{" {
			return true
		}
	}
	return false
}

// errNoClusterBlock reports that a `database <name>` had no block, so it names a
// cluster for a route rather than declaring one. The name is the segment's
// second token.
var errNoClusterBlock = errors.New("no cluster block")

// noBlockError carries the name of a `database <name>` that had no block.
type noBlockError struct{ name string }

func (e noBlockError) Error() string { return errNoClusterBlock.Error() }
func (e noBlockError) Unwrap() error { return errNoClusterBlock }

// parseScratchBlock parses `temp { migrate <dir> }`. The block is optional; a
// cluster without one has no scratch schema.
func parseScratchBlock(d *caddyfile.Dispenser) (*scratchConfig, error) {
	cfg := &scratchConfig{}
	for n := d.Nesting(); d.NextBlock(n); {
		switch d.Val() {
		case "migrate":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			cfg.MigrateDir = d.Val()
		default:
			return nil, d.Errf("temp: unknown option %q", d.Val())
		}
	}
	return cfg, nil
}

var _ caddy.Module = (*SQLite)(nil)
