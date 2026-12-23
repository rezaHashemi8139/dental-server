-- AI gateway: monthly usage statements, the append-only ledger, statement lines, trial credit, overdue-stop lifts
-- and the only views the owner RPCs may read (AC-37, 84, 90..98, 127, 128).

-- +goose Up

-- One live statement per owner and Persian month. Created with the month's first ledger entry. Totals of a draft or
-- provisional statement are the live sum of its entries and are not stored.
CREATE TABLE ai_statements (
    id                        uuid          PRIMARY KEY DEFAULT uuidv7(),
    owner_user_id             uuid          NOT NULL,   -- no FK
    owner_full_name           text          NOT NULL,   -- snapshots, taken at creation and again at finalization
    owner_username            text          NOT NULL,
    jalali_year               smallint      NOT NULL,
    jalali_month              smallint      NOT NULL,
    period_start              timestamptz   NOT NULL,
    period_end                timestamptz   NOT NULL,
    status                    text          NOT NULL,
    replaces_statement_id     uuid          REFERENCES ai_statements (id),
    -- Set once, at finalization.
    number                    bigint,
    charges_rials             numeric(28,6),            -- entries 'charge' + 'cost_correction'
    adjustments_rials         numeric(28,6),            -- the other entries
    trial_credit_rials        bigint,                   -- used on this statement
    total_due_rials           bigint,
    carried_to_next_rials     bigint,                   -- AC-127; > 0 only when carried over
    unused_credit_rials       bigint,                   -- credits above the charges (K-13)
    provider_cost_rials       numeric(28,6),            -- admin only
    exact_lines               integer,                  -- admin only, like the next five
    estimated_lines           integer,
    pending_lines             integer,
    held_lines                integer,
    failed_lines              integer,
    finalized_with_estimates  boolean       NOT NULL DEFAULT false,
    finalized_at              timestamptz,
    finalized_by              uuid,
    paid_amount_rials         bigint,
    paid_at                   timestamptz,              -- date of the payment, given by the admin
    payment_reference         text,
    paid_by                   uuid,
    void_reason               text,
    voided_at                 timestamptz,
    voided_by                 uuid,
    created_at                timestamptz   NOT NULL DEFAULT now(),
    updated_at                timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT ai_statements_number_key UNIQUE (number),
    CONSTRAINT ai_statements_id_owner_key UNIQUE (id, owner_user_id),     -- target of the owner-checked FKs below
    CONSTRAINT ai_statements_replaces_key UNIQUE (replaces_statement_id), -- one replacement per voided statement
    CONSTRAINT ai_statements_month CHECK (
        jalali_month BETWEEN 1 AND 12 AND jalali_year BETWEEN 1400 AND 1500),
    CONSTRAINT ai_statements_period CHECK (
        period_end - period_start BETWEEN interval '28 days' AND interval '32 days'),
    CONSTRAINT ai_statements_names_length CHECK (
        char_length(owner_full_name) <= 255 AND char_length(owner_username) <= 255),
    CONSTRAINT ai_statements_status CHECK (
        status IN ('draft', 'provisional', 'finalized', 'paid', 'void', 'carried_over')),
    CONSTRAINT ai_statements_finalized_fields CHECK (
        num_nonnulls(number, charges_rials, adjustments_rials, trial_credit_rials, total_due_rials,
                     carried_to_next_rials, unused_credit_rials, provider_cost_rials, exact_lines, estimated_lines,
                     pending_lines, held_lines, failed_lines, finalized_at, finalized_by)
        = CASE WHEN status IN ('draft', 'provisional') THEN 0 ELSE 15 END),
    CONSTRAINT ai_statements_amounts CHECK (
        coalesce(total_due_rials, 0) >= 0 AND coalesce(trial_credit_rials, 0) >= 0
        AND coalesce(unused_credit_rials, 0) >= 0
        AND (coalesce(carried_to_next_rials, 0) > 0) = (status = 'carried_over')
        AND (status <> 'carried_over' OR total_due_rials = 0)),
    CONSTRAINT ai_statements_paid_fields CHECK (
        num_nonnulls(paid_amount_rials, paid_at, payment_reference, paid_by)
            = CASE WHEN status = 'paid' THEN 4 ELSE 0 END
        AND (status <> 'paid' OR paid_amount_rials = total_due_rials)     -- full payment only (AC-94)
        AND char_length(payment_reference) BETWEEN 1 AND 100),
    CONSTRAINT ai_statements_void_fields CHECK (
        num_nonnulls(void_reason, voided_at, voided_by) = CASE WHEN status = 'void' THEN 3 ELSE 0 END
        AND char_length(void_reason) BETWEEN 1 AND 500)
);
CREATE SEQUENCE ai_statement_number_seq;   -- gaps are possible
CREATE UNIQUE INDEX ai_statements_owner_month_key ON ai_statements (owner_user_id, period_start)
    WHERE status <> 'void';                                                                 -- Q19, AC-90
