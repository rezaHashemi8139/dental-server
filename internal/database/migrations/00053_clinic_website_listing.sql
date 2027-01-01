-- The owner's consent to show the clinic on the public website
-- (InstallationService.SetWebsiteListing in proto/dental/v1/installation.proto).

-- +goose Up
ALTER TABLE clinics
    -- NULL: not shown. Every clinic starts like that, also the ones registered before.
    ADD COLUMN website_listed_at timestamptz,
    -- Who agreed. NULL also if it was switched on in the database, without the owner.
    ADD COLUMN website_listed_by uuid REFERENCES users (id) ON DELETE SET NULL,
    ADD CONSTRAINT clinics_website_listed_by CHECK (website_listed_by IS NULL OR website_listed_at IS NOT NULL);

-- +goose Down
ALTER TABLE clinics DROP COLUMN website_listed_by, DROP COLUMN website_listed_at;
