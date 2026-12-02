-- Doctors, and who recorded each treatment on which installation.
--
-- users.is_doctor marks the accounts that may perform treatments: when recording
-- one, the desktop app offers only doctors as Treatment.performed_by. It belongs to
-- the account, like the birth date, so every clinic sees the same flag.
--
-- A treatment now keeps three people and places apart: who performed it
-- (performed_by), who recorded it (recorded_by: the account logged in on the
-- installation, offline too) and the installation (computer) it was recorded on.
-- Who recorded it and where are set once, when the server first receives the
-- treatment, and never change after; updated_by stays the session that sent the
-- latest change. The installation's computer name is kept as it was then, so it
-- stays readable after the installation is renamed or deleted.
-- Treatments stored before this have none of them (NULL / '').

-- +goose Up

ALTER TABLE users ADD COLUMN is_doctor boolean NOT NULL DEFAULT false;

ALTER TABLE treatments
    ADD COLUMN recorded_by                uuid REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN recorded_installation_id   uuid REFERENCES installations (id) ON DELETE SET NULL,
    ADD COLUMN recorded_installation_name text NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE treatments
    DROP COLUMN recorded_installation_name,
    DROP COLUMN recorded_installation_id,
    DROP COLUMN recorded_by;

ALTER TABLE users DROP COLUMN is_doctor;
