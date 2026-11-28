package service

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"dental-server/internal/secure"
)

// RewrapInstallationKeys wraps every stored local-database key that keys.NeedsRewrap
// reports again with the current key-encryption key, so the previous ones can be
// retired. All or nothing: if any key cannot be unwrapped, nothing changes. Returns
// how many installations were rewrapped and how many there are.
func RewrapInstallationKeys(ctx context.Context, db *pgxpool.Pool, keys *secure.KeyWrapper) (rewrapped, total int, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)

	type row struct {
		id            pgtype.UUID
		current, next []byte
	}
	rows, err := tx.Query(ctx, `SELECT installation_id, current_key, next_key FROM installation_keys FOR UPDATE`)
	if err != nil {
		return 0, 0, err
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.current, &r.next); err != nil {
			rows.Close()
			return 0, 0, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	// rewrap returns data wrapped with the current key, or nil when it is NULL or already is.
	rewrap := func(data, aad []byte) ([]byte, error) {
		if data == nil || !keys.NeedsRewrap(data) {
			return nil, nil
		}
		plain, err := keys.Unwrap(data, aad)
		if err != nil {
			return nil, err
		}
		defer secure.Wipe(plain)
		return keys.Wrap(plain, aad), nil
	}
	for _, r := range all {
		aad := uuidBytes(r.id)
		current, err := rewrap(r.current, aad)
		if err != nil {
			return 0, 0, fmt.Errorf("installation %s, current key: %w", r.id, err)
		}
		next, err := rewrap(r.next, aad)
		if err != nil {
			return 0, 0, fmt.Errorf("installation %s, next key: %w", r.id, err)
		}
		if current == nil && next == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE installation_keys
			SET current_key = coalesce($2, current_key), next_key = coalesce($3, next_key), updated_at = now()
			WHERE installation_id = $1`, r.id, current, next); err != nil {
			return 0, 0, err
		}
		rewrapped++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return rewrapped, len(all), nil
}
