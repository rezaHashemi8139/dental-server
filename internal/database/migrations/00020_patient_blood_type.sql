-- Optional blood type of a patient, synced like the gender (Patient.blood_type in
-- proto/dental/v1/patient.proto). Empty when unknown.

-- +goose Up

ALTER TABLE patients
    ADD COLUMN blood_type text NOT NULL DEFAULT '',
    ADD CONSTRAINT patients_blood_type CHECK (blood_type IN ('', 'A+', 'A-', 'B+', 'B-', 'AB+', 'AB-', 'O+', 'O-'));

-- +goose Down

ALTER TABLE patients DROP COLUMN blood_type;
