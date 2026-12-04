-- A clinic can stop using a supplier (Supplier.deleted_at in proto/dental/v1/supplier.proto):
-- its link is kept as a tombstone, so every installation of the clinic learns about
-- it. The supplier itself stays for the other clinics.

-- +goose Up

-- When the clinic stopped using the supplier, on the client's clock (never later
-- than the server's); NULL while it uses it. Only a linked clinic (NULL here) may
-- change the supplier.
ALTER TABLE clinic_suppliers ADD COLUMN deleted_at timestamptz;

-- +goose Down

ALTER TABLE clinic_suppliers DROP COLUMN deleted_at;
