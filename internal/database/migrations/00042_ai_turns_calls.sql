-- AI gateway: conversations, turns, short-lived sealed turn state, provider calls, exact costs and the
-- reconciliation queue. Metadata only: content exists only inside ai_turn_states.sealed.

-- +goose Up

-- Binds a desktop conversation to its first user and installation (RC-8). StartTurn, in its transaction: INSERT ...
-- ON CONFLICT (id) DO NOTHING, SELECT ... FOR UPDATE, compare, then set last_turn_at. No handles are kept here.
CREATE TABLE ai_conversations (
    id               uuid        PRIMARY KEY,
    installation_id  uuid        NOT NULL,
    user_id          uuid        NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    last_turn_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_conversations_last_turn_at CHECK (last_turn_at >= created_at)
);
CREATE INDEX ai_conversations_last_turn_at_idx ON ai_conversations (last_turn_at);   -- Q22

CREATE TABLE ai_turns (
    id                    uuid        PRIMARY KEY DEFAULT uuidv7(),   -- the id in admin RPCs (RC-16)
    client_turn_id        uuid        NOT NULL,                       -- the desktop's id, desktop RPCs only
    conversation_id       uuid        NOT NULL REFERENCES ai_conversations (id) ON DELETE CASCADE,
    -- Attribution, from the session only (SEC-GW-4). Values, no FK (AC-76).
    owner_user_id         uuid        NOT NULL,
    subscription_id       uuid        NOT NULL,
    clinic_id             uuid        NOT NULL,
    installation_id       uuid        NOT NULL,
    user_id               uuid        NOT NULL,
    -- Names as they were at the time, copied by the server from its own tables (AC-76).
    owner_name            text        NOT NULL,
    clinic_name           text        NOT NULL,
    installation_name     text        NOT NULL,
    user_name             text        NOT NULL,
    -- Sent by the desktop: unverified, for the record only (AC-68). The role's name is free text and has no column (C-13).
    client_role_id        text        NOT NULL,
    user_is_owner         boolean     NOT NULL,
    user_is_clinic_admin  boolean     NOT NULL,
    user_is_doctor        boolean     NOT NULL,
    -- Keyed HMAC of the request (RC-2, key not in PostgreSQL). Set to NULL when the turn state goes; after that a
    -- repeat gets ai_turn_expired.
    request_hmac          bytea,
    tool_catalog_version  bigint      NOT NULL,
    has_text              boolean     NOT NULL,
    image_count           smallint    NOT NULL DEFAULT 0,
    audio_count           smallint    NOT NULL DEFAULT 0,
    status                text        NOT NULL DEFAULT 'open',
    step                  smallint    NOT NULL DEFAULT 0,
    provider_call_count   smallint    NOT NULL DEFAULT 0,
    tool_call_count       smallint    NOT NULL DEFAULT 0,
    failure_reason        text        NOT NULL DEFAULT '',
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    completed_at          timestamptz,
    CONSTRAINT ai_turns_client_turn_key UNIQUE (installation_id, user_id, client_turn_id),     -- Q1
    CONSTRAINT ai_turns_names_length CHECK (
        char_length(owner_name) <= 255 AND char_length(clinic_name) <= 255
        AND char_length(installation_name) <= 255 AND char_length(user_name) <= 255),
    CONSTRAINT ai_turns_client_role CHECK (
        client_role_id ~ '^(manager|staff|[0-9a-f]{32})$'),
    CONSTRAINT ai_turns_request_hmac_length CHECK (octet_length(request_hmac) = 32),
    CONSTRAINT ai_turns_tool_catalog_version_range CHECK (tool_catalog_version BETWEEN 0 AND 4294967295),
    CONSTRAINT ai_turns_input_present CHECK (has_text OR image_count + audio_count > 0),
    CONSTRAINT ai_turns_counts CHECK (
        image_count BETWEEN 0 AND 4 AND audio_count BETWEEN 0 AND 1 AND step BETWEEN 0 AND 100
        AND provider_call_count BETWEEN 0 AND 20 AND tool_call_count BETWEEN 0 AND 50),
    CONSTRAINT ai_turns_status CHECK (
        status IN ('open', 'awaiting_tools', 'completed', 'failed', 'cancelled', 'expired')),
    CONSTRAINT ai_turns_failure_reason CHECK (
        failure_reason ~ '^(|ai_[a-z_]{1,48})$' AND (status = 'failed') = (failure_reason <> '')),
    CONSTRAINT ai_turns_completed_at CHECK ((status IN ('open', 'awaiting_tools')) = (completed_at IS NULL))
);
CREATE INDEX ai_turns_conversation_id_idx ON ai_turns (conversation_id);                -- Q22, cascade
CREATE INDEX ai_turns_open_installation_idx ON ai_turns (installation_id)
    WHERE status IN ('open', 'awaiting_tools');                                         -- Q2
