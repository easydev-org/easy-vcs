package store

// Backend-parameterised tests: run the SAME assertions against every backend the
// environment makes available, so "works on sqlite" and "works on postgres" are
// the same test, not two tests that drift.
//
//   sqlite    always. A fresh file in a t.TempDir per subtest, so parallel
//             subtests never share a database file (and WAL/busy_timeout are
//             baked into the DSN by OpenDriver).
//   postgres  when EASY_VCS_TEST_PG_DSN is set. Each subtest gets its OWN SCHEMA
//             (search_path=<schema>), created up front and dropped after, so a
//             shared Postgres instance is safe under -parallel and clean reruns.
//   mysql     when EASY_VCS_TEST_MYSQL_DSN is set, same schema trick (mysql
//             "schema" == database; we use a unique database name).
//
// A backend that is not configured is SKIPPED (not failed): local `go test ./...`
// with no DSN still runs the sqlite half, and CI lights up the rest by exporting
// the DSNs (see ci.py's `pg` task, which docker-runs a throwaway Postgres).

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// backend is one (kind, dsn) pair plus a cleanup that tears down its isolated
// namespace. open() returns a store bound to it.
type backend struct {
	name string
	kind string
	open func(t *testing.T) *CentralStore
}

// forBackends runs fn once per available backend, as a named subtest.
func forBackends(t *testing.T, fn func(t *testing.T, cs *CentralStore)) {
	t.Helper()
	for _, b := range backends(t) {
		b := b
		t.Run(b.name, func(t *testing.T) {
			cs := b.open(t)
			t.Cleanup(func() {
				if cs != nil {
					_ = cs.Close()
				}
			})
			fn(t, cs)
		})
	}
}

// backends returns the available backends, each with an isolated open().
func backends(t *testing.T) []backend {
	t.Helper()
	out := []backend{{
		name: "sqlite",
		kind: KindSQLite,
		open: func(t *testing.T) *CentralStore {
			t.Helper()
			dsn := filepath.Join(t.TempDir(), "easy-vcs.db")
			cs, err := OpenDriver(DriverConfig{Kind: KindSQLite, DSN: dsn})
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			return cs
		},
	}}
	if dsn := os.Getenv("EASY_VCS_TEST_PG_DSN"); dsn != "" {
		out = append(out, backend{
			name: "postgres",
			kind: KindPostgres,
			open: func(t *testing.T) *CentralStore { return openIsolatedPostgres(t, dsn) },
		})
	}
	if dsn := os.Getenv("EASY_VCS_TEST_MYSQL_DSN"); dsn != "" {
		out = append(out, backend{
			name: "mysql",
			kind: KindMySQL,
			open: func(t *testing.T) *CentralStore { return openIsolatedMySQL(t, dsn) },
		})
	}
	return out
}

// openIsolatedPostgres creates a fresh schema, points the DSN's search_path at
// it, opens the store (AutoMigrate runs INTO that schema), and schedules a DROP
// SCHEMA CASCADE. The schema name is unique per call, so concurrent subtests and
// clean reruns never collide on a shared instance.
func openIsolatedPostgres(t *testing.T, baseDSN string) *CentralStore {
	t.Helper()
	schema := uniqueName("evtest")
	admin, err := sql.Open("pgx", baseDSN)
	if err != nil {
		t.Fatalf("pg admin open: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec("CREATE SCHEMA " + quoteIdent(schema)); err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("pgx", baseDSN)
		if err == nil {
			_, _ = a.Exec("DROP SCHEMA IF EXISTS " + quoteIdent(schema) + " CASCADE")
			_ = a.Close()
		}
	})
	dsn := withPGSearchPath(baseDSN, schema)
	cs, err := OpenDriver(DriverConfig{Kind: KindPostgres, DSN: dsn})
	if err != nil {
		t.Fatalf("open postgres (schema %s): %v", schema, err)
	}
	return cs
}

// openIsolatedMySQL creates a fresh database and opens the store against it.
func openIsolatedMySQL(t *testing.T, baseDSN string) *CentralStore {
	t.Helper()
	db := uniqueName("evtest")
	admin, err := sql.Open("mysql", baseDSN)
	if err != nil {
		t.Fatalf("mysql admin open: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec("CREATE DATABASE " + quoteIdent(db)); err != nil {
		t.Fatalf("create db %s: %v", db, err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("mysql", baseDSN)
		if err == nil {
			_, _ = a.Exec("DROP DATABASE IF EXISTS " + quoteIdent(db))
			_ = a.Close()
		}
	})
	cs, err := OpenDriver(DriverConfig{Kind: KindMySQL, DSN: withMySQLDB(baseDSN, db)})
	if err != nil {
		t.Fatalf("open mysql (db %s): %v", db, err)
	}
	return cs
}

// withPGSearchPath appends `search_path=<schema>` to a postgres URL or keyword
// DSN without clobbering existing options.
func withPGSearchPath(dsn, schema string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		// URL form: percent-encode the comma-free schema name is unnecessary.
		return dsn + sep + "search_path=" + schema
	}
	// keyword form: k=v k=v
	return strings.TrimSpace(dsn) + " search_path=" + schema
}

// withMySQLDB replaces the database name in a DSN. Handles both the Go MySQL
// driver's `user:pass@tcp(host)/dbname?opts` form and a plain `host/db` guess.
func withMySQLDB(dsn, db string) string {
	// The Go MySQL DSN always has .../dbname optionally followed by ?params.
	slash := strings.LastIndex(dsn, "/")
	if slash == -1 {
		return dsn
	}
	rest := dsn[slash+1:]
	params := ""
	if q := strings.Index(rest, "?"); q >= 0 {
		params = rest[q:]
	}
	return dsn[:slash+1] + db + params
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

var nameSeq int

// uniqueName returns a short, collision-free identifier safe as a schema/db name.
func uniqueName(prefix string) string {
	nameSeq++
	return fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano(), nameSeq)
}

// waitForBackendReady polls a postgres/mysql admin DSN until it answers, so a
// docker-started instance that is still booting does not fail the first test.
func waitForBackendReady(t *testing.T, driver, dsn string, budget time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	var last error
	for {
		db, err := sql.Open(driver, dsn)
		if err == nil {
			if err = db.PingContext(ctx); err == nil {
				_ = db.Close()
				return
			}
			_ = db.Close()
		}
		last = err
		select {
		case <-ctx.Done():
			t.Fatalf("backend %s not ready within %s: %v", driver, budget, last)
		case <-time.After(500 * time.Millisecond):
		}
	}
}
