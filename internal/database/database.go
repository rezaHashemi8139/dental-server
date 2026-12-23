// Package database connects to PostgreSQL and keeps its schema up to date.
package database

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Schema changes live in migrations/ as numbered SQL files and are applied on startup.
//
//go:embed migrations/*.sql
var migrations embed.FS

// Option changes how Open and Start get the schema up to date.
type Option func(*options)

type options struct {
	migrationURL string
}

// WithMigrationURL runs Migrate with the login that owns the tables before the server's
// own login is used. Only for development (ALLOW_MIGRATIONS_AT_START): in production
// `dental-server migrate` does it, and the server never holds that password. Nothing
// changes when url is empty.
func WithMigrationURL(url string) Option {
	return func(o *options) { o.migrationURL = url }
}

func newOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Open connects to PostgreSQL and applies any pending migrations, or fails right away.
// A login that may not migrate fails with ErrMigrationsPending instead.
func Open(ctx context.Context, url string, opts ...Option) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := setup(ctx, pool, newOptions(opts)); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// DB is a connection pool that may not be usable yet. Start returns it at once and
// keeps trying in the background until PostgreSQL is reachable and migrated, so the
// server can come up (and report the problem) while the database is down.
type DB struct {
	Pool *pgxpool.Pool

	mu       sync.Mutex
	notReady error
}

// Start creates the pool and begins getting it ready in the background until ctx ends.
// It only fails on an invalid connection string.
func Start(ctx context.Context, url string, opts ...Option) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	db := &DB{Pool: pool, notReady: errors.New("connecting to the database")}
	go db.prepare(ctx, newOptions(opts))
	return db, nil
}

// NotReady returns why the database cannot be used yet, or nil once it is reachable and migrated.
func (d *DB) NotReady() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.notReady
}

func (d *DB) prepare(ctx context.Context, o options) {
	const maxDelay = 30 * time.Second
	delay := time.Second
	for {
		err := setup(ctx, d.Pool, o)
		d.mu.Lock()
		d.notReady = err
		d.mu.Unlock()
		if err == nil {
			slog.Info("database ready")
			return
		}
		if ctx.Err() != nil {
			return
		}

		slog.Warn("database not ready, will retry", "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, maxDelay)
	}
}

// setup checks that PostgreSQL answers, then gets the schema up to date (see migrate.go).
func setup(ctx context.Context, pool *pgxpool.Pool, o options) error {
	if o.migrationURL != "" {
		if err := Migrate(ctx, o.migrationURL); err != nil {
			return err
		}
	}
	if err := ping(ctx, pool); err != nil {
		return err
	}
	return ensureMigrated(ctx, pool)
}

func ping(ctx context.Context, pool *pgxpool.Pool) error {
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		return fmt.Errorf("reach database: %w", err)
	}
	return nil
}
