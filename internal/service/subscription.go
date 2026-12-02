package service

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
)

// paidTime is what a clinic owner's subscriptions allow at one moment.
type paidTime struct {
	MaxClinics          int32
	MaxDevicesPerClinic int32
	// The end of the subscription in force, or of the last renewal that follows it without a gap.
	EndsAt time.Time
}

// paidTimeAt returns what the owner's subscription in force at `at` allows,
// or ok = false if none is in force.
func paidTimeAt(ctx context.Context, q querier, ownerID pgtype.UUID, at time.Time) (p paidTime, ok bool, err error) {
	rows, err := q.Query(ctx, `
		SELECT max_clinics, max_devices_per_clinic, starts_at, ends_at FROM subscriptions
		WHERE user_id = $1 AND canceled_at IS NULL AND ends_at > $2
		ORDER BY starts_at`, ownerID, at)
	if err != nil {
		return p, false, err
	}
	defer rows.Close()

	for rows.Next() {
		var maxClinics, maxDevices int32
		var startsAt, endsAt time.Time
		if err := rows.Scan(&maxClinics, &maxDevices, &startsAt, &endsAt); err != nil {
			return p, false, err
		}
		if !ok {
			if startsAt.After(at) {
				// Only a later subscription: nothing in force now.
				return p, false, nil
			}
			p, ok = paidTime{MaxClinics: maxClinics, MaxDevicesPerClinic: maxDevices, EndsAt: endsAt}, true
			continue
		}
		if startsAt.After(p.EndsAt) {
			break
		}
		if endsAt.After(p.EndsAt) {
			p.EndsAt = endsAt
		}
	}
	return p, ok, rows.Err()
}

// activeInstallation is the SQL condition for an installation, under the alias i,
// that holds one of its clinic's device slots at `now` (an SQL expression such as
// "$2"): not revoked, not deactivated by the owner, and with access that has not
// expired (see InstallationService in proto/dental/v1/installation.proto). Every
// device limit and installation count uses it.
func activeInstallation(now string) string {
	return `(i.revoked_at IS NULL AND i.deactivated_at IS NULL AND i.access_expires_at > ` + now + `)`
}

// offlineAccess is the SQL interval for how long a login on the installation under
// the alias i keeps working offline: its own value if an administrator set one,
// otherwise the server-wide one (server_settings). Every offline grant and the first
// access of a new installation use it.
const offlineAccess = `COALESCE(i.offline_access, (SELECT offline_access FROM server_settings))`

// sessionTTL is the SQL interval for how long a desktop app session lasts from its
// login, set by administrators (server_settings). Admin panel sessions use
// Deps.AdminSessionTTL instead.
const sessionTTL = `(SELECT session_ttl FROM server_settings)`

// checkFreeSlot checks, for a new installation, that the clinic has a free device
// slot under the owner's subscription in force: its active installations number
// fewer than max_devices_per_clinic. Without a subscription in force there is no
// limit to check yet: AuthService.Login checks it once there is one. Locks the
// clinic like checkClinicAccess.
func checkFreeSlot(ctx context.Context, q querier, ownerID, clinicID pgtype.UUID, now time.Time) error {
	p, ok, err := paidTimeAt(ctx, q, ownerID, now)
	if err != nil {
		return internal(err)
	}
	if !ok {
		return nil
	}
	if _, err := q.Exec(ctx, `SELECT 1 FROM clinics WHERE id = $1 FOR UPDATE`, clinicID); err != nil {
		return internal(err)
	}
	var active int64
	if err := q.QueryRow(ctx, `
		SELECT count(*) FROM installations i WHERE i.clinic_id = $1 AND `+activeInstallation("$2"),
		clinicID, now).Scan(&active); err != nil {
		return internal(err)
	}
	if active >= int64(p.MaxDevicesPerClinic) {
		return fail(connect.CodePermissionDenied, reasonDeviceLimitExceeded)
	}
	return nil
}

// checkClinicAccess checks that the owner's subscription in force covers the
// clinic and the installation, and returns what it allows. When the owner has
// more clinics than the subscription allows, the oldest ones are covered. An
// active installation (activeInstallation) is covered while it is among the
// clinic's oldest active ones that fit; one whose access expired only while the
// active ones leave a slot free, so it never pushes out an active one.
//
// Call it in the transaction that records the login: it locks the clinic, so two
// installations cannot take the last free slot at once.
func checkClinicAccess(ctx context.Context, q querier, ownerID, clinicID, installationID pgtype.UUID, now time.Time) (paidTime, error) {
	p, ok, err := paidTimeAt(ctx, q, ownerID, now)
	if err != nil {
		return p, internal(err)
	}
	if !ok {
		return p, fail(connect.CodePermissionDenied, reasonSubscriptionInactive)
	}
	if _, err := q.Exec(ctx, `SELECT 1 FROM clinics WHERE id = $1 FOR UPDATE`, clinicID); err != nil {
		return p, internal(err)
	}

	// Position of the clinic among the owner's clinics, oldest first; whether the
	// installation is active, its position among the clinic's active installations,
	// oldest first, and how many are active.
	var clinicRank, activeRank, activeCount int64
	var active bool
	err = q.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM clinics c
			 WHERE c.owner_id = $1 AND (c.created_at, c.id) <= (SELECT created_at, id FROM clinics WHERE id = $2)),
			(SELECT `+activeInstallation("$4")+` FROM installations i WHERE i.id = $3),
			(SELECT count(*) FROM installations i
			 WHERE i.clinic_id = $2 AND `+activeInstallation("$4")+`
			   AND (i.created_at, i.id) <= (SELECT created_at, id FROM installations WHERE id = $3)),
			(SELECT count(*) FROM installations i WHERE i.clinic_id = $2 AND `+activeInstallation("$4")+`)`,
		ownerID, clinicID, installationID, now,
	).Scan(&clinicRank, &active, &activeRank, &activeCount)
	if err != nil {
		return p, internal(err)
	}
	if clinicRank > int64(p.MaxClinics) {
		return p, fail(connect.CodePermissionDenied, reasonClinicLimitExceeded)
	}
	if (active && activeRank > int64(p.MaxDevicesPerClinic)) || (!active && activeCount >= int64(p.MaxDevicesPerClinic)) {
		return p, fail(connect.CodePermissionDenied, reasonDeviceLimitExceeded)
	}
	return p, nil
}
