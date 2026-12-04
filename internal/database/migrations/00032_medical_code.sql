-- Medical council code of an account (users.medical_code).
--
-- An account may only become a doctor (users.is_doctor) with a medical council code
-- on file: the server checks this wherever is_doctor is set to true. Doctors from
-- before this have no code and stay doctors, so there is no CHECK constraint; they
-- need one the next time anyone marks them as a doctor.
--
-- A code belongs to one account: unique among accounts that have one, ignoring case,
-- like clinic license numbers. NULL when none is on file. Turning is_doctor off keeps
-- the code.

-- +goose Up

ALTER TABLE users ADD COLUMN medical_code text;
CREATE UNIQUE INDEX users_medical_code_key ON users (lower(medical_code));

-- +goose Down

DROP INDEX users_medical_code_key;
ALTER TABLE users DROP COLUMN medical_code;
