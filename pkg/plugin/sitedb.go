package plugin

import (
	"net/http"
	"sync"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// siteDBs collects every `sqlite_db` declaration, wherever it sits in the
// config, so the app can merge them with the global `db` blocks. The Caddyfile
// adapter walks sites before the app is provisioned, so by the time Provision
// runs every declaration has arrived.
var (
	siteDBMu sync.Mutex
	siteDBs  []*DBConfig
)

func init() {
	caddy.RegisterModule(siteDBDirective{})
	httpcaddyfile.RegisterHandlerDirective("sqlite_db", parseSiteDB)
	// Declarations belong with the site that owns them; ahead of the handlers
	// that query them, so a misordered config still reads top to bottom.
	httpcaddyfile.RegisterDirectiveOrder("sqlite_db", "after", "templates")
}

// siteDBDirective is the directive-level home for a `sqlite_db` block. The
// directive answers no requests: it exists so the Caddyfile adapter accepts the
// block in a site, and the handler it produces is a pass-through.
type siteDBDirective struct{}

func (siteDBDirective) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.sqlite_db",
		New: func() caddy.Module { return new(siteDBDirective) },
	}
}

func (siteDBDirective) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	return next.ServeHTTP(w, r)
}

// parseSiteDB parses one `sqlite_db <name> <file> { ... }` block and records
// it. The block is the same grammar as the global `db` block, so a database
// can move between the two without editing its knobs.
func parseSiteDB(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	d := h.Dispenser
	d.Next()
	cfg, err := parseDBBlock(d)
	if err != nil {
		return nil, err
	}
	siteDBMu.Lock()
	siteDBs = append(siteDBs, cfg)
	siteDBMu.Unlock()
	return siteDBDirective{}, nil
}

// takeSiteDBs drains the recorded declarations. Provision runs once per config
// load, so the list is consumed rather than read, which keeps a reload from
// seeing the previous config's databases.
func takeSiteDBs() []*DBConfig {
	siteDBMu.Lock()
	defer siteDBMu.Unlock()
	out := siteDBs
	siteDBs = nil
	return out
}

var (
	_ caddy.Module                = siteDBDirective{}
	_ caddyhttp.MiddlewareHandler = siteDBDirective{}
)
