// Package e2e exercises easy-vcs end to end: a REAL server listening on a real
// TCP socket, driven by REAL clients — the engine's HTTP protocol (push / fetch /
// RR / merge) and the system `git` CLI (clone). Everything runs once per
// available storage backend (sqlite always; postgres/mysql when their DSN env is
// set), so the same end-to-end flow is proven on every backend CI can start.
package e2e

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/easydev-org/easy-vcs/store"
)

// backend is one storage backend the e2e suite can boot a server on.
type backend struct {
	name string
	open func(t *testing.T) *store.CentralStore
}

// forBackends runs fn once per available backend as a named subtest.
func forBackends(t *testing.T, fn func(t *testing.T, cs *store.CentralStore)) {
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

func backends(t *testing.T) []backend {
	t.Helper()
	out := []backend{{
		name: "sqlite",
		open: func(t *testing.T) *store.CentralStore {
			dsn := filepath.Join(t.TempDir(), "easy-vcs.db")
			cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindSQLite, DSN: dsn})
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			return cs
		},
	}}
	if dsn := os.Getenv("EASY_VCS_TEST_PG_DSN"); dsn != "" {
		out = append(out, backend{
			name: "postgres",
			open: func(t *testing.T) *store.CentralStore { return openIsolatedPostgres(t, dsn) },
		})
	}
	if dsn := os.Getenv("EASY_VCS_TEST_MYSQL_DSN"); dsn != "" {
		out = append(out, backend{
			name: "mysql",
			open: func(t *testing.T) *store.CentralStore { return openIsolatedMySQL(t, dsn) },
		})
	}
	return out
}

func openIsolatedPostgres(t *testing.T, baseDSN string) *store.CentralStore {
	t.Helper()
	schema := uniqueName("e2epg")
	admin, err := sql.Open("pgx", baseDSN)
	if err != nil {
		t.Fatalf("pg admin: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec("CREATE SCHEMA " + quoteIdent(schema)); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("pgx", baseDSN)
		if err == nil {
			_, _ = a.Exec("DROP SCHEMA IF EXISTS " + quoteIdent(schema) + " CASCADE")
			_ = a.Close()
		}
	})
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindPostgres,
		DSN: withPGSearchPath(baseDSN, schema)})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	return cs
}

func openIsolatedMySQL(t *testing.T, baseDSN string) *store.CentralStore {
	t.Helper()
	db := uniqueName("e2emy")
	admin, err := sql.Open("mysql", baseDSN)
	if err != nil {
		t.Fatalf("mysql admin: %v", err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec("CREATE DATABASE " + quoteIdent(db)); err != nil {
		t.Fatalf("create db: %v", err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("mysql", baseDSN)
		if err == nil {
			_, _ = a.Exec("DROP DATABASE IF EXISTS " + quoteIdent(db))
			_ = a.Close()
		}
	})
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindMySQL,
		DSN: withMySQLDB(baseDSN, db)})
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	return cs
}

func withPGSearchPath(dsn, schema string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "search_path=" + schema
	}
	return strings.TrimSpace(dsn) + " search_path=" + schema
}

func withMySQLDB(dsn, db string) string {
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

var seq int

func uniqueName(prefix string) string {
	seq++
	return fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano(), seq)
}
