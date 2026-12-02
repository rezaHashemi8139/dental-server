-- Locks AuthService.Login on an installation after too many wrong passwords in a row
-- (see loginLockout in internal/service/auth.go). Kept here, not in memory, so a
-- restart does not clear it.
--
-- failed_logins: wrong passwords in a row since the last lock or successful login.
-- login_locks: locks since the last successful login; each lock lasts twice the last.
-- login_locked_until: Login fails with "installation_locked" until then.

-- +goose Up

ALTER TABLE installations
    ADD COLUMN failed_logins      integer NOT NULL DEFAULT 0,
    ADD COLUMN login_locks        integer NOT NULL DEFAULT 0,
    ADD COLUMN login_locked_until timestamptz,
    ADD CONSTRAINT installations_failed_logins_not_negative CHECK (failed_logins >= 0),
    ADD CONSTRAINT installations_login_locks_not_negative CHECK (login_locks >= 0);

-- +goose Down

ALTER TABLE installations
    DROP COLUMN login_locked_until,
    DROP COLUMN login_locks,
    DROP COLUMN failed_logins;
