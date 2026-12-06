package database

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	scratchCreateRe = regexp.MustCompile(`(?is)\bCREATE\s+(?:TEMP(?:ORARY)?\s+)?(VIRTUAL\s+TABLE|TABLE|VIEW|INDEX|TRIGGER)\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*|"[^"]+"|\[[^\]]+\])(?:\.[A-Za-z_][A-Za-z0-9_]*)?`)
)

func Apply(ctx context.Context, db *sql.DB, fsys fs.FS, dir string) error {
	return applyWith(ctx,
		func(q string, dest ...any) error { return db.QueryRowContext(ctx, q).Scan(dest...) },
		func(q string) error { _, err := db.ExecContext(ctx, q); return err },
		fsys, dir)
}

// ApplyConn is Apply on one borrowed connection, for a database whose schema is
// shared through a single connection. The caller owns and closes the connection.
func ApplyConn(ctx context.Context, conn *sql.Conn, fsys fs.FS, dir, schema string) error {
	return applyWith(ctx,
		func(q string, dest ...any) error { return conn.QueryRowContext(ctx, q).Scan(dest...) },
		func(q string) error { _, err := conn.ExecContext(ctx, qualifyScratch(q, schema)); return err },
		fsys, dir)
}

// qualifyScratch points an unqualified CREATE target at the scratch schema,
// because an unqualified name in a migration resolves to the pool's main
// database, not to the attached scratch space the migration is meant to fill.
// A target that already names a schema is left alone, and so is the module
// argument of a virtual table: `USING csv('/srv/report.csv')` has no schema to
// qualify and rewriting inside it would corrupt the path.
func qualifyScratch(body, schema string) string {
	if schema == "" {
		return body
	}
	return scratchCreateRe.ReplaceAllStringFunc(body, func(m string) string {
		sub := scratchCreateRe.FindStringSubmatch(m)
		if strings.Contains(m, ".") {
			return m
		}
		return strings.Replace(m, sub[2], schema+"."+sub[2], 1)
	})
}

func applyWith(ctx context.Context, query func(string, ...any) error, exec func(string) error, fsys fs.FS, dir string) error {
	var current int
	if err := query("PRAGMA user_version", &current); err != nil {
		return err
	}
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return err
	}
	type mig struct {
		version int
		name    string
	}
	var migs []mig
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(e.Name(), "_", 2)
		if len(parts) < 2 {
			continue
		}
		v, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		migs = append(migs, mig{version: v, name: e.Name()})
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].version < migs[j].version })
	for _, m := range migs {
		if m.version <= current {
			continue
		}
		body, err := fs.ReadFile(fsys, path.Join(dir, m.name))
		if err != nil {
			return err
		}
		if err := exec("BEGIN"); err != nil {
			return fmt.Errorf("migrate %s: begin: %w", m.name, err)
		}
		if err := exec(string(body)); err != nil {
			exec("ROLLBACK")
			return fmt.Errorf("migrate %s: %w (a migration runs as one transaction; it must not contain its own BEGIN/COMMIT or VACUUM)", m.name, err)
		}
		if err := exec(fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			exec("ROLLBACK")
			return fmt.Errorf("migrate %s: set version: %w", m.name, err)
		}
		if err := exec("COMMIT"); err != nil {
			return fmt.Errorf("migrate %s: commit: %w", m.name, err)
		}
		current = m.version
	}
	return nil
}
