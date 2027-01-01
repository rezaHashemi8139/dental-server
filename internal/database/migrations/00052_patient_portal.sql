-- Sessions of the patient portal (PatientPortalService in
-- proto/dental/v1/patient_portal.proto). A session belongs to the mobile number that was
-- logged in with, not to a patient: several patients can have the same number, and a
-- number that is changed on a patient stops showing them at once.

-- +goose Up

CREATE TABLE patient_sessions (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    -- SHA-256 of the session token; the token itself is only in the patient's browser.
    token_hash bytea       NOT NULL UNIQUE,
    -- 09xxxxxxxxx.
    mobile     text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT patient_sessions_token_hash_len CHECK (octet_length(token_hash) = 32),
    CONSTRAINT patient_sessions_mobile_format CHECK (mobile ~ '^09[0-9]{9}$')
);

-- The patients of a number.
CREATE INDEX patients_phone_idx ON patients (phone) WHERE phone <> '';

-- +goose Down

DROP INDEX patients_phone_idx;
DROP TABLE patient_sessions;
