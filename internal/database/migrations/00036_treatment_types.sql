-- Treatment types: the list of kinds of treatment that the administrators keep in
-- the admin panel (AdminService.CreateTreatmentType), the same for every clinic.
-- Installations keep a copy, kept up to date by SyncService.Pull (TreatmentType in
-- proto/dental/v1/patient.proto). Every treatment names one; treatments recorded
-- before this migration have none.

-- +goose Up

CREATE TABLE treatment_types (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    name       text        NOT NULL,
    -- The name as compared for uniqueness, set by the server (supplierNameKey in
    -- internal/service/supplier.go).
    name_key   text        NOT NULL,
    -- Inactive types are no longer offered for new treatments; they are never deleted,
    -- as treatments refer to them.
    active     boolean     NOT NULL DEFAULT true,
    created_by uuid        REFERENCES admins (id) ON DELETE SET NULL,
    updated_by uuid        REFERENCES admins (id) ON DELETE SET NULL,
    -- Taken from the same sequence as the synced records, so that installations get
    -- every change with SyncService.Pull.
    revision   bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT treatment_types_name_key_not_empty CHECK (name_key <> '')
);
CREATE UNIQUE INDEX treatment_types_name_key_key ON treatment_types (name_key);
CREATE INDEX treatment_types_revision_idx ON treatment_types (revision);

-- NULL only on treatments recorded before treatment types existed.
ALTER TABLE treatments ADD COLUMN treatment_type_id uuid REFERENCES treatment_types (id);
CREATE INDEX treatments_treatment_type_id_idx ON treatments (treatment_type_id);

-- +goose Down

ALTER TABLE treatments DROP COLUMN treatment_type_id;
DROP TABLE treatment_types;
