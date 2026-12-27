package testutil

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// DatabaseURLEnv names an already-running Postgres server to use instead of
// starting a container, for machines without Docker.
const DatabaseURLEnv = "SOAD_TEST_DATABASE_URL"

// One container per test binary; testcontainers' reaper removes it when the
// process exits.
var containerURL = sync.OnceValues(func() (string, error) {
	ctx := context.Background()
	pgContainer, err := postgres.Run(ctx,
		"postgres:16-alpine",
		postgres.WithDatabase("testdb"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		return "", err
	}
	return pgContainer.ConnectionString(ctx, "sslmode=disable")
})

// NewPool returns a pool on a fresh database with db/schema.sql applied. The
// database is dropped when the test ends, so tests can run in parallel.
func NewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := NewEmptyPool(t)
	if _, err := pool.Exec(t.Context(), DBSchema(t)); err != nil {
		t.Fatalf("failed to apply schema: %v", err)
	}
	return pool
}

// NewEmptyPool returns a pool on a fresh database with nothing in it, for
// tests that build the schema themselves. The database is dropped when the
// test ends.
func NewEmptyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()

	serverURL := os.Getenv(DatabaseURLEnv)
	if serverURL == "" {
		var err error
		if serverURL, err = containerURL(); err != nil {
			t.Fatalf("failed to start postgres container (set %s to use a running server): %v", DatabaseURLEnv, err)
		}
	}

	name := "soad_test_" + strings.ToLower(rand.Text())
	admin := func(ctx context.Context, sql string) error {
		conn, err := pgx.Connect(ctx, serverURL)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(ctx) }()
		_, err = conn.Exec(ctx, sql)
		return err
	}
	if err := admin(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("failed to create database %s: %v", name, err)
	}

	cfg, err := pgxpool.ParseConfig(serverURL)
	if err != nil {
		t.Fatalf("failed to parse postgres URL: %v", err)
	}
	cfg.ConnConfig.Database = name
	// Many tests run in parallel against one server; the default of one
	// connection per CPU per pool can exhaust max_connections.
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("failed to create connection pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		// t.Context() is already cancelled when cleanups run.
		if err := admin(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Logf("failed to drop database %s: %v", name, err)
		}
	})
	return pool
}
