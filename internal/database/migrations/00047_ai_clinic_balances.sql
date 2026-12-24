-- AI gateway: an owner has a shared balance for all clinics, and one more for each clinic that was topped up on its own.
-- Owners buy top-ups with a payment that an administrator approves. The balance replaces every earlier limit.

-- +goose Up

-- Until now 'false' was what every owner had who was not allowed yet, so nobody is left out.
UPDATE ai_owner_settings SET ai_enabled = true WHERE NOT ai_enabled;

-- The balance limits what is spent. The daily cap becomes an emergency brake that is off until someone sets it.
UPDATE ai_settings SET daily_cost_cap_rials = NULL;

-- The clinic whose own balance the entry changes. NULL: the owner's shared balance. No FK, like clinic_id.
ALTER TABLE ai_ledger
    ADD COLUMN balance_clinic_id uuid,
    ADD CONSTRAINT ai_ledger_balance_clinic CHECK (
        balance_clinic_id IS NULL OR entry_type IN ('admin_credit', 'admin_debit', 'top_up'));

-- The clinic whose own balance pays the call. NULL: the owner's shared balance, as for all calls before this migration.
ALTER TABLE ai_provider_calls
    ADD COLUMN balance_clinic_id uuid,
    ADD CONSTRAINT ai_provider_calls_balance_clinic CHECK (balance_clinic_id = clinic_id);

-- Counters beside the ledger, like ai_owner_month_spend. clinic_id NULL = the shared balance.
CREATE TABLE ai_balances (
    owner_user_id   uuid          NOT NULL,   -- no FK
    clinic_id       uuid,                     -- no FK
    credited_rials  numeric(28,6) NOT NULL DEFAULT 0,   -- top-ups, credits, trial credit and paid statements, less debits
    charged_rials   numeric(28,6) NOT NULL DEFAULT 0,   -- all calls, with their corrections
    reserved_rials  numeric(28,6) NOT NULL DEFAULT 0,   -- worst case of calls in flight
    updated_at      timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT ai_balances_key UNIQUE NULLS NOT DISTINCT (owner_user_id, clinic_id),
    CONSTRAINT ai_balances_non_negative CHECK (reserved_rials >= 0),
    CONSTRAINT ai_balances_finite CHECK (greatest(credited_rials, charged_rials, reserved_rials) < 'Infinity')
);
-- What was charged and given so far belongs to the shared balance.
INSERT INTO ai_balances (owner_user_id, credited_rials, charged_rials, reserved_rials)
SELECT owner_user_id, sum(credited), sum(charged), sum(reserved) FROM (
    SELECT owner_user_id, 0 AS credited, charge_rials AS charged, reserved_charge_rials AS reserved FROM ai_owner_month_spend
    UNION ALL SELECT owner_user_id, -charge_rials, 0, 0 FROM ai_ledger WHERE entry_type IN ('admin_credit', 'admin_debit', 'top_up')
    UNION ALL SELECT owner_user_id, amount_rials, 0, 0 FROM ai_trial_credits
    UNION ALL SELECT owner_user_id, paid_amount_rials, 0, 0 FROM ai_statements WHERE status = 'paid') m
GROUP BY owner_user_id;

-- What an owner sees of it.
DROP VIEW ai_owner_balances;
CREATE VIEW ai_owner_balances AS
SELECT owner_user_id, clinic_id, credited_rials - charged_rials - reserved_rials AS balance_rials FROM ai_balances;

-- A payment buys a subscription or tops up an AI balance. The columns of the plan are empty for a top-up.
ALTER TABLE payments
    ADD COLUMN kind text NOT NULL DEFAULT 'subscription',
    ADD COLUMN ai_clinic_id uuid,                        -- the clinic's own balance; NULL: the shared one. No FK
    ADD COLUMN ai_clinic_name text NOT NULL DEFAULT '',  -- as it was when reported
    ALTER COLUMN plan_id DROP NOT NULL,
    DROP CONSTRAINT payments_mode,
    DROP CONSTRAINT payments_approved,
    ADD CONSTRAINT payments_kind CHECK (
        CASE kind WHEN 'subscription' THEN plan_id IS NOT NULL AND ai_clinic_id IS NULL AND ai_clinic_name = ''
                  WHEN 'ai_top_up' THEN plan_id IS NULL AND method <> 'free' AND amount_rials > 0
                  ELSE false END),
    ADD CONSTRAINT payments_mode CHECK (
        CASE kind WHEN 'subscription' THEN mode IN ('extend', 'upgrade_now') ELSE mode = '' END),
    ADD CONSTRAINT payments_approved CHECK (
        (status = 'approved' AND kind = 'subscription') = (subscription_id IS NOT NULL));
-- One payment of each kind may wait for an administrator.
DROP INDEX payments_one_pending_key;
CREATE UNIQUE INDEX payments_one_pending_key ON payments (user_id, kind) WHERE status = 'pending';

-- +goose Down

-- Fails while there are payments for top-ups. The balances of single clinics become part of the owner's one balance.
DROP INDEX payments_one_pending_key;
CREATE UNIQUE INDEX payments_one_pending_key ON payments (user_id) WHERE status = 'pending';
ALTER TABLE payments
    DROP CONSTRAINT payments_kind,
    DROP CONSTRAINT payments_mode,
    DROP CONSTRAINT payments_approved,
    ALTER COLUMN plan_id SET NOT NULL,
    DROP COLUMN kind,
    DROP COLUMN ai_clinic_id,
    DROP COLUMN ai_clinic_name,
    ADD CONSTRAINT payments_mode CHECK (mode IN ('extend', 'upgrade_now')),
    ADD CONSTRAINT payments_approved CHECK ((status = 'approved') = (subscription_id IS NOT NULL));
DROP VIEW ai_owner_balances;
CREATE VIEW ai_owner_balances AS
SELECT u.id AS owner_user_id,
       coalesce((SELECT c.amount_rials FROM ai_trial_credits c WHERE c.owner_user_id = u.id), 0)
       + coalesce((SELECT sum(s.paid_amount_rials) FROM ai_statements s WHERE s.owner_user_id = u.id AND s.status = 'paid'), 0)
       - coalesce((SELECT sum(l.charge_rials) FROM ai_ledger l WHERE l.owner_user_id = u.id
                   AND l.entry_type NOT IN ('charge', 'cost_correction')     -- as in ai_ledger_adjustments_idx
                   AND l.entry_type IN ('admin_credit', 'admin_debit', 'top_up')), 0)
       - coalesce((SELECT sum(m.charge_rials + m.reserved_charge_rials) FROM ai_owner_month_spend m
                   WHERE m.owner_user_id = u.id), 0) AS balance_rials
FROM users u;
DROP TABLE ai_balances;
ALTER TABLE ai_provider_calls DROP COLUMN balance_clinic_id;
ALTER TABLE ai_ledger DROP COLUMN balance_clinic_id;