CREATE INDEX ai_turns_user_id_created_at_idx ON ai_turns (user_id, created_at);         -- Q3

-- The only place where content exists, sealed with AES-256-GCM under a key derived from KEY_ENCRYPTION_KEY (label
-- dental/ai-turn-state/v1; AAD = label, turn, installation, user; RC-13). Left out of backups.
-- Key rotation (C-10): sealed starts with the 4-byte id of its key, as in installation_keys. The current key and
-- PREVIOUS_KEY_ENCRYPTION_KEYS are tried; if none fits, the turn counts as expired. The same keys are tried for
-- ai_turns.request_hmac. rewrap-keys never touches this table: its rows live 60 minutes at most.
-- stored_at (C-3): set by the trigger from the database clock. Rows older than 60 minutes by that clock are deleted,
-- whatever the server's clock says.
-- holds: 'working' = the running turn; 'final_reply' = only the reply, for repeats; 'failed' = nothing sealed, the
-- row only keeps request_hmac alive so that a repeat gets the same failure (K-9).
CREATE TABLE ai_turn_states (
    turn_id          uuid        PRIMARY KEY REFERENCES ai_turns (id) ON DELETE CASCADE,
    holds            text        NOT NULL DEFAULT 'working',
    sealed           bytea,
    step             smallint    NOT NULL,
    expires_at       timestamptz NOT NULL,
    hard_expires_at  timestamptz NOT NULL,
    stored_at        timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_turn_states_holds CHECK (
        holds IN ('working', 'final_reply', 'failed') AND (holds = 'failed') = (sealed IS NULL)),
    CONSTRAINT ai_turn_states_sealed_size CHECK (octet_length(sealed) <= 33554432),
    CONSTRAINT ai_turn_states_expiry CHECK (expires_at <= hard_expires_at)
);
CREATE INDEX ai_turn_states_expires_at_idx ON ai_turn_states (expires_at);              -- Q15
ALTER TABLE ai_turn_states SET (autovacuum_vacuum_scale_factor = 0.05);

-- RC-1: once a turn has ended its row lives at most 10 minutes, never past the hard limit, and is never updated
-- again, so a repeat cannot extend it. Cancel deletes the row.
-- +goose StatementBegin
CREATE FUNCTION ai_turn_states_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.holds = 'working' AND NEW.hard_expires_at <= NEW.updated_at + interval '60 minutes' THEN
            NEW.stored_at := now();   -- the database clock, whatever was sent
            RETURN NEW;
        END IF;
    ELSIF OLD.holds = 'working' AND NEW.turn_id = OLD.turn_id AND NEW.hard_expires_at = OLD.hard_expires_at
        AND NEW.stored_at = OLD.stored_at
        AND (NEW.holds = 'working' OR NEW.expires_at <= NEW.updated_at + interval '10 minutes') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'turn state % cannot be changed this way', NEW.turn_id USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_turn_states_guard BEFORE INSERT OR UPDATE ON ai_turn_states
    FOR EACH ROW EXECUTE FUNCTION ai_turn_states_guard();

-- RC-2: the HMAC goes with the state, whatever deletes it.
-- +goose StatementBegin
CREATE FUNCTION ai_turn_states_clear_hmac() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE public.ai_turns SET request_hmac = NULL WHERE id = OLD.turn_id AND request_hmac IS NOT NULL;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_turn_states_clear_hmac AFTER DELETE ON ai_turn_states
    FOR EACH ROW EXECUTE FUNCTION ai_turn_states_clear_hmac();

