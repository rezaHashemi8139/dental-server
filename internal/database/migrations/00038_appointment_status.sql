-- Whether a patient's visit for an appointment was closed (Appointment.status in
-- proto/dental/v1/patient.proto). 'scheduled' until an installation marks it 'done'.
-- Existing appointments stay 'scheduled': nobody marked them. Installations that do
-- not know the status send none, and the server then keeps the one it has (sync.go).
--
-- The check is added NOT VALID (no scan under the ADD COLUMN lock) and validated in
-- 00039, which takes only a SHARE UPDATE EXCLUSIVE lock.

-- +goose Up

ALTER TABLE appointments ADD COLUMN status text NOT NULL DEFAULT 'scheduled';
ALTER TABLE appointments
    ADD CONSTRAINT appointments_status CHECK (status IN ('scheduled', 'done')) NOT VALID;

-- +goose Down

ALTER TABLE appointments DROP COLUMN status;