CREATE INDEX ai_statements_owner_user_id_period_start_idx ON ai_statements (owner_user_id, period_start);   -- Q26
CREATE INDEX ai_statements_period_status_idx ON ai_statements (period_start, status);       -- Q20
CREATE INDEX ai_statements_unpaid_idx ON ai_statements (owner_user_id, finalized_at)
    WHERE status = 'finalized' AND total_due_rials > 0;                                     -- Q8, K-12

-- Insert-only. An entry is on the statement of its owner and period_start (the billing month). It is never updated:
-- not by finalization, voiding or retention. turn_id and provider_call_id have no FK for that reason.
CREATE TABLE ai_ledger (
    id                   uuid          PRIMARY KEY DEFAULT uuidv7(),
    owner_user_id        uuid          NOT NULL,
    period_start         timestamptz   NOT NULL,
    entry_type           text          NOT NULL,
    charge_rials         numeric(28,6) NOT NULL,             -- signed: + the owner owes more
    provider_cost_rials  numeric(28,6) NOT NULL DEFAULT 0,   -- admin only
    -- Call entries.
    provider_call_id     uuid,
    turn_id              uuid,
    subscription_id      uuid,
    clinic_id            uuid,
    installation_id      uuid,
    user_id              uuid,
    model_id             uuid          REFERENCES ai_models (id),
    task_type            text,
    pricing_version_id   uuid          REFERENCES ai_pricing_versions (id),
    model_price_id       uuid          REFERENCES ai_model_prices (id),
    rials_per_usd        numeric(28,6),
    rate_source          text,
    -- late_correction and carry_over: the month (and statement) it comes from.
    from_period_start    timestamptz,
    from_statement_id    uuid          REFERENCES ai_statements (id),
    reason               text          NOT NULL DEFAULT '',  -- admin only
    created_by           uuid,                               -- admin entries
    occurred_at          timestamptz   NOT NULL,             -- the call's time, or the admin action's
    created_at           timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT ai_ledger_entry_type CHECK (entry_type IN (
        'charge', 'cost_correction', 'late_correction', 'admin_credit', 'admin_debit', 'carry_over')),
    CONSTRAINT ai_ledger_call_entries CHECK (
        num_nonnulls(provider_call_id, turn_id, subscription_id, clinic_id, installation_id, user_id, model_id,
                     task_type, pricing_version_id, model_price_id, rials_per_usd, rate_source)
        = CASE WHEN entry_type IN ('charge', 'cost_correction', 'late_correction') THEN 12 ELSE 0 END),
    CONSTRAINT ai_ledger_admin_entries CHECK (
        (entry_type IN ('admin_credit', 'admin_debit')) = (created_by IS NOT NULL)
        AND (created_by IS NULL OR char_length(reason) BETWEEN 1 AND 500)
        AND char_length(reason) <= 500),
    CONSTRAINT ai_ledger_from CHECK (
        (from_period_start IS NOT NULL) = (entry_type IN ('late_correction', 'carry_over'))
        AND (from_statement_id IS NOT NULL) = (entry_type = 'carry_over')
        AND (from_period_start IS NULL OR from_period_start < period_start)),
    CONSTRAINT ai_ledger_amounts CHECK (
        CASE entry_type
            WHEN 'charge' THEN charge_rials >= 0
            WHEN 'admin_credit' THEN charge_rials < 0
            WHEN 'admin_debit' THEN charge_rials > 0
            WHEN 'carry_over' THEN charge_rials <> 0
            ELSE true END
        AND (entry_type IN ('charge', 'cost_correction', 'late_correction')
             OR (charge_rials = round(charge_rials) AND provider_cost_rials = 0))),
    -- One 'NaN' here could never be removed and would spoil the owner's month for good.
    CONSTRAINT ai_ledger_finite CHECK (greatest(charge_rials, provider_cost_rials, rials_per_usd) < 'Infinity')
);
-- Each call is charged once and corrected at most once; each statement is carried at most once.
CREATE UNIQUE INDEX ai_ledger_charge_key ON ai_ledger (provider_call_id) WHERE entry_type = 'charge';
CREATE UNIQUE INDEX ai_ledger_correction_key ON ai_ledger (provider_call_id)
    WHERE entry_type IN ('cost_correction', 'late_correction');
