-- Every look of an administrator at a patient's treatments (AdminService.ListPatientTreatments),
-- kept apart from admin_patient_views (their medical alerts) so each log says what was seen.

-- +goose Up

CREATE TABLE admin_treatment_views (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    patient_id uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    admin_id   uuid        NOT NULL REFERENCES admins (id) ON DELETE CASCADE,
    viewed_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX admin_treatment_views_patient_id_idx ON admin_treatment_views (patient_id, viewed_at DESC);

-- +goose Down

DROP TABLE admin_treatment_views;
