-- AI gateway: the request id of credits and debits, so that a repeated request is booked once (SEC-044, N-3).

-- +goose Up

-- The administrator's request, so that a repeat books nothing. Rows from before this migration have none, and nothing
-- true could be filled in: NOT VALID exempts exactly them. Never VALIDATE these two constraints.
ALTER TABLE ai_ledger
    ADD COLUMN request_id uuid,
    ADD CONSTRAINT ai_ledger_request CHECK ((request_id IS NOT NULL) = (created_by IS NOT NULL)) NOT VALID;
CREATE UNIQUE INDEX ai_ledger_request_id_key ON ai_ledger (request_id) WHERE request_id IS NOT NULL;

ALTER TABLE ai_trial_credits
    ADD COLUMN request_id uuid,
    ADD CONSTRAINT ai_trial_credits_request CHECK (request_id IS NOT NULL) NOT VALID;
CREATE UNIQUE INDEX ai_trial_credits_request_id_key ON ai_trial_credits (request_id) WHERE request_id IS NOT NULL;

-- The dashboard's "daily cap reached" alert (DBA-029).
CREATE INDEX ai_turns_daily_cap_idx ON ai_turns (created_at) WHERE failure_reason = 'ai_daily_cap_reached';

-- +goose Down

DROP INDEX ai_turns_daily_cap_idx;
ALTER TABLE ai_trial_credits DROP COLUMN request_id;   -- with its index and check
ALTER TABLE ai_ledger DROP COLUMN request_id;
