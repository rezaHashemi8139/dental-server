-- Appointments, synced from the installations (SyncService) like treatments.
--
-- An appointment belongs to the clinic that booked it: only its installations
-- receive or change it, and other clinics never see it. It is kept simple: the
-- patient, when, and optionally the doctor. Who booked it (recorded_by) is set
-- once, when the server first receives it, and never changes after; updated_by
-- stays the session that sent the latest change.

-- +goose Up

CREATE TABLE appointments (
    -- Random, chosen by the installation that booked it.
    id           uuid        PRIMARY KEY,
    patient_id   uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    -- The clinic that booked it: only its installations receive or change it.
    clinic_id    uuid        NOT NULL REFERENCES clinics (id) ON DELETE CASCADE,
    -- The doctor the visit is with; need not be a member of the clinic.
    doctor_id    uuid        REFERENCES users (id) ON DELETE SET NULL,
    scheduled_at timestamptz NOT NULL,
    -- Same rule as patients.updated_at.
    updated_at   timestamptz NOT NULL,
    -- Kept as a tombstone, so every installation of the clinic learns about the cancellation.
    deleted_at   timestamptz,
    -- Who booked it: the account logged in on the installation, offline too.
    recorded_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    -- Who sent the latest change.
    updated_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    revision     bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX appointments_revision_idx ON appointments (clinic_id, revision);
CREATE INDEX appointments_patient_id_idx ON appointments (patient_id);

-- +goose Down

DROP TABLE appointments;
