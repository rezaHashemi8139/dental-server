-- AI gateway: every owner may use AI while the prepaid balance lasts. Top-ups are ledger entries like credits.
-- The next migration gives each clinic a balance of its own beside the one that an owner's clinics share.

-- +goose Up

-- An administrator now stops AI for single owners instead of allowing them one by one. Stored rows keep their value.
ALTER TABLE ai_owner_settings ALTER COLUMN ai_enabled SET DEFAULT true;

-- 'top_up': money the owner paid in advance. The reason says how it was paid.
ALTER TABLE ai_ledger
    DROP CONSTRAINT ai_ledger_entry_type,
    DROP CONSTRAINT ai_ledger_admin_entries,
    DROP CONSTRAINT ai_ledger_amounts,
    ADD CONSTRAINT ai_ledger_entry_type CHECK (entry_type IN (
        'charge', 'cost_correction', 'late_correction', 'admin_credit', 'admin_debit', 'carry_over', 'top_up')),
    ADD CONSTRAINT ai_ledger_admin_entries CHECK (
        (entry_type IN ('admin_credit', 'admin_debit', 'top_up')) = (created_by IS NOT NULL)
        AND (created_by IS NULL OR char_length(reason) BETWEEN 1 AND 500)
        AND char_length(reason) <= 500),
    ADD CONSTRAINT ai_ledger_amounts CHECK (
        CASE entry_type
            WHEN 'charge' THEN charge_rials >= 0
            WHEN 'admin_credit' THEN charge_rials < 0
            WHEN 'top_up' THEN charge_rials < 0
            WHEN 'admin_debit' THEN charge_rials > 0
            WHEN 'carry_over' THEN charge_rials <> 0
            ELSE true END
        AND (entry_type IN ('charge', 'cost_correction', 'late_correction')
             OR (charge_rials = round(charge_rials) AND provider_cost_rials = 0)));

-- What an owner can still use. The month counters hold every charge with its corrections, and the worst case of the calls
-- that are running. Amounts carried from month to month are left out: they are already in the month they come from.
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

-- +goose Down

-- Fails while there are top-ups: they are money, and no older version knows them.
DROP VIEW ai_owner_balances;
ALTER TABLE ai_ledger
    DROP CONSTRAINT ai_ledger_entry_type,
    DROP CONSTRAINT ai_ledger_admin_entries,
    DROP CONSTRAINT ai_ledger_amounts,
    ADD CONSTRAINT ai_ledger_entry_type CHECK (entry_type IN (
        'charge', 'cost_correction', 'late_correction', 'admin_credit', 'admin_debit', 'carry_over')),
    ADD CONSTRAINT ai_ledger_admin_entries CHECK (
        (entry_type IN ('admin_credit', 'admin_debit')) = (created_by IS NOT NULL)
        AND (created_by IS NULL OR char_length(reason) BETWEEN 1 AND 500)
        AND char_length(reason) <= 500),
    ADD CONSTRAINT ai_ledger_amounts CHECK (
        CASE entry_type
            WHEN 'charge' THEN charge_rials >= 0
            WHEN 'admin_credit' THEN charge_rials < 0
            WHEN 'admin_debit' THEN charge_rials > 0
            WHEN 'carry_over' THEN charge_rials <> 0
            ELSE true END
        AND (entry_type IN ('charge', 'cost_correction', 'late_correction')
             OR (charge_rials = round(charge_rials) AND provider_cost_rials = 0)));
ALTER TABLE ai_owner_settings ALTER COLUMN ai_enabled SET DEFAULT false;
