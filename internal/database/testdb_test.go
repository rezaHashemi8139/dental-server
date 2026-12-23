package database

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// restrict is the SQLSTATE of every trigger that protects the AI tables (restrict_violation),
// denied the one for a missing right.
const (
	restrict = "23001"
	denied   = "42501"
)

// testURL returns the connection string of the test database as the owner of the tables.
// It comes from the environment only, never from a .env file: that file also names the
// development database and its owner.
func testURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set in the environment")
	}
	checkTestDatabase(t, url)
	return url
}

// appURL returns the connection string of the test database as AppRole. The test is
// skipped while that login does not exist, and fails when only its setting is missing.
func appURL(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	needAppRole(t, owner)
	url := os.Getenv("TEST_APP_DATABASE_URL")
	if url == "" {
		t.Fatalf("the login %s exists, but TEST_APP_DATABASE_URL is not set in the environment", AppRole)
	}
	checkTestDatabase(t, url)
	return url
}

// checkTestDatabase refuses every database without "test" in its name: these tests drop
// and empty tables.
func checkTestDatabase(t *testing.T, url string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.Database, "test") {
		t.Fatal("refusing: the database of the tests must have \"test\" in its name")
	}
}

func needAppRole(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	if !queryOne[bool](t, owner, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, AppRole) {
		t.Skipf("the database login %s does not exist yet (roles.sql): its rights cannot be tested", AppRole)
	}
}

// openTestDB returns the migrated test database as the owner.
func openTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db, err := Open(context.Background(), testURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// querier is a pool, a connection or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryOne[T any](t *testing.T, q querier, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := q.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return v
}

func queryAll[T any](t *testing.T, q querier, sql string, args ...any) []T {
	t.Helper()
	rows, err := q.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[T])
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return list
}

func exec(t *testing.T, q querier, sql string, args ...any) {
	t.Helper()
	if _, err := q.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// refused runs sql, which PostgreSQL must refuse for the reason want: the name of a
// constraint or an SQLSTATE. Inside a transaction only sql is rolled back.
func refused(t *testing.T, q querier, want, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	var err error
	if tx, ok := q.(pgx.Tx); ok {
		err = pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		})
	} else {
		_, err = q.Exec(ctx, sql, args...)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		t.Errorf("want refused by %s, got %v\n%s", want, err, sql)
	} else if pgErr.ConstraintName != want && pgErr.Code != want {
		t.Errorf("want refused by %s, got %s (%s): %s\n%s", want, pgErr.ConstraintName, pgErr.Code, pgErr.Message, sql)
	}
}

// begin starts a transaction that is always rolled back, so nothing of the test stays.
func begin(t *testing.T, db *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}
