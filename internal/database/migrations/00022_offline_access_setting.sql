-- How long a login keeps working offline (OfflineGrant.expires_at = login + this, never
-- later than the end of the clinic owner's paid time) is set by administrators:
--
-- - server_settings.offline_access: the server-wide value, 48 hours at first
--   (AdminService.UpdateServerSettings). server_settings has exactly one row.
-- - installations.offline_access: an override for one installation, NULL to follow the
--   server-wide value (AdminService.SetInstallationOfflineAccess).
--
-- Installations still on the old default (7 days) follow the server-wide value from now
-- on; any other value was set on purpose and stays as an override. Grants already given
-- keep their expiry, and so does access_expires_at.

-- +goose Up

CREATE TABLE server_settings (
    -- Always true: there is exactly one row.
    id             boolean     PRIMARY KEY DEFAULT true,
    offline_access interval    NOT NULL DEFAULT '48 hours',
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT server_settings_single_row CHECK (id),
    CONSTRAINT server_settings_offline_access_positive CHECK (offline_access > interval '0')
);
INSERT INTO server_settings DEFAULT VALUES;

ALTER TABLE installations
    ALTER COLUMN offline_access DROP NOT NULL,
    ALTER COLUMN offline_access DROP DEFAULT;
UPDATE installations SET offline_access = NULL WHERE offline_access = interval '7 days';

-- +goose Down

UPDATE installations SET offline_access = interval '7 days' WHERE offline_access IS NULL;
ALTER TABLE installations
    ALTER COLUMN offline_access SET DEFAULT '7 days',
    ALTER COLUMN offline_access SET NOT NULL;

DROP TABLE server_settings;
