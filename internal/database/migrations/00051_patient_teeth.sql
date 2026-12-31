-- The current state of each permanent tooth of a patient (the teeth profile), synced
-- like the patient's own details and shared by the same clinics (clinic_patients). See
-- PatientTooth in proto/dental/v1/patient.proto.
--
-- One row per patient and tooth, holding only the latest state: no versions and no
-- tombstones. A tooth that was never recorded has no row; resetting one is an ordinary
-- change back to the default values.

-- +goose Up

CREATE TABLE patient_teeth (
    -- Derived from the patient and the number by the clients (see PatientTooth.id), so
    -- every installation gives the same tooth the same id, even offline.
    id          uuid        PRIMARY KEY,
    patient_id  uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    -- FDI number, permanent teeth only.
    number      integer     NOT NULL,
    -- 'present', 'implant', 'missing' (extracted or lost) or 'absent' (never erupted).
    status      text        NOT NULL,
    caries      boolean     NOT NULL DEFAULT false,
    filled      boolean     NOT NULL DEFAULT false,
    root_canal  boolean     NOT NULL DEFAULT false,
    crown       boolean     NOT NULL DEFAULT false,
    -- Degrees, positive towards the midline.
    mesial_tilt integer     NOT NULL DEFAULT 0,
    -- Degrees, positive towards the cheek or lip.
    buccal_tilt integer     NOT NULL DEFAULT 0,
    -- Tenths of a millimetre in the bone.
    depth       integer     NOT NULL DEFAULT 0,
    notes       text        NOT NULL DEFAULT '',
    -- Same rule as patients.updated_at.
    updated_at  timestamptz NOT NULL,
    -- Who sent the latest change, from which clinic.
    updated_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_in  uuid        REFERENCES clinics (id) ON DELETE SET NULL,
    revision    bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT patient_teeth_number CHECK (number BETWEEN 11 AND 48 AND number % 10 BETWEEN 1 AND 8),
    CONSTRAINT patient_teeth_status CHECK (status IN ('present', 'implant', 'missing', 'absent')),
    CONSTRAINT patient_teeth_mesial_tilt CHECK (mesial_tilt BETWEEN -90 AND 90),
    CONSTRAINT patient_teeth_buccal_tilt CHECK (buccal_tilt BETWEEN -45 AND 45),
    CONSTRAINT patient_teeth_depth CHECK (depth BETWEEN 0 AND 140),
    CONSTRAINT patient_teeth_notes_length CHECK (char_length(notes) <= 1000)
);
-- Also finds the teeth of a patient just linked to a clinic.
CREATE UNIQUE INDEX patient_teeth_patient_number_key ON patient_teeth (patient_id, number);
CREATE INDEX patient_teeth_revision_idx ON patient_teeth (revision);

-- +goose Down

DROP TABLE patient_teeth;
