-- What the admin panel shows of appointments (AdminService.ListPatientAppointments).
--
-- Each appointment now keeps the installation (computer) it was booked on, set when
-- the server first receives it, like treatments (see 00025): the computer name is
-- kept as it was then, so it stays readable after the installation is renamed or
-- deleted. Appointments stored before this have none ('' / NULL).
--
-- Every look of an administrator at a patient's appointments is logged, kept apart
-- from the other admin view logs so each log says what was seen.

-- +goose Up

ALTER TABLE appointments
    ADD COLUMN recorded_installation_id   uuid REFERENCES installations (id) ON DELETE SET NULL,
    ADD COLUMN recorded_installation_name text NOT NULL DEFAULT '';

CREATE TABLE admin_appointment_views (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    patient_id uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    admin_id   uuid        NOT NULL REFERENCES admins (id) ON DELETE CASCADE,
    viewed_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX admin_appointment_views_patient_id_idx ON admin_appointment_views (patient_id, viewed_at DESC);

-- +goose Down

DROP TABLE admin_appointment_views;

ALTER TABLE appointments
    DROP COLUMN recorded_installation_name,
    DROP COLUMN recorded_installation_id;
