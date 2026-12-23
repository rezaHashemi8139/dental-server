package database

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// AppRole is the login of the running server once the database role split is set up
// (roles.sql). It owns nothing: grants.sql lists all it may do.
const AppRole = "dental_app"

// What AppRole may do, applied by the owner of the tables after every migration run.
//
//go:embed grants.sql
var grantsSQL string

// migrationLock is the advisory lock held while the schema and the grants change, so
// that servers starting at the same time take turns.
const migrationLock int64 = 7_244_130_040

var (
	// ErrMigrationsPending means that the schema is older than this server, and that the
	// login of DATABASE_URL may not change it.
	ErrMigrationsPending = errors.New("migrations pending: run `dental-server migrate` with the login that owns the tables")
	// ErrNotOwner means that the login of MIGRATION_DATABASE_URL may not change the schema.
	ErrNotOwner = errors.New("the login in MIGRATION_DATABASE_URL does not own the tables, or may not create any")
	// ErrNoAppRole means that the role split was asked for but not set up.
	ErrNoAppRole = fmt.Errorf("the database login %s does not exist: set it up first (internal/database/roles.sql)", AppRole)
)

// Migrate applies pending migrations and then the grants of AppRole, with the login
// that owns the tables (MIGRATION_DATABASE_URL). It closes its connections before it
// returns. Without AppRole it changes nothing and returns ErrNoAppRole.
func Migrate(ctx context.Context, ownerURL string) error {
	pool, err := pgxpool.New(ctx, ownerURL)
	if err != nil {
		return fmt.Errorf("connect to database as the owner: %w", err)
	}
	defer pool.Close()
	if err := ping(ctx, pool); err != nil {
		return err
	}
	return withMigrationLock(ctx, pool, func(conn *pgx.Conn) error {
		if owner, err := mayMigrate(ctx, pool); err != nil {
			return err
		} else if !owner {
			return ErrNotOwner
		}
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, AppRole).Scan(&exists); err != nil {
			return fmt.Errorf("look up database login: %w", err)
		}
		if !exists {
			return ErrNoAppRole
		}
		if err := migrate(ctx, pool); err != nil {
			return err
		}
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return applyGrants(ctx, tx) })
	})
}

// applyGrants replaces every right of AppRole by those in grants.sql.
func applyGrants(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, grantsSQL); err != nil {
		return fmt.Errorf("apply grants: %w", err)
	}
	return nil
}

// ensureMigrated makes sure that the schema is up to date: the owner of the tables
// applies pending migrations, any other login (AppRole) only checks that there are none.
func ensureMigrated(ctx context.Context, pool *pgxpool.Pool) error {
	owner, err := mayMigrate(ctx, pool)
	if err != nil {
		return err
	}
	if !owner {
		return checkMigrated(ctx, pool)
	}
	return withMigrationLock(ctx, pool, func(*pgx.Conn) error { return migrate(ctx, pool) })
}

// mayMigrate reports whether the pool's login may change the schema: it can create
// tables and is the owner of goose's version table, or that table does not exist yet.
func mayMigrate(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var may bool
	err := pool.QueryRow(ctx, `
		SELECT coalesce(has_schema_privilege(current_schema(), 'CREATE'), false)
			AND coalesce((SELECT pg_has_role(c.relowner, 'MEMBER') FROM pg_class c
				WHERE c.oid = to_regclass('goose_db_version')), true)`).Scan(&may)
	if err != nil {
		return false, fmt.Errorf("check database rights: %w", err)
	}
	return may, nil
}

// checkMigrated returns ErrMigrationsPending unless every migration was applied. It changes nothing.
func checkMigrated(ctx context.Context, pool *pgxpool.Pool) error {
	var started bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&started); err != nil {
		return fmt.Errorf("check migrations: %w", err)
	}
	if !started { // HasPending would try to create the table
		return ErrMigrationsPending
	}

	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	provider, err := newProvider(db)
	if err != nil {
		return err
	}
	pending, err := provider.HasPending(ctx)
	if err != nil {
		return fmt.Errorf("check migrations: %w", err)
	}
	if pending {
		return ErrMigrationsPending
	}
	return nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()

	provider, err := newProvider(db)
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

func newProvider(db *sql.DB) (*goose.Provider, error) {
	provider, err := goose.NewProvider(goose.DialectPostgres, db, mustSub(migrations, "migrations"))
	if err != nil {
		return nil, fmt.Errorf("load migrations: %w", err)
	}
	return provider, nil
}

// withMigrationLock runs fn while holding migrationLock on a connection of its own, which
// it passes to fn. Closing that connection releases the lock, whatever happens.
func withMigrationLock(ctx context.Context, pool *pgxpool.Pool, fn func(*pgx.Conn) error) error {
	connectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(connectCtx, pool.Config().ConnConfig)
	if err != nil {
		return fmt.Errorf("reach database: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	// Asks again instead of waiting inside PostgreSQL: a waiting statement would block a
	// CREATE INDEX CONCURRENTLY in the migration it waits for.
	for waiting := false; ; {
		var locked bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, migrationLock).Scan(&locked); err != nil {
			return fmt.Errorf("lock migrations: %w", err)
		}
		if locked {
			return fn(conn)
		}
		if !waiting {
			waiting = true
			slog.Info("waiting for another server to finish its migrations")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("lock migrations: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}
