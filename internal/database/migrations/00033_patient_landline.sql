-- Optional landline (fixed-line) phone of a patient, synced like the phone
-- (Patient.landline in proto/dental/v1/patient.proto). Empty when none was given.

-- +goose Up

ALTER TABLE patients ADD COLUMN landline text NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE patients DROP COLUMN landline;