-- One row per HTTP attempt (AC-71, 73), written 'in_flight' before the request and completed once after it.
CREATE TABLE ai_provider_calls (
    id                     uuid           PRIMARY KEY DEFAULT uuidv7(),
    turn_id                uuid           NOT NULL REFERENCES ai_turns (id) ON DELETE CASCADE,
    attempt_no             smallint       NOT NULL,
    -- Copied from the turn, so reports filter without a join.
    owner_user_id          uuid           NOT NULL,
    subscription_id        uuid           NOT NULL,
    clinic_id              uuid           NOT NULL,
    installation_id        uuid           NOT NULL,
    user_id                uuid           NOT NULL,
    provider_key           text           NOT NULL REFERENCES ai_providers (key),
    model_id               uuid           NOT NULL REFERENCES ai_models (id),
    task_type              text           NOT NULL,
    operation              text           NOT NULL,
    routing                jsonb          NOT NULL,   -- AC-26: stage, category, candidates, estimate, reason, fallback
    client_request_id      uuid           NOT NULL,   -- random (version 4), only for this call; safety_identifier
    provider_request_id    text,                      -- avalai-request-id
    max_output_tokens      integer        NOT NULL,
    input_audio_ms         integer,                   -- transcription: length measured by the server before the call
    -- Fixed before the call: price, admin rate and pricing version in force, and the worst case reserved.
    model_price_id         uuid           NOT NULL REFERENCES ai_model_prices (id),
    admin_rate_id          uuid           NOT NULL REFERENCES ai_exchange_rates (id),
    pricing_version_id     uuid           NOT NULL REFERENCES ai_pricing_versions (id),   -- AC-48
    reserved_cost_rials    numeric(28,6)  NOT NULL,   -- daily cap (AC-34)
    reserved_charge_rials  numeric(28,6)  NOT NULL,   -- owner budget (AC-31)
    -- Result, written once. NULL = not returned.
    status                 text           NOT NULL DEFAULT 'in_flight',
    error_category         text,
    http_status            smallint,
    input_tokens           integer,
    cached_input_tokens    integer,
    output_tokens          integer,
    reasoning_tokens       integer,
    total_tokens           integer,
    audio_ms               integer,                   -- as the provider reports it
    image_count            smallint,
    latency_ms             integer,
    est_cost_usd           numeric(28,12),            -- usage x price; never changes afterwards (AC-83)
    est_cost_rials         numeric(28,6),
    -- Cost in force: the estimate at the admin rate, replaced once when the exact cost is accepted. The ledger is
    -- the billing record; this copy keeps usage lists fast (see "Kept copy").
    cost_status            text,                      -- NULL only while in flight
    cost_rials             numeric(28,6),
    charge_rials           numeric(28,6),
    rials_per_usd          numeric(28,6),             -- the one rate used (AC-54)
    rate_source            text,                      -- 'provider' (AvalAI, derived) or 'admin'
    created_at             timestamptz    NOT NULL DEFAULT now(),
    completed_at           timestamptz,
    CONSTRAINT ai_provider_calls_turn_id_attempt_no_key UNIQUE (turn_id, attempt_no),     -- Q13
    CONSTRAINT ai_provider_calls_client_request_key UNIQUE (client_request_id),
    CONSTRAINT ai_provider_calls_task_type CHECK (task_type IN (
        'assistant_text', 'assistant_tools', 'vision', 'transcription', 'structured_output', 'decision')),
    CONSTRAINT ai_provider_calls_operation CHECK (operation IN ('chat', 'transcription', 'decision')),
    -- C-2: no transcription without a known length, and none over 3 minutes.
    CONSTRAINT ai_provider_calls_input_audio CHECK (
        (operation = 'transcription') = (input_audio_ms IS NOT NULL)
        AND (input_audio_ms IS NULL OR input_audio_ms BETWEEN 1 AND 180000)),
    CONSTRAINT ai_provider_calls_routing_size CHECK (pg_column_size(routing) < 4096),
    CONSTRAINT ai_provider_calls_provider_request_id_format CHECK (
        provider_request_id ~ '^[A-Za-z0-9._:-]{1,128}$'),
    -- unknown_outcome: the reply was lost or the server stopped in between.
    CONSTRAINT ai_provider_calls_status CHECK (
        status IN ('in_flight', 'succeeded', 'failed', 'unknown_outcome')),
    CONSTRAINT ai_provider_calls_error_category CHECK (
        error_category IN ('timeout', 'unavailable', 'rate_limited', 'bad_request', 'content_rejected', 'auth',
                           'invalid_response', 'cancelled', 'unknown')),
    CONSTRAINT ai_provider_calls_error_when_failed CHECK ((status = 'failed') = (error_category IS NOT NULL)),
    CONSTRAINT ai_provider_calls_cost_status CHECK (
        cost_status IN ('pending', 'exact', 'estimated', 'failed', 'held')),
    CONSTRAINT ai_provider_calls_rate_source CHECK (rate_source IN ('provider', 'admin')),
    CONSTRAINT ai_provider_calls_completed CHECK (
        CASE WHEN status = 'in_flight'
             THEN num_nonnulls(completed_at, est_cost_usd, est_cost_rials, cost_status, cost_rials, charge_rials,
                               rials_per_usd, rate_source) = 0
             ELSE num_nonnulls(completed_at, est_cost_usd, est_cost_rials, cost_status, cost_rials, charge_rials,
                               rials_per_usd, rate_source) = 8 END),
    CONSTRAINT ai_provider_calls_only_success_charged CHECK (status = 'succeeded' OR coalesce(charge_rials, 0) = 0),
    CONSTRAINT ai_provider_calls_provider_rate_is_exact CHECK (rate_source <> 'provider' OR cost_status = 'exact'),
    CONSTRAINT ai_provider_calls_non_negative CHECK (
        attempt_no > 0 AND max_output_tokens > 0 AND reserved_cost_rials >= 0 AND reserved_charge_rials >= 0
        AND coalesce(input_tokens, 0) >= 0 AND coalesce(cached_input_tokens, 0) >= 0
        AND coalesce(output_tokens, 0) >= 0 AND coalesce(reasoning_tokens, 0) >= 0
        AND coalesce(total_tokens, 0) >= 0 AND coalesce(audio_ms, 0) >= 0 AND coalesce(image_count, 0) >= 0
        AND coalesce(latency_ms, 0) >= 0 AND coalesce(est_cost_usd, 0) >= 0 AND coalesce(est_cost_rials, 0) >= 0
        AND coalesce(cost_rials, 0) >= 0 AND coalesce(charge_rials, 0) >= 0 AND coalesce(rials_per_usd, 1) > 0),
    CONSTRAINT ai_provider_calls_finite CHECK (
        greatest(reserved_cost_rials, reserved_charge_rials, est_cost_usd, est_cost_rials, cost_rials, charge_rials,
                 rials_per_usd) < 'Infinity')
);
CREATE UNIQUE INDEX ai_provider_calls_provider_request_key ON ai_provider_calls (provider_key, provider_request_id)
    WHERE provider_request_id IS NOT NULL;                                                        -- Q10, AC-73
