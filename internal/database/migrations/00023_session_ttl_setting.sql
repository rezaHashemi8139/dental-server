-- How long a desktop app session (AuthService.Login) lasts is set by administrators
-- (AdminService.UpdateServerSettings), 12 hours at first, as SESSION_TTL was by
-- default. SESSION_TTL now only sets admin panel sessions. A session still never
-- outlasts the offline grant of its login.

-- +goose Up

ALTER TABLE server_settings
    ADD COLUMN session_ttl interval NOT NULL DEFAULT '12 hours',
    ADD CONSTRAINT server_settings_session_ttl_positive CHECK (session_ttl > interval '0');

-- +goose Down

ALTER TABLE server_settings DROP COLUMN session_ttl;
