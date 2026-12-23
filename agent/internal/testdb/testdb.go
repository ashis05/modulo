// Package testdb gives integration tests a throwaway Postgres database built
// from db/migrations. It never touches an existing database: it creates a
// uniquely named one and drops it when the test ends.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BaseDomain is the platform domain every test database starts with.
const BaseDomain = "platform.test"

const defaultURL = "postgres://modulo:modulo@127.0.0.1:5432/modulo?sslmode=disable"

// adminURL is the server to create databases on. AGENT_TEST_ADMIN_URL wins,
// then DATABASE_URL (the Makefile exports the dev one), then the dev default.
// Only CREATE DATABASE and DROP DATABASE run on it.
func adminURL() string {
	for _, k := range []string{"AGENT_TEST_ADMIN_URL", "DATABASE_URL"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return defaultURL
}

func repoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.work not found above the test's directory")
		}
		dir = parent
	}
}

// New creates a fresh migrated database and returns a pool on it plus its
// connection URL.
func New(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL())
	if err != nil {
		t.Skipf("no Postgres for integration tests (run make db-up): %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "modulo_agent_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})

	u, err := url.Parse(adminURL())
	if err != nil {
		t.Fatal("bad admin URL")
	}
	u.Path = "/" + name
	testURL := u.String()

	pool, err := pgxpool.New(ctx, testURL)
	if err != nil {
		t.Fatalf("open test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	migrate(t, pool, filepath.Join(repoRoot(t), "db", "migrations"))
	// The agent writes this at startup; without it the database refuses every
	// custom domain (migration 00021).
	if _, err := pool.Exec(ctx, `INSERT INTO platform_settings (base_domain) VALUES ($1)`, BaseDomain); err != nil {
		t.Fatalf("set the platform base domain: %v", err)
	}
	return pool, testURL
}

// migrate runs the Up half of every goose migration, in order.
func migrate(t testing.TB, pool *pgxpool.Pool, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations in %s", dir)
	}
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		up := string(raw)
		if i := strings.Index(up, "-- +goose Down"); i >= 0 {
			up = up[:i]
		}
		if _, err := pool.Exec(context.Background(), up); err != nil {
			t.Fatalf("migration %s: %v", filepath.Base(f), err)
		}
	}
}
