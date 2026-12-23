-- Validates the check added NOT VALID in 00038, without blocking reads or writes.

-- +goose Up

ALTER TABLE appointments VALIDATE CONSTRAINT appointments_status;

-- +goose Down

-- Nothing: 00038's Down drops the column and its check.
