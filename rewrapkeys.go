package main

import (
	"context"
	"fmt"
	"os"

	"dental-server/internal/database"
	"dental-server/internal/secure"
	"dental-server/internal/service"
)

// rewrapKeys wraps the stored local-database keys again with the current
// KEY_ENCRYPTION_KEY, after it was replaced:
//
//  1. Generate a new key. Set it as KEY_ENCRYPTION_KEY and move the old one to
//     PREVIOUS_KEY_ENCRYPTION_KEYS; restart the server (keys keep working meanwhile).
//  2. Run `dental-server rewrap-keys`.
//  3. Remove the old key from PREVIOUS_KEY_ENCRYPTION_KEYS and restart.
//
// Running it again changes nothing. If a key cannot be unwrapped, nothing changes.
func rewrapKeys() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	keys, err := secure.NewKeyWrapper(cfg.KeyEncryptionKey, cfg.PreviousKeyEncryptionKeys...)
	if err != nil {
		return err
	}
	ctx := context.Background()
	db, err := database.Open(ctx, cfg.DatabaseURL, database.WithMigrationURL(cfg.MigrationDatabaseURL))
	if err != nil {
		return err
	}
	defer db.Close()

	rewrapped, total, err := service.RewrapInstallationKeys(ctx, db, keys)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Rewrapped the keys of %d of %d installations with the current KEY_ENCRYPTION_KEY.\n", rewrapped, total)
	return nil
}
