package database

import (
	"database/sql/driver"
	"fmt"
	"strconv"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"modernc.org/sqlite"
)

// RegisterRegexpFunc installs the regexp UDF that backs SQLite's REGEXP
// operator. SQLite parses `X REGEXP Y` as `regexp(Y, X)`, so the pattern is
// the first argument and the text the second. Without this function the
// operator parses but errors at run time.
//
// Matching is Caddy's own regexp engine (caddyhttp.MatchRegexp, RE2): the
// pattern is case-sensitive by default, `(?i)` makes it case-insensitive, a
// pattern that does not compile returns a SQL error, and a NULL text returns
// NULL.
func RegisterRegexpFunc() error {
	if err := sqlite.RegisterScalarFunction("regexp", 2, regexpFunc); err != nil {
		return fmt.Errorf("register regexp: %w", err)
	}
	return nil
}

func regexpFunc(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("regexp: expected 2 arguments, got %d", len(args))
	}
	pattern, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("regexp: pattern must be TEXT")
	}
	text, ok := regexpText(args[1])
	if !ok {
		return nil, nil
	}
	matcher := caddyhttp.MatchRegexp{Pattern: pattern}
	if err := matcher.Provision(caddy.Context{}); err != nil {
		return nil, fmt.Errorf("regexp: %w", err)
	}
	if matcher.Match(text, caddy.NewReplacer()) {
		return int64(1), nil
	}
	return int64(0), nil
}

// regexpText renders a bound value the way SQLite's own string functions do:
// TEXT and BLOB pass through, numbers use their shortest round-tripping form,
// and NULL is reported as not-a-string so the caller can return NULL.
func regexpText(v driver.Value) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case []byte:
		return string(s), true
	case int64:
		return strconv.FormatInt(s, 10), true
	case float64:
		return strconv.FormatFloat(s, 'g', -1, 64), true
	case bool:
		return strconv.FormatBool(s), true
	case nil:
		return "", false
	default:
		return fmt.Sprint(s), true
	}
}
