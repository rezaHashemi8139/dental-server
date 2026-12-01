-- Device slots: a clinic's device limit (plans.max_devices_per_clinic) counts its
-- ACTIVE installations: not revoked, not deactivated by the owner, and with access
-- that has not expired (see InstallationService in proto/dental/v1/installation.proto
-- and activeInstallation in internal/service/subscription.go).
--
-- access_expires_at is when the installation's latest offline grant ends (raised on
-- every login), and at first offline_access after it registered; existing ones get
-- last_seen_at + offline_access. deactivated_at is set by the clinic owner
-- (InstallationService.Deactivate), apart from revoked_at, which an administrator sets.

-- +goose Up

ALTER TABLE installations
    ADD COLUMN deactivated_at    timestamptz,
    ADD COLUMN access_expires_at timestamptz;
UPDATE installations SET access_expires_at = last_seen_at + offline_access;
ALTER TABLE installations ALTER COLUMN access_expires_at SET NOT NULL;

-- +goose Down

ALTER TABLE installations
    DROP COLUMN access_expires_at,
    DROP COLUMN deactivated_at;
