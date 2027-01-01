-- What a treatment of each type leaves on the teeth it names (ToothEffect in
-- proto/dental/v1/patient.proto), set by the administrators in the admin panel.

-- +goose Up
ALTER TABLE treatment_types
    -- '' for none.
    ADD COLUMN tooth_effect text NOT NULL DEFAULT '',
    ADD CONSTRAINT treatment_types_tooth_effect
        CHECK (tooth_effect IN ('', 'filling', 'root_canal', 'crown', 'extraction', 'implant'));

-- +goose Down
ALTER TABLE treatment_types DROP COLUMN tooth_effect;
