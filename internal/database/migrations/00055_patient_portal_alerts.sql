-- Medical alerts that patients record themselves in the patient portal
-- (PatientPortalService.SaveMedicalAlert in proto/dental/v1/patient_portal.proto). Such a
-- version has no recorder, clinic, installation or session user; one from a clinic always has
-- all four.

-- +goose Up

ALTER TABLE medical_alerts
    ALTER COLUMN recorded_by DROP NOT NULL,
    ALTER COLUMN clinic_id DROP NOT NULL,
    ALTER COLUMN installation_id DROP NOT NULL,
    ALTER COLUMN pushed_by DROP NOT NULL,
    ADD CONSTRAINT medical_alerts_source CHECK (num_nulls(recorded_by, clinic_id, installation_id, pushed_by) IN (0, 4));

-- +goose Down

-- Versions of patients cannot exist without a recorder.
DELETE FROM medical_alerts WHERE recorded_by IS NULL;

ALTER TABLE medical_alerts
    DROP CONSTRAINT medical_alerts_source,
    ALTER COLUMN pushed_by SET NOT NULL,
    ALTER COLUMN installation_id SET NOT NULL,
    ALTER COLUMN clinic_id SET NOT NULL,
    ALTER COLUMN recorded_by SET NOT NULL;
