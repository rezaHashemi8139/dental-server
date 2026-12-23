-- AI gateway: spending counters for the owner budget and the daily cap (AC-31..34), and the spend check (AC-124).

-- +goose Up

CREATE TABLE ai_owner_month_spend (
    owner_user_id          uuid          NOT NULL,   -- no FK
    period_start           timestamptz   NOT NULL,   -- first day of the Persian month, Tehran midnight
    reserved_charge_rials  numeric(28,6) NOT NULL DEFAULT 0,   -- worst case of calls in flight
    charge_rials           numeric(28,6) NOT NULL DEFAULT 0,   -- month to date
    cost_rials             numeric(28,6) NOT NULL DEFAULT 0,   -- admin only
    calls                  integer       NOT NULL DEFAULT 0,
    updated_at             timestamptz   NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_user_id, period_start),
    CONSTRAINT ai_owner_month_spend_non_negative CHECK (reserved_charge_rials >= 0 AND calls >= 0),
    CONSTRAINT ai_owner_month_spend_finite CHECK (
        greatest(reserved_charge_rials, charge_rials, cost_rials) < 'Infinity')
);

CREATE TABLE ai_daily_spend (
    day                  date          PRIMARY KEY,   -- Tehran date
    reserved_cost_rials  numeric(28,6) NOT NULL DEFAULT 0,
    cost_rials           numeric(28,6) NOT NULL DEFAULT 0,
    calls                integer       NOT NULL DEFAULT 0,
    updated_at           timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT ai_daily_spend_non_negative CHECK (reserved_cost_rials >= 0 AND calls >= 0),
    CONSTRAINT ai_daily_spend_finite CHECK (greatest(reserved_cost_rials, cost_rials) < 'Infinity')
);

-- One row per spend check. Rials (AvalAI toman x 10). No AvalAI rate, body, key part or address.
-- The balance is read first and judged even when the transaction list fails (C-1a).
CREATE TABLE ai_spend_checks (
    id                     uuid          PRIMARY KEY DEFAULT uuidv7(),
    checked_at             timestamptz   NOT NULL DEFAULT now(),   -- when the balance was read
    outcome                text          NOT NULL,
    run_by                 text          NOT NULL,
    run_by_id              uuid,                     -- admin, no FK
    -- Balance. NULL = could not be read (error_category).
    balance_rials          numeric(28,6),
    balance_usd            numeric(28,12),
    balance_drop_rials     numeric(28,6),            -- negative after a top-up; NULL on the first check
    recorded_cost_rials    numeric(28,6),            -- our calls completed between the two balance reads
    error_category         text,
    -- Transactions from window_from (included) to window_to (excluded). NULL = not compared (list_error); the next
    -- check then starts at the last window_to that is set, so nothing is skipped.
    window_from            timestamptz,
    window_to              timestamptz,              -- checked_at - 120 s (K-18)
    list_error             text,
    foreign_transactions   integer       NOT NULL DEFAULT 0,
    foreign_cost_rials     numeric(28,6) NOT NULL DEFAULT 0,
    -- What is judged: this check, and the last 24 hours since AI was last switched on (C-1b).
    unexplained_rials      numeric(28,6) NOT NULL DEFAULT 0,
    unexplained_24h_rials  numeric(28,6) NOT NULL DEFAULT 0,
    -- Thresholds at that moment, so a trip can be explained after they change.
    margin_rials           bigint,
    balance_floor_rials    bigint,
    trip_rials             bigint,
    trip_reason            text,
    alerts                 text[]        NOT NULL DEFAULT '{}',
    CONSTRAINT ai_spend_checks_outcome CHECK (outcome IN ('ok', 'alert', 'tripped', 'failed')),
    CONSTRAINT ai_spend_checks_run_by CHECK (
        run_by IN ('admin', 'system') AND (run_by = 'admin') = (run_by_id IS NOT NULL)),
    CONSTRAINT ai_spend_checks_errors CHECK (
        error_category IN ('unavailable', 'rate_limited', 'refused')
        AND list_error IN ('unavailable', 'rate_limited', 'refused')),
    CONSTRAINT ai_spend_checks_balance CHECK (
        (balance_rials IS NULL) = (error_category IS NOT NULL)
        AND (outcome <> 'failed' OR balance_rials IS NULL)
        AND (outcome NOT IN ('ok', 'alert') OR balance_rials IS NOT NULL)),
    CONSTRAINT ai_spend_checks_window CHECK (
        (window_to IS NULL) = (error_category IS NOT NULL OR list_error IS NOT NULL)
        AND (window_from IS NULL OR window_from <= window_to)),
    CONSTRAINT ai_spend_checks_alerts CHECK (alerts <@ ARRAY['balance_low', 'spend_unexplained',
        'foreign_transaction', 'list_failed', 'list_capped', 'kill_switch_tripped']),
    -- A trip has a reason, and the row proves it. 'blocked' = the 4th check in a row that AvalAI refused.
    CONSTRAINT ai_spend_checks_tripped CHECK (
        (outcome = 'tripped') = (trip_reason IS NOT NULL)
        AND (outcome = 'tripped') = ('kill_switch_tripped' = ANY (alerts))
        AND CASE trip_reason
            WHEN 'window' THEN trip_rials IS NOT NULL AND unexplained_rials > trip_rials
            WHEN 'day' THEN trip_rials IS NOT NULL AND unexplained_24h_rials > trip_rials
            WHEN 'blocked' THEN coalesce(error_category, list_error) IS NOT NULL
                AND coalesce(error_category, '') <> 'unavailable' AND coalesce(list_error, '') <> 'unavailable'
            ELSE trip_reason IS NULL END),
    CONSTRAINT ai_spend_checks_amounts CHECK (
        foreign_transactions >= 0 AND foreign_cost_rials >= 0 AND unexplained_rials >= 0
        AND unexplained_24h_rials >= 0),
    CONSTRAINT ai_spend_checks_finite CHECK (
        greatest(balance_rials, balance_usd, balance_drop_rials, recorded_cost_rials, foreign_cost_rials,
                 unexplained_rials, unexplained_24h_rials) < 'Infinity')
);
CREATE INDEX ai_spend_checks_checked_at_idx ON ai_spend_checks (checked_at);          -- Q16
CREATE TRIGGER ai_spend_checks_append_only BEFORE UPDATE OR DELETE ON ai_spend_checks
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- +goose Down

DROP TABLE ai_spend_checks;
DROP TABLE ai_daily_spend;
DROP TABLE ai_owner_month_spend;
