-- A shared directory of suppliers (labs, material sellers...) that clinics find
-- and reuse (SupplierService in proto/dental/v1/supplier.proto), synced like
-- patients (SyncService). Expenses, invoices and payments to suppliers are never
-- stored here: they stay in each installation's local database.
--
-- Suppliers are unique by mobile, by landline, and by name in a city among those
-- that have neither (see SupplierService). The indexes below are the database's
-- guard; Push also rejects a supplier without a phone that has the name and city of
-- one with a phone, which an index cannot express (internal/service/supplier.go).

-- +goose Up

CREATE TABLE suppliers (
    -- Random, chosen by the installation that created it.
    id          uuid        PRIMARY KEY,
    -- 'individual', 'company' or 'workshop'.
    kind        text        NOT NULL,
    name        text        NOT NULL,
    -- The name as compared for uniqueness and search, set by the server
    -- (supplierNameKey in internal/service/supplier.go).
    name_key    text        NOT NULL,
    -- '' or "09" and 9 more digits.
    mobile      text        NOT NULL DEFAULT '',
    -- '' or 11 digits with the area code, e.g. "02188001122".
    landline    text        NOT NULL DEFAULT '',
    address     text        NOT NULL DEFAULT '',
    -- Where it is, as for clinics; NULL when not given.
    province_id smallint,
    city_id     integer,
    -- Who sent it first, from which clinic.
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_in  uuid        REFERENCES clinics (id) ON DELETE SET NULL,
    -- When the details were last changed, on the client's clock (never later than
    -- the server's): the latest change wins.
    updated_at  timestamptz NOT NULL,
    -- Who sent the latest change, from which clinic.
    updated_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_in  uuid        REFERENCES clinics (id) ON DELETE SET NULL,
    revision    bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT suppliers_kind CHECK (kind IN ('individual', 'company', 'workshop')),
    CONSTRAINT suppliers_name_key CHECK (name_key <> ''),
    CONSTRAINT suppliers_mobile_format CHECK (mobile ~ '^(09[0-9]{9})?$'),
    CONSTRAINT suppliers_landline_format CHECK (landline ~ '^(0[1-8][0-9]{9})?$'),
    CONSTRAINT suppliers_city FOREIGN KEY (city_id, province_id) REFERENCES cities (id, province_id),
    CONSTRAINT suppliers_city_with_province CHECK ((city_id IS NULL) = (province_id IS NULL))
);
CREATE UNIQUE INDEX suppliers_mobile_key ON suppliers (mobile) WHERE mobile <> '';
CREATE UNIQUE INDEX suppliers_landline_key ON suppliers (landline) WHERE landline <> '';
CREATE UNIQUE INDEX suppliers_name_without_phone_key ON suppliers (name_key, coalesce(city_id, 0))
    WHERE mobile = '' AND landline = '';
CREATE INDEX suppliers_name_key_idx ON suppliers (name_key);
CREATE INDEX suppliers_revision_idx ON suppliers (revision);

-- Which clinics a supplier is synced to: every clinic that sent it. Only these
-- clinics may change it.
CREATE TABLE clinic_suppliers (
    clinic_id   uuid        NOT NULL REFERENCES clinics (id) ON DELETE CASCADE,
    supplier_id uuid        NOT NULL REFERENCES suppliers (id) ON DELETE CASCADE,
    -- Set when the link is made: the clinic must then receive the supplier even if
    -- the supplier's own revision is older than what it already pulled.
    revision    bigint      NOT NULL DEFAULT nextval('sync_revision_seq'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (clinic_id, supplier_id)
);
CREATE INDEX clinic_suppliers_supplier_id_idx ON clinic_suppliers (supplier_id);
CREATE INDEX clinic_suppliers_revision_idx ON clinic_suppliers (clinic_id, revision);

-- +goose Down
DROP TABLE clinic_suppliers;
DROP TABLE suppliers;
