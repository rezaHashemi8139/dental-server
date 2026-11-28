-- Medical alerts of patients: what a doctor must know before treating them
-- (allergies, important medications, conditions, notes). See MedicalAlert in
-- proto/dental/v1/patient.proto.
--
-- Each row is one version and is never changed: editing an alert adds a version
-- with the same entry_id, removing it adds a version with removed = true. Every row
-- keeps who recorded it, when, and from which clinic and installation (computer).
-- Those are kept as plain ids plus the names at the time the server received the
-- version, without foreign keys, so the history stays complete even after an
-- account, clinic or installation is deleted. Only deleting the patient deletes it.

-- +goose Up

CREATE TABLE medical_alerts (
    -- This version: random, chosen by the installation that recorded it.
    id                uuid        PRIMARY KEY,
    -- The alert: the id of its first version.
    entry_id          uuid        NOT NULL,
    -- The version this one edits; NULL for the first version.
    replaces_id       uuid,
    patient_id        uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    -- 'allergy', 'medication', 'condition' or 'note'.
    category          text        NOT NULL,
    -- 'info', 'warning' or 'critical'.
    severity          text        NOT NULL,
    title             text        NOT NULL,
    details           text        NOT NULL DEFAULT '',
    -- This version removes the alert.
    removed           boolean     NOT NULL DEFAULT false,
    -- On the client's clock, never later than the server's.
    recorded_at       timestamptz NOT NULL,
    -- The account logged in on the installation when it was recorded (offline too).
    recorded_by       uuid        NOT NULL,
    recorded_by_name  text        NOT NULL DEFAULT '',
    recorded_by_username text     NOT NULL DEFAULT '',
    -- The clinic, installation and session user that sent it to the server.
    clinic_id         uuid        NOT NULL,
    clinic_name       text        NOT NULL DEFAULT '',
    installation_id   uuid        NOT NULL,
    installation_name text        NOT NULL DEFAULT '',
    pushed_by         uuid        NOT NULL,
    revision          bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    -- When the server received it.
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT medical_alerts_category CHECK (category IN ('allergy', 'medication', 'condition', 'note')),
    CONSTRAINT medical_alerts_severity CHECK (severity IN ('info', 'warning', 'critical')),
    CONSTRAINT medical_alerts_title_length CHECK (char_length(title) BETWEEN 1 AND 200),
    CONSTRAINT medical_alerts_details_length CHECK (char_length(details) <= 2000),
    CONSTRAINT medical_alerts_first_version CHECK ((entry_id = id) = (replaces_id IS NULL)),
    CONSTRAINT medical_alerts_replaces_itself CHECK (replaces_id <> id)
);
CREATE INDEX medical_alerts_patient_id_idx ON medical_alerts (patient_id, recorded_at DESC);
CREATE INDEX medical_alerts_entry_id_idx ON medical_alerts (entry_id);
-- The current version of an alert is the one no other version replaces.
CREATE INDEX medical_alerts_replaces_id_idx ON medical_alerts (replaces_id);
CREATE INDEX medical_alerts_revision_idx ON medical_alerts (revision);

-- Every look of an administrator at a patient's medical alerts (AdminService.GetPatient).
CREATE TABLE admin_patient_views (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    patient_id uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    admin_id   uuid        NOT NULL REFERENCES admins (id) ON DELETE CASCADE,
    viewed_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX admin_patient_views_patient_id_idx ON admin_patient_views (patient_id, viewed_at DESC);

-- +goose Down

DROP TABLE admin_patient_views;
DROP TABLE medical_alerts;
