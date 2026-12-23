package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"dental-server/internal/config"
	"dental-server/internal/database"
)

// migrate applies pending migrations and the rights of the server's own database login. It
// is a step of a release, before the new server starts:
//
//	MIGRATION_DATABASE_URL_FILE=/path/to/file dental-server migrate
//
// It reads no other setting. The running server never gets this login (see README,
// "Database login of the server").
func migrate() error {
	ownerURL, err := config.LoadMigration()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := database.Migrate(ctx, ownerURL); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "The database is up to date.")
	return nil
}