CREATE INDEX ai_provider_calls_owner_user_id_created_at_idx ON ai_provider_calls (owner_user_id, created_at);  -- Q11
CREATE INDEX ai_provider_calls_clinic_id_created_at_idx ON ai_provider_calls (clinic_id, created_at);          -- Q11
CREATE INDEX ai_provider_calls_user_id_created_at_idx ON ai_provider_calls (user_id, created_at);              -- Q11
CREATE INDEX ai_provider_calls_created_at_brin ON ai_provider_calls USING brin (created_at);                   -- Q12
CREATE INDEX ai_provider_calls_cost_attention_idx ON ai_provider_calls (cost_status, created_at)
    WHERE cost_status IN ('held', 'failed');                                                      -- Q14
CREATE INDEX ai_provider_calls_in_flight_idx ON ai_provider_calls (created_at) WHERE status = 'in_flight';     -- Q15

-- Exact cost as returned: at most one per call, never changed (AC-81). Allow-listed fields only. AvalAI's
-- exchange_rate, api_key_suffix and ip_address are not decoded and have no column.
CREATE TABLE ai_provider_costs (
    provider_call_id  uuid           PRIMARY KEY REFERENCES ai_provider_calls (id) ON DELETE CASCADE,
    amount_usd        numeric(28,12) NOT NULL,   -- cost.unit
    currency          text           NOT NULL,   -- cost.currency, as returned
    paid_unit         numeric(28,12),            -- cost.paid_unit; kept as returned, decides nothing (D-098)
    paid_irt          numeric(28,6)  NOT NULL,   -- cost.paid_irt, toman; never shown (AC-112)
    paid_grant_irt    numeric(28,6)  NOT NULL,   -- cost.paid_grant_irt, toman
    paid_source       text           NOT NULL,   -- cost.source
    rate_source       text           NOT NULL,
    rials_per_usd     numeric(28,6)  NOT NULL,
    cost_rials        numeric(28,6)  NOT NULL,
    -- Every reason that applies, as found when the cost arrived (the band setting can change later).
    hold_reasons      text[]         NOT NULL DEFAULT '{}',
    -- Follows from the reasons, so the two cannot disagree. false -> the call becomes 'held' (AC-82).
    plausible         boolean        GENERATED ALWAYS AS (cardinality(hold_reasons) = 0) STORED,
    fetched_at        timestamptz    NOT NULL DEFAULT now(),
    CONSTRAINT ai_provider_costs_formats CHECK (
        currency IN ('UNIT', 'USD') AND paid_source ~ '^[a-z_]{0,32}$' AND rate_source IN ('provider', 'admin')),
    -- Contract 6.4 (AC-54, AC-82, D-098). The amounts decide the source; source, rate and cost cannot disagree.
    -- AvalAI's rate: nothing negative, at least 20 toman, not paid from dollar credit. Everything else: the admin rate.
    CONSTRAINT ai_provider_costs_rate_rule CHECK (
        rials_per_usd > 0
        AND rate_source = CASE
            WHEN least(amount_usd, paid_irt, paid_grant_irt) >= 0 AND amount_usd > 0
                AND paid_irt + paid_grant_irt >= 20 AND paid_source <> 'credit' THEN 'provider'
            ELSE 'admin' END
        AND CASE rate_source
            WHEN 'provider' THEN cost_rials = (paid_irt + paid_grant_irt) * 10
                AND rials_per_usd = round(cost_rials / amount_usd, 6)
            ELSE cost_rials = round(amount_usd * rials_per_usd, 6) END),
    -- Four reasons follow from the returned values: each is given exactly when it is true, so such a row is always held.
    -- 'no_unit' has no condition on the source: with one, nothing but the mixed rule would cover 'credit'.
    CONSTRAINT ai_provider_costs_always_held CHECK (
        hold_reasons <@ ARRAY['negative', 'over_estimate', 'rate_outside_band', 'mixed_payment', 'no_unit',
                              'unknown_source']
        AND ('unknown_source' = ANY (hold_reasons))
            = (paid_source NOT IN ('credit', 'credit_package', 'grant', 'balance'))                    -- C-11
        AND ('negative' = ANY (hold_reasons)) = (least(amount_usd, paid_irt, paid_grant_irt) < 0)
        AND ('mixed_payment' = ANY (hold_reasons)) = (paid_source = 'credit' AND paid_irt + paid_grant_irt > 0)
        AND ('no_unit' = ANY (hold_reasons)) = (amount_usd = 0 AND paid_irt + paid_grant_irt > 0)
        AND (rate_source = 'provider' OR NOT 'rate_outside_band' = ANY (hold_reasons))),
    CONSTRAINT ai_provider_costs_finite CHECK (
        greatest(amount_usd, paid_unit, paid_irt, paid_grant_irt, rials_per_usd, cost_rials) < 'Infinity')
);