CREATE UNIQUE INDEX ai_ledger_carry_over_key ON ai_ledger (from_statement_id) WHERE entry_type = 'carry_over';
CREATE INDEX ai_ledger_owner_user_id_period_start_idx ON ai_ledger (owner_user_id, period_start);   -- Q18
CREATE INDEX ai_ledger_adjustments_idx ON ai_ledger (owner_user_id, created_at)
    WHERE entry_type NOT IN ('charge', 'cost_correction');                                           -- Q21
CREATE TRIGGER ai_ledger_append_only BEFORE UPDATE OR DELETE ON ai_ledger
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- An entry needs an open statement for its owner and month. FOR SHARE makes an insert and a finalization of the
-- same month wait for each other, so no entry slips in after the totals are taken.
-- +goose StatementBegin
CREATE FUNCTION ai_ledger_insert_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM public.ai_statements s
    WHERE s.owner_user_id = NEW.owner_user_id AND s.period_start = NEW.period_start
      AND s.status IN ('draft', 'provisional')
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no open statement for this ledger entry' USING ERRCODE = 'restrict_violation';
    END IF;
    IF NEW.entry_type = 'carry_over' AND NOT EXISTS (
        SELECT 1 FROM public.ai_statements s
        WHERE s.id = NEW.from_statement_id AND s.owner_user_id = NEW.owner_user_id
          AND s.period_start = NEW.from_period_start
          AND ((s.status = 'carried_over' AND NEW.charge_rials = s.carried_to_next_rials)
               OR (s.status = 'finalized' AND NEW.charge_rials = -s.unused_credit_rials))) THEN
        RAISE EXCEPTION 'carried amount does not match its statement' USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_ledger_insert_guard BEFORE INSERT ON ai_ledger
    FOR EACH ROW EXECUTE FUNCTION ai_ledger_insert_guard();

-- P-2: one grant per owner, by hand (AC-96). The primary key refuses a second one.
CREATE TABLE ai_trial_credits (
    owner_user_id    uuid        PRIMARY KEY,   -- no FK
    amount_rials     bigint      NOT NULL,
    reason           text        NOT NULL,
    granted_by       uuid        NOT NULL,
    granted_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_trial_credits_values CHECK (amount_rials > 0 AND char_length(reason) BETWEEN 1 AND 500)
);
CREATE TRIGGER ai_trial_credits_append_only BEFORE UPDATE OR DELETE ON ai_trial_credits
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- What each statement used of it. Written while finalizing. The use of a voided statement no longer counts, so
-- voiding gives the credit back without changing a row.
CREATE TABLE ai_trial_credit_uses (
    statement_id     uuid        PRIMARY KEY,
    owner_user_id    uuid        NOT NULL REFERENCES ai_trial_credits (owner_user_id),
    amount_rials     bigint      NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_trial_credit_uses_statement_fkey FOREIGN KEY (statement_id, owner_user_id)
        REFERENCES ai_statements (id, owner_user_id),
    CONSTRAINT ai_trial_credit_uses_amount CHECK (amount_rials > 0)
);
CREATE INDEX ai_trial_credit_uses_owner_user_id_idx ON ai_trial_credit_uses (owner_user_id);
CREATE TRIGGER ai_trial_credit_uses_append_only BEFORE UPDATE OR DELETE ON ai_trial_credit_uses
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- Never more than the grant, also with two finalizations at once (one lock per owner).
-- +goose StatementBegin
CREATE FUNCTION ai_trial_credit_uses_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('ai_trial_credit:' || NEW.owner_user_id::text, 0));
    IF (SELECT s.status FROM public.ai_statements s WHERE s.id = NEW.statement_id) IS DISTINCT FROM 'provisional'
        OR NEW.amount_rials + coalesce((
            SELECT sum(u.amount_rials) FROM public.ai_trial_credit_uses u
            JOIN public.ai_statements s ON s.id = u.statement_id
            WHERE u.owner_user_id = NEW.owner_user_id AND s.status <> 'void'), 0)
           > (SELECT c.amount_rials FROM public.ai_trial_credits c WHERE c.owner_user_id = NEW.owner_user_id) THEN
        RAISE EXCEPTION 'trial credit cannot be used this way' USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_trial_credit_uses_guard BEFORE INSERT ON ai_trial_credit_uses
    FOR EACH ROW EXECUTE FUNCTION ai_trial_credit_uses_guard();

