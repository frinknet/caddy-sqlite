package database

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

var (
	regexpOnce sync.Once
	regexpErr  error
)

// openRegexpTestDB registers the UDFs once per process (the driver rejects a
// duplicate name) and hands back a fresh file-backed DB.
func openRegexpTestDB(t *testing.T) *sql.DB {
	t.Helper()
	httpFuncsOnce.Do(func() { httpFuncsErr = RegisterHTTPFuncs() })
	if httpFuncsErr != nil {
		t.Fatalf("RegisterHTTPFuncs: %v", httpFuncsErr)
	}
	regexpOnce.Do(func() { regexpErr = RegisterRegexpFunc() })
	if regexpErr != nil {
		t.Fatalf("RegisterRegexpFunc: %v", regexpErr)
	}
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "regexp.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestRegexpMatchesAndRejects(t *testing.T) {
	db := openRegexpTestDB(t)
	for _, tc := range []struct {
		pattern string
		text    string
		want    int64
	}{
		{"^a", "abc", 1},
		{"^a", "bac", 0},
		{"[0-9]+", "abc123", 1},
		{"[0-9]+", "abc", 0},
	} {
		var got int64
		if err := db.QueryRow("SELECT ? REGEXP ?", tc.text, tc.pattern).Scan(&got); err != nil {
			t.Fatalf("%q REGEXP %q: %v", tc.text, tc.pattern, err)
		}
		if got != tc.want {
			t.Errorf("%q REGEXP %q = %d, want %d", tc.text, tc.pattern, got, tc.want)
		}
	}
}

func TestRegexpIsCaseSensitiveByDefault(t *testing.T) {
	db := openRegexpTestDB(t)
	var got int64
	if err := db.QueryRow("SELECT 'ABC' REGEXP '^abc$'").Scan(&got); err != nil {
		t.Fatalf("query: %v", err)
	}
	if got != 0 {
		t.Errorf("default REGEXP should be case-sensitive, got %d", got)
	}
}

func TestRegexpInlineCaseInsensitiveFlag(t *testing.T) {
	db := openRegexpTestDB(t)
	var got int64
	if err := db.QueryRow("SELECT 'ABC' REGEXP '(?i)^abc$'").Scan(&got); err != nil {
		t.Fatalf("query: %v", err)
	}
	if got != 1 {
		t.Errorf("(?i) should match case-insensitively, got %d", got)
	}
}

func TestRegexpNullTextIsNull(t *testing.T) {
	db := openRegexpTestDB(t)
	var isNull bool
	if err := db.QueryRow("SELECT NULL REGEXP 'a' IS NULL").Scan(&isNull); err != nil {
		t.Fatalf("query: %v", err)
	}
	if !isNull {
		t.Error("NULL REGEXP pattern should be NULL")
	}
}

func TestRegexpBadPatternIsAnError(t *testing.T) {
	db := openRegexpTestDB(t)
	if _, err := db.Exec("SELECT 'x' REGEXP '('"); err == nil {
		t.Error("an invalid pattern should return a SQL error")
	}
}

func TestRegexpCoercesNonText(t *testing.T) {
	db := openRegexpTestDB(t)
	var got int64
	if err := db.QueryRow("SELECT 123 REGEXP '^12'").Scan(&got); err != nil {
		t.Fatalf("query: %v", err)
	}
	if got != 1 {
		t.Errorf("integer text should be coerced, got %d", got)
	}
}

func TestRegexpArityIsFixed(t *testing.T) {
	db := openRegexpTestDB(t)
	if _, err := db.Exec("SELECT regexp('a')"); err == nil {
		t.Error("regexp is registered with nArg=2; a 1-arg call should fail")
	}
}