-- An admin-rate row must use the rate fixed on its call. Deleted only by the cascade from its call, which has its own
-- age check below.
-- +goose StatementBegin
CREATE FUNCTION ai_provider_costs_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.rate_source = 'provider' OR NEW.rials_per_usd = (
            SELECT x.rials_per_usd FROM public.ai_provider_calls c
            JOIN public.ai_exchange_rates x ON x.id = c.admin_rate_id
            WHERE c.id = NEW.provider_call_id) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'exact cost does not use the rate of its call' USING ERRCODE = 'restrict_violation';
    ELSIF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'exact costs cannot be changed or deleted' USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_provider_costs_guard BEFORE INSERT OR UPDATE OR DELETE ON ai_provider_costs
    FOR EACH ROW EXECUTE FUNCTION ai_provider_costs_guard();

-- A call is completed once. After that only the cost in force moves: pending -> exact | held | failed | estimated,
-- held -> exact | estimated. 'exact' needs the stored exact cost with the same amount and nothing negative in it, so a
-- negative one can only be rejected. A call whose reply was lost gets AvalAI's id once, when the spend check finds it
-- (SEC-018 4.2), and is then costed like any other. Deleted only with its
-- conversation, after 24 months.
-- +goose StatementBegin
CREATE FUNCTION ai_provider_calls_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    settle  text[] := ARRAY['cost_status', 'cost_rials', 'charge_rials', 'rials_per_usd', 'rate_source'];
    results text[] := settle || ARRAY['status', 'error_category', 'http_status', 'provider_request_id',
        'input_tokens', 'cached_input_tokens', 'output_tokens', 'reasoning_tokens', 'total_tokens', 'audio_ms',
        'image_count', 'latency_ms', 'est_cost_usd', 'est_cost_rials', 'completed_at'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF pg_trigger_depth() > 1 AND OLD.created_at < now() - interval '24 months' THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'provider calls are deleted only by retention' USING ERRCODE = 'restrict_violation';
    END IF;
    IF OLD.status = 'in_flight' THEN
        IF NEW.status <> 'in_flight' AND NEW.cost_status IN ('pending', 'estimated')
            AND (to_jsonb(NEW) - results) = (to_jsonb(OLD) - results) THEN
            RETURN NEW;
        END IF;
    ELSIF OLD.cost_status IN ('pending', 'held') AND NEW.cost_status = 'exact'
        AND (to_jsonb(NEW) - settle) = (to_jsonb(OLD) - settle)
        AND EXISTS (SELECT 1 FROM public.ai_provider_costs c
                    WHERE c.provider_call_id = OLD.id AND c.cost_rials = NEW.cost_rials
                      AND c.rials_per_usd = NEW.rials_per_usd AND c.rate_source = NEW.rate_source
                      AND least(c.amount_usd, c.paid_irt, c.paid_grant_irt) >= 0) THEN
        RETURN NEW;
    ELSIF ((OLD.cost_status = 'pending' AND NEW.cost_status IN ('held', 'failed', 'estimated'))
           OR (OLD.cost_status = 'held' AND NEW.cost_status = 'estimated'))
        AND (to_jsonb(NEW) - 'cost_status') = (to_jsonb(OLD) - 'cost_status') THEN
        RETURN NEW;
    ELSIF OLD.provider_request_id IS NULL AND NEW.provider_request_id IS NOT NULL
        AND OLD.cost_status = 'estimated' AND NEW.cost_status = 'pending'
        AND (to_jsonb(NEW) - ARRAY['provider_request_id', 'cost_status'])
            = (to_jsonb(OLD) - ARRAY['provider_request_id', 'cost_status']) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'provider call % cannot be changed this way', OLD.id USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ai_provider_calls_guard BEFORE UPDATE OR DELETE ON ai_provider_calls
    FOR EACH ROW EXECUTE FUNCTION ai_provider_calls_guard();

-- Calls waiting for their exact cost. Added when the call completes, removed when it is settled or given up.
CREATE TABLE ai_cost_queue (
    provider_call_id     uuid        PRIMARY KEY REFERENCES ai_provider_calls (id) ON DELETE CASCADE,
    provider_key         text        NOT NULL REFERENCES ai_providers (key),
    provider_request_id  text        NOT NULL,
    attempts             smallint    NOT NULL DEFAULT 0,
    next_attempt_at      timestamptz NOT NULL,   -- first: 45 s after the call
    lease_until          timestamptz,
    last_error           text,
    created_at           timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ai_cost_queue_attempts CHECK (attempts BETWEEN 0 AND 1000),
    CONSTRAINT ai_cost_queue_last_error CHECK (
        last_error IN ('not_found', 'rate_limited', 'unavailable', 'timeout', 'invalid_response', 'auth'))
);
CREATE INDEX ai_cost_queue_provider_key_next_attempt_at_idx ON ai_cost_queue (provider_key, next_attempt_at);  -- Q9
ALTER TABLE ai_cost_queue SET (autovacuum_vacuum_scale_factor = 0.05);

-- +goose Down

DROP TABLE ai_cost_queue;
DROP TABLE ai_provider_costs;
DROP FUNCTION ai_provider_costs_guard();
DROP TABLE ai_provider_calls;
DROP FUNCTION ai_provider_calls_guard();
DROP TABLE ai_turn_states;
DROP FUNCTION ai_turn_states_clear_hmac();
DROP FUNCTION ai_turn_states_guard();
DROP TABLE ai_turns;
DROP TABLE ai_conversations;
