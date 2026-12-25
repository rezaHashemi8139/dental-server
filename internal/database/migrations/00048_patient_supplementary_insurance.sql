-- Optional name of a patient's supplementary insurance, synced like the other details
-- (Patient.supplementary_insurance in proto/dental/v1/patient.proto). Empty when none was given.

-- +goose Up

ALTER TABLE patients ADD COLUMN supplementary_insurance text NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE patients DROP COLUMN supplementary_insurance;