-- P-1: a lift adds one row for each statement of the owner overdue at that moment (AC-37). A statement that becomes
-- overdue later has no row and stops AI again.
CREATE TABLE ai_payment_block_lifts (
    statement_id     uuid        PRIMARY KEY,
    owner_user_id    uuid        NOT NULL,
    reason           text        NOT NULL,
    lifted_by        uuid        NOT NULL,
    lifted_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_payment_block_lifts_statement_fkey FOREIGN KEY (statement_id, owner_user_id)
        REFERENCES ai_statements (id, owner_user_id),
    CONSTRAINT ai_payment_block_lifts_reason_length CHECK (char_length(reason) BETWEEN 1 AND 500)
);
CREATE TRIGGER ai_payment_block_lifts_append_only BEFORE UPDATE OR DELETE ON ai_payment_block_lifts
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- Lines frozen at finalization. Kinds 'request_group' ('text_voice', 'photos'; C-12: no line for voice alone),
-- 'clinic', 'user' and 'adjustment' are also the owner's view; the
-- others are admin only.
CREATE TABLE ai_statement_items (
    statement_id         uuid          NOT NULL REFERENCES ai_statements (id),
    line_no              integer       NOT NULL,
    kind                 text          NOT NULL,
    group_id             uuid,                               -- clinic, installation, user, subscription, model
    group_key            text          NOT NULL DEFAULT '',  -- request group, task type, adjustment type, version number
    label                text          NOT NULL DEFAULT '',  -- name as it was; never an admin's reason
    from_period_start    timestamptz,                        -- adjustment lines only
    calls                integer       NOT NULL DEFAULT 0,   -- admin only (K-5)
    provider_cost_rials  numeric(28,6) NOT NULL DEFAULT 0,   -- admin only
    charge_rials         numeric(28,6) NOT NULL,
    PRIMARY KEY (statement_id, line_no),
    CONSTRAINT ai_statement_items_kind CHECK (kind IN (
        'request_group', 'clinic', 'user', 'adjustment',
        'model_task', 'installation', 'subscription', 'pricing_version')),
    CONSTRAINT ai_statement_items_values CHECK (
        calls >= 0 AND char_length(group_key) <= 64 AND char_length(label) <= 255
        AND (from_period_start IS NULL OR kind = 'adjustment')),
    CONSTRAINT ai_statement_items_finite CHECK (greatest(provider_cost_rials, charge_rials) < 'Infinity')
);
-- +goose StatementBegin
CREATE FUNCTION ai_statement_items_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' AND (SELECT s.status FROM public.ai_statements s WHERE s.id = NEW.statement_id)
        IS NOT DISTINCT FROM 'provisional' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'statement lines are written once, at finalization' USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_statement_items_guard BEFORE INSERT OR UPDATE OR DELETE ON ai_statement_items
    FOR EACH ROW EXECUTE FUNCTION ai_statement_items_guard();

