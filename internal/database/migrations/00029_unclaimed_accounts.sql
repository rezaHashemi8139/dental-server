-- Accounts a clinic creates without credentials, claimed by their person at sign-up.
--
-- Any clinic member may create an account for someone (MemberService.CreateUser):
-- it has no username and no password, so it cannot log in. The clinic is given a
-- one-time claim code; the person signs up with their identification code and that
-- claim code (AuthService.SignUp), which sets the username and password on the same
-- account, so its memberships, doctor flag and birth date stay. Only a hash of the
-- claim code is kept (like passwords), and it is cleared once the account is claimed.

-- +goose Up

ALTER TABLE users
    ALTER COLUMN username DROP NOT NULL,
    ALTER COLUMN password_hash DROP NOT NULL,
    ADD COLUMN claim_code_hash text,
    ADD CONSTRAINT users_credentials CHECK ((username IS NULL) = (password_hash IS NULL)),
    -- Only an account without credentials can be claimed.
    ADD CONSTRAINT users_claim_code CHECK (claim_code_hash IS NULL OR username IS NULL);

-- +goose Down

-- Accounts nobody claimed cannot exist without credentials.
DELETE FROM users WHERE username IS NULL;

ALTER TABLE users
    DROP CONSTRAINT users_claim_code,
    DROP CONSTRAINT users_credentials,
    DROP COLUMN claim_code_hash,
    ALTER COLUMN password_hash SET NOT NULL,
    ALTER COLUMN username SET NOT NULL;
