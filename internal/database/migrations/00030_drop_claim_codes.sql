-- Accounts a clinic creates are registered at sign-up without a claim code.
--
-- An account a clinic creates (MemberService.CreateUser) still has no username and
-- no password, as if its person had not signed up. When the person signs up with
-- the same identification code (AuthService.SignUp), that account gets the username
-- and password, so its memberships, doctor flag and birth date stay. No claim code
-- is asked for any more, so its hash is dropped.

-- +goose Up

ALTER TABLE users
    DROP CONSTRAINT users_claim_code,
    DROP COLUMN claim_code_hash;

-- +goose Down

ALTER TABLE users
    ADD COLUMN claim_code_hash text,
    ADD CONSTRAINT users_claim_code CHECK (claim_code_hash IS NULL OR username IS NULL);