-- draft -> provisional (5 minutes after the month) -> finalized | carried_over; finalized -> paid | void. Nothing else,
-- and never a delete. No draft for a month whose statement is void: only a replacement (F-9). At finalization no call of
-- the month may still run (F-8), and the totals must equal the ledger.
-- +goose StatementBegin
CREATE FUNCTION ai_statements_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    frozen  text[] := ARRAY['status', 'updated_at', 'paid_amount_rials', 'paid_at', 'payment_reference', 'paid_by',
                            'void_reason', 'voided_at', 'voided_by'];
    charges numeric;
    adjust  numeric;
    cost    numeric;
    credit  bigint;
    due     numeric;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF (NEW.replaces_statement_id IS NULL AND NEW.status = 'draft' AND NOT EXISTS (
                SELECT 1 FROM public.ai_statements o
                WHERE o.owner_user_id = NEW.owner_user_id AND o.period_start = NEW.period_start
                  AND o.status = 'void'))
            OR (NEW.status = 'provisional' AND EXISTS (
                SELECT 1 FROM public.ai_statements o
                WHERE o.id = NEW.replaces_statement_id AND o.status = 'void'
                  AND o.owner_user_id = NEW.owner_user_id AND o.period_start = NEW.period_start)) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a statement starts as a draft or replaces a void one' USING ERRCODE = 'restrict_violation';
    ELSIF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'statements are never deleted' USING ERRCODE = 'restrict_violation';
    END IF;
    -- RC-18: identity never changes.
    IF (NEW.id, NEW.owner_user_id, NEW.jalali_year, NEW.jalali_month, NEW.period_start, NEW.period_end,
            NEW.replaces_statement_id, NEW.created_at)
        IS DISTINCT FROM (OLD.id, OLD.owner_user_id, OLD.jalali_year, OLD.jalali_month, OLD.period_start,
            OLD.period_end, OLD.replaces_statement_id, OLD.created_at) THEN
        RAISE EXCEPTION 'statement % identity cannot change', OLD.id USING ERRCODE = 'restrict_violation';
    END IF;
    IF OLD.status = 'draft' AND NEW.status = 'provisional'
        AND NEW.updated_at >= OLD.period_end + interval '5 minutes' THEN
        RETURN NEW;
    ELSIF OLD.status = 'provisional' AND NEW.status IN ('finalized', 'carried_over') THEN
        IF EXISTS (SELECT 1 FROM public.ai_provider_calls c
                   WHERE c.status = 'in_flight' AND c.owner_user_id = OLD.owner_user_id
                     AND c.created_at >= OLD.period_start AND c.created_at < OLD.period_end) THEN
            RAISE EXCEPTION 'statement % still has a running call', OLD.id USING ERRCODE = 'restrict_violation';
        END IF;
        SELECT coalesce(sum(l.charge_rials) FILTER (WHERE l.entry_type IN ('charge', 'cost_correction')), 0),
               coalesce(sum(l.charge_rials) FILTER (WHERE l.entry_type NOT IN ('charge', 'cost_correction')), 0),
               coalesce(sum(l.provider_cost_rials), 0)
        INTO charges, adjust, cost
        FROM public.ai_ledger l
        WHERE l.owner_user_id = OLD.owner_user_id AND l.period_start = OLD.period_start;
        SELECT coalesce(sum(u.amount_rials), 0) INTO credit
        FROM public.ai_trial_credit_uses u WHERE u.statement_id = OLD.id;
        due := round(charges + adjust);   -- once, half up
        IF NEW.charges_rials = charges AND NEW.adjustments_rials = adjust AND NEW.provider_cost_rials = cost
            AND NEW.trial_credit_rials = credit
            AND NEW.total_due_rials + NEW.carried_to_next_rials = greatest(due, 0) - credit
            AND NEW.unused_credit_rials = greatest(-due, 0) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'statement % totals do not match the ledger', OLD.id USING ERRCODE = 'restrict_violation';
    ELSIF OLD.status = 'finalized' AND NEW.status IN ('paid', 'void')
        AND (to_jsonb(NEW) - frozen) = (to_jsonb(OLD) - frozen)
        -- Not once an unused credit has moved on: a replacement would give it a second time.
        AND (NEW.status = 'paid' OR NOT EXISTS (
            SELECT 1 FROM public.ai_ledger l WHERE l.entry_type = 'carry_over' AND l.from_statement_id = OLD.id)) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'statement % cannot be changed this way', OLD.id USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_statements_guard BEFORE INSERT OR UPDATE OR DELETE ON ai_statements
    FOR EACH ROW EXECUTE FUNCTION ai_statements_guard();

