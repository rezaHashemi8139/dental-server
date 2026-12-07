-- Optional father's name of a patient, synced like the other details
-- (Patient.father_name in proto/dental/v1/patient.proto). Empty when none was given.

-- +goose Up

ALTER TABLE patients ADD COLUMN father_name text NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE patients DROP COLUMN father_name;