-- ---- Owner views: the only AI relations an owner or desktop query about money may read (AC-128) ----

CREATE VIEW ai_owner_budgets AS
SELECT u.id AS owner_user_id, coalesce(o.monthly_budget_rials, s.default_monthly_budget_rials) AS budget_rials
FROM users u CROSS JOIN ai_settings s LEFT JOIN ai_owner_settings o ON o.owner_user_id = u.id;

-- What is left of the trial credit. The one place where the answer to C-1 lives: this is "used until it runs out".
CREATE VIEW ai_owner_trial_credits AS
SELECT c.owner_user_id, (c.amount_rials - coalesce((
           SELECT sum(u.amount_rials) FROM ai_trial_credit_uses u JOIN ai_statements s ON s.id = u.statement_id
           WHERE u.owner_user_id = c.owner_user_id AND s.status <> 'void'), 0))::bigint AS remaining_rials
FROM ai_trial_credits c;

-- Open months, in two groups of requests (C-12). The names are those of the latest call, so a deleted clinic or user still has one (AC-76).
CREATE VIEW ai_owner_month_charges AS
SELECT g.owner_user_id, g.period_start, g.clinic_id, g.user_id, g.request_group, g.charge_rials,
       (SELECT t.clinic_name FROM ai_provider_calls c JOIN ai_turns t ON t.id = c.turn_id
        WHERE c.clinic_id = g.clinic_id AND c.owner_user_id = g.owner_user_id
        ORDER BY c.created_at DESC LIMIT 1) AS clinic_name,
       (SELECT t.user_name FROM ai_provider_calls c JOIN ai_turns t ON t.id = c.turn_id
        WHERE c.user_id = g.user_id AND c.owner_user_id = g.owner_user_id
        ORDER BY c.created_at DESC LIMIT 1) AS user_name
FROM (SELECT owner_user_id, period_start, clinic_id, user_id,
             CASE WHEN task_type = 'vision' THEN 'photos' ELSE 'text_voice' END AS request_group,
             sum(charge_rials) AS charge_rials
      FROM ai_ledger WHERE entry_type IN ('charge', 'cost_correction')
      GROUP BY 1, 2, 3, 4, 5) g;

CREATE VIEW ai_owner_month_adjustments AS
SELECT owner_user_id, period_start, entry_type AS kind, from_period_start, sum(charge_rials) AS amount_rials
FROM ai_ledger WHERE entry_type NOT IN ('charge', 'cost_correction')
GROUP BY owner_user_id, period_start, entry_type, from_period_start
HAVING sum(charge_rials) <> 0;

CREATE VIEW ai_owner_statements AS
SELECT id, owner_user_id, number, owner_full_name, jalali_year, jalali_month, period_start, status,
       round(charges_rials)::bigint AS charges_rials, trial_credit_rials, total_due_rials, carried_to_next_rials,
       finalized_at, paid_at
FROM ai_statements;

-- Closed months.
CREATE VIEW ai_owner_statement_lines AS
SELECT i.statement_id, s.owner_user_id, i.line_no, i.kind, i.group_id, i.group_key, i.label, i.from_period_start,
       i.charge_rials
FROM ai_statement_items i JOIN ai_statements s ON s.id = i.statement_id
WHERE i.kind IN ('request_group', 'clinic', 'user', 'adjustment');

-- +goose Down

DROP VIEW ai_owner_statement_lines;
DROP VIEW ai_owner_statements;
DROP VIEW ai_owner_month_adjustments;
DROP VIEW ai_owner_month_charges;
DROP VIEW ai_owner_trial_credits;
DROP VIEW ai_owner_budgets;
DROP TABLE ai_statement_items;
DROP FUNCTION ai_statement_items_guard();
DROP TABLE ai_payment_block_lifts;
DROP TABLE ai_trial_credit_uses;
DROP FUNCTION ai_trial_credit_uses_guard();
DROP TABLE ai_trial_credits;
DROP TABLE ai_ledger;
DROP FUNCTION ai_ledger_insert_guard();
DROP TABLE ai_statements;
DROP FUNCTION ai_statements_guard();
DROP SEQUENCE ai_statement_number_seq;
