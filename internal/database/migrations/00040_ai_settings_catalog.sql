-- AI gateway: settings, switches, providers, model catalogue with price history, routing, exchange rates and the
-- append-only AI audit log. New tables only.

-- +goose Up

-- Refuses any change or deletion, with no exception (RC-7).
-- +goose StatementBegin
CREATE FUNCTION ai_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% rows cannot be changed or deleted', TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

-- Exactly one row (pattern of server_settings). NULL = not set yet: turns are refused (AC-30).
CREATE TABLE ai_settings (
    id                            boolean     PRIMARY KEY DEFAULT true,
    ai_enabled                    boolean     NOT NULL DEFAULT false,      -- kill switch (AC-28)
    ai_switched_by                text,                                    -- who last changed ai_enabled
    ai_switched_by_id             uuid,                                    -- admin, no FK; NULL for the system
    ai_switched_at                timestamptz,
    decision_engine_enabled       boolean     NOT NULL DEFAULT false,      -- AC-25; its model: routing row 'decision'
    default_monthly_budget_rials  bigint,                                  -- AC-30, on charges
    daily_cost_cap_rials          bigint,                                  -- AC-34, on provider cost
    budget_warn_percent           smallint    NOT NULL DEFAULT 80,
    user_turns_per_minute         smallint    NOT NULL DEFAULT 6,
    installation_open_turns       smallint    NOT NULL DEFAULT 2,
    turn_max_provider_calls       smallint    NOT NULL DEFAULT 10,
    turn_max_tool_calls           smallint    NOT NULL DEFAULT 8,
    turn_max_images               smallint    NOT NULL DEFAULT 3,
    turn_max_audio                smallint    NOT NULL DEFAULT 1,
    turn_max_duration             interval    NOT NULL DEFAULT '110 seconds',
    call_max_output_tokens        integer     NOT NULL DEFAULT 4096,       -- [proposal], K-15
    -- Spend check (AC-124). The three amounts have no default: the client sets them.
    spend_alarm_margin_rials      bigint,
    balance_floor_rials           bigint,
    unexplained_spend_trip_rials  bigint,
    spend_check_interval_minutes  smallint    NOT NULL DEFAULT 15,
    -- Costs and statements.
    provider_rate_band_percent    smallint    NOT NULL DEFAULT 20,         -- AC-82, RC-15
    min_statement_rials           bigint      NOT NULL DEFAULT 0,          -- AC-127; 0 = off
    overdue_days                  smallint    NOT NULL DEFAULT 15,         -- AC-37
    -- Not in the panel (K-14); changed only by a migration.
    turn_state_idle_ttl           interval    NOT NULL DEFAULT '30 minutes',
    turn_state_max_ttl            interval    NOT NULL DEFAULT '60 minutes',
    conversation_idle_ttl         interval    NOT NULL DEFAULT '60 minutes',
    conversation_max_age          interval    NOT NULL DEFAULT '12 hours',
    reconcile_give_up_after       interval    NOT NULL DEFAULT '24 hours', -- AC-79
    updated_at                    timestamptz NOT NULL DEFAULT now(),
    updated_by                    uuid,
    CONSTRAINT ai_settings_single_row CHECK (id),
    CONSTRAINT ai_settings_switched_by CHECK (ai_switched_by IN ('admin', 'system')),
    CONSTRAINT ai_settings_amounts CHECK (
        coalesce(default_monthly_budget_rials, 0) >= 0 AND coalesce(daily_cost_cap_rials, 1) > 0
        AND coalesce(spend_alarm_margin_rials, 0) >= 0 AND coalesce(balance_floor_rials, 0) >= 0
        AND coalesce(unexplained_spend_trip_rials, 1) > 0 AND min_statement_rials >= 0),
    CONSTRAINT ai_settings_limits CHECK (
        budget_warn_percent BETWEEN 1 AND 100
        AND user_turns_per_minute BETWEEN 1 AND 600 AND installation_open_turns BETWEEN 1 AND 50
        AND turn_max_provider_calls BETWEEN 1 AND 20 AND turn_max_tool_calls BETWEEN 0 AND 50
        AND turn_max_images BETWEEN 0 AND 4 AND turn_max_audio BETWEEN 0 AND 1
        AND turn_max_duration BETWEEN interval '5 seconds' AND interval '110 seconds'
        AND call_max_output_tokens BETWEEN 256 AND 32768),
    CONSTRAINT ai_settings_spend_check_interval CHECK (spend_check_interval_minutes BETWEEN 5 AND 120),
    CONSTRAINT ai_settings_rate_band CHECK (provider_rate_band_percent BETWEEN 1 AND 100),
    CONSTRAINT ai_settings_overdue_days CHECK (overdue_days BETWEEN 1 AND 365),
    CONSTRAINT ai_settings_ttls CHECK (
        turn_state_idle_ttl > interval '0' AND turn_state_max_ttl >= turn_state_idle_ttl
        AND turn_state_max_ttl <= interval '60 minutes'                     -- C-3
        AND conversation_idle_ttl BETWEEN interval '1 minute' AND interval '60 minutes'
        AND conversation_max_age BETWEEN conversation_idle_ttl AND interval '12 hours'
        AND reconcile_give_up_after BETWEEN interval '1 hour' AND interval '30 days')
);
INSERT INTO ai_settings DEFAULT VALUES;

-- Per clinic owner. A setting, not history: deleted with the user.
CREATE TABLE ai_owner_settings (
    owner_user_id         uuid        PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    ai_enabled            boolean     NOT NULL DEFAULT false,   -- AC-29
    monthly_budget_rials  bigint,                               -- NULL = global default
    updated_at            timestamptz NOT NULL DEFAULT now(),
    updated_by            uuid,
    CONSTRAINT ai_owner_settings_budget CHECK (coalesce(monthly_budget_rials, 0) >= 0)
);

-- The exact text of every disclosure version, one row per language (B-3). The text comes from an immutable file in the
-- server build; the server adds the row at start and never changes it. Kept as long as the opt-ins that name it.
CREATE TABLE ai_disclosures (
    version     bigint      NOT NULL,            -- proto uint32
    language    text        NOT NULL,            -- 'fa', 'en', 'de'
    body        text        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (version, language),
    CONSTRAINT ai_disclosures_version CHECK (version BETWEEN 1 AND 4294967295),
    CONSTRAINT ai_disclosures_language CHECK (language ~ '^[a-z]{2,3}(-[A-Za-z0-9]{2,8})?$'),
    CONSTRAINT ai_disclosures_body_length CHECK (char_length(body) BETWEEN 1 AND 20000)
);
CREATE TRIGGER ai_disclosures_append_only BEFORE UPDATE OR DELETE ON ai_disclosures
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- The owner's opt-in per clinic (AC-39..41), and the separate one for voice (B-2). Both default off. Each keeps who,
-- when and the text that was shown. In force only while that person is still the clinic's owner (C-13). Turning AI off
-- turns voice off too, so voice always needs its own fresh yes. The history is in ai_audit.
CREATE TABLE ai_clinic_settings (
    clinic_id                  uuid        PRIMARY KEY REFERENCES clinics (id) ON DELETE CASCADE,
    ai_enabled                 boolean     NOT NULL DEFAULT false,
    disclosure_version         bigint,                               -- NULL = none yet (0 in the contract)
    disclosure_language        text,
    changed_by                 uuid        NOT NULL,                 -- no FK; the name is kept
    changed_by_name            text        NOT NULL,
    changed_at                 timestamptz NOT NULL DEFAULT now(),
    voice_enabled              boolean     NOT NULL DEFAULT false,
    voice_disclosure_version   bigint,
    voice_disclosure_language  text,
    voice_changed_by           uuid,
    voice_changed_by_name      text,
    voice_changed_at           timestamptz,
    CONSTRAINT ai_clinic_settings_disclosure_fkey FOREIGN KEY (disclosure_version, disclosure_language)
        REFERENCES ai_disclosures (version, language),
    CONSTRAINT ai_clinic_settings_voice_disclosure_fkey FOREIGN KEY (voice_disclosure_version, voice_disclosure_language)
        REFERENCES ai_disclosures (version, language),
    CONSTRAINT ai_clinic_settings_disclosure CHECK (
        (disclosure_version IS NULL) = (disclosure_language IS NULL)
        AND (NOT ai_enabled OR disclosure_version IS NOT NULL)),
    CONSTRAINT ai_clinic_settings_voice CHECK (
        (voice_disclosure_version IS NULL) = (voice_disclosure_language IS NULL)
        AND num_nonnulls(voice_changed_by, voice_changed_by_name, voice_changed_at) IN (0, 3)
        AND (NOT voice_enabled OR (ai_enabled AND voice_disclosure_version IS NOT NULL
                                   AND voice_changed_by IS NOT NULL))),
    CONSTRAINT ai_clinic_settings_name_length CHECK (
        char_length(changed_by_name) <= 200 AND char_length(voice_changed_by_name) <= 200)
);

-- Providers with an adapter in the build. No key or part of a key, ever (AC-3).
CREATE TABLE ai_providers (
    key                  text        PRIMARY KEY,
    enabled              boolean     NOT NULL DEFAULT false,
    is_default           boolean     NOT NULL DEFAULT false,
    last_check_status    text        NOT NULL DEFAULT 'missing_credentials',
    last_check_at        timestamptz,
    last_refresh_at      timestamptz,
    last_refresh_result  jsonb,      -- counts only: added, changed, removed, skipped
    updated_at           timestamptz NOT NULL DEFAULT now(),
    updated_by           uuid,
    CONSTRAINT ai_providers_key_format CHECK (key ~ '^[a-z][a-z0-9_]{1,31}$'),
    CONSTRAINT ai_providers_check_status CHECK (
        last_check_status IN ('configured', 'missing_credentials', 'disabled', 'connection_error')),
    CONSTRAINT ai_providers_refresh_result_size CHECK (pg_column_size(last_refresh_result) < 1024)
);
CREATE UNIQUE INDEX ai_providers_default_key ON ai_providers (is_default) WHERE is_default;
INSERT INTO ai_providers (key) VALUES ('avalai');

CREATE TABLE ai_models (
    id                         uuid        PRIMARY KEY DEFAULT uuidv7(),
    provider_key               text        NOT NULL REFERENCES ai_providers (key),
    model_key                  text        NOT NULL,
    owned_by                   text        NOT NULL DEFAULT '',
    mode                       text        NOT NULL,
    min_tier                   smallint,
    context_tokens             integer,
    max_output_tokens          integer,
    -- NULL = not stated = "Unknown" = unsupported for the router (AC-9).
    supports_vision            boolean,
    supports_function_calling  boolean,
    supports_parallel_tools    boolean,
    supports_response_schema   boolean,
    supports_prompt_caching    boolean,
    supports_transcription     boolean,
    -- Admin fields; a refresh never changes them (AC-11, AC-12). enabled = approved for clinic requests (AC-17).
    enabled                    boolean     NOT NULL DEFAULT false,
    accepted_audio_formats     text[]      NOT NULL DEFAULT '{}',   -- AC-16; empty = never used for audio
    first_seen_at              timestamptz NOT NULL DEFAULT now(),
    last_seen_at               timestamptz NOT NULL DEFAULT now(),
    missing_since              timestamptz,                         -- not listed: not routed, kept (AC-14)
    CONSTRAINT ai_models_provider_model_key UNIQUE (provider_key, model_key),
    CONSTRAINT ai_models_model_key_format CHECK (model_key ~ '^[A-Za-z0-9._:/-]{1,128}$'),
    CONSTRAINT ai_models_owned_by_format CHECK (owned_by ~ '^[A-Za-z0-9._ -]{0,64}$'),
    CONSTRAINT ai_models_mode CHECK (
        mode IN ('chat', 'transcription', 'decision', 'embedding', 'image', 'audio', 'other')),
    CONSTRAINT ai_models_audio_formats CHECK (
        accepted_audio_formats <@ ARRAY['audio/webm', 'audio/mpeg', 'audio/wav']),   -- RC-12, K-4, B-4
    CONSTRAINT ai_models_limits CHECK (
        coalesce(min_tier, 0) BETWEEN 0 AND 10
        AND coalesce(context_tokens, 1) BETWEEN 1 AND 100000000
        AND coalesce(max_output_tokens, 1) BETWEEN 1 AND 100000000)
);

-- Price history: a refresh adds a row only when a price differs from the latest (AC-13).
CREATE TABLE ai_model_prices (
    id                   uuid           PRIMARY KEY DEFAULT uuidv7(),
    model_id             uuid           NOT NULL REFERENCES ai_models (id),
    valid_from           timestamptz    NOT NULL DEFAULT now(),
    currency             text           NOT NULL DEFAULT 'USD',
    -- NULL = not priced, never 0 by default.
    input_per_1m         numeric(20,10),
    cached_input_per_1m  numeric(20,10),
    output_per_1m        numeric(20,10),
    audio_input_per_1m   numeric(20,10),
    audio_per_minute     numeric(20,10),
    image_input_per_1m   numeric(20,10),
    per_image            numeric(20,10),
    CONSTRAINT ai_model_prices_model_id_valid_from_key UNIQUE (model_id, valid_from),
    CONSTRAINT ai_model_prices_currency CHECK (currency = 'USD'),
    CONSTRAINT ai_model_prices_non_negative CHECK (
        coalesce(input_per_1m, 0) >= 0 AND coalesce(cached_input_per_1m, 0) >= 0
        AND coalesce(output_per_1m, 0) >= 0 AND coalesce(audio_input_per_1m, 0) >= 0
        AND coalesce(audio_per_minute, 0) >= 0 AND coalesce(image_input_per_1m, 0) >= 0
        AND coalesce(per_image, 0) >= 0),
    -- 'NaN' passes every ">= 0", because PostgreSQL sorts it above all numbers. The same check follows for all money.
    CONSTRAINT ai_model_prices_finite CHECK (
        greatest(input_per_1m, cached_input_per_1m, output_per_1m, audio_input_per_1m, audio_per_minute,
                 image_input_per_1m, per_image) < 'Infinity')
);
CREATE TRIGGER ai_model_prices_append_only BEFORE UPDATE OR DELETE ON ai_model_prices
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- One row per task (AC-19..27). Eligibility is checked by Go when saved and when used.
CREATE TABLE ai_routing_policies (
    task_type          text        PRIMARY KEY,
    mode               text        NOT NULL DEFAULT 'auto',
    fixed_model_id     uuid        REFERENCES ai_models (id),
    fallback_model_id  uuid        REFERENCES ai_models (id),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    updated_by         uuid,
    CONSTRAINT ai_routing_policies_task_type CHECK (task_type IN (
        'assistant_text', 'assistant_tools', 'vision', 'transcription', 'structured_output', 'decision')),
    CONSTRAINT ai_routing_policies_mode CHECK (
        (mode = 'auto' AND fixed_model_id IS NULL) OR (mode = 'fixed' AND fixed_model_id IS NOT NULL)),
    CONSTRAINT ai_routing_policies_fallback_differs CHECK (
        fallback_model_id IS NULL OR fallback_model_id IS DISTINCT FROM fixed_model_id)
);
INSERT INTO ai_routing_policies (task_type) VALUES
    ('assistant_text'), ('assistant_tools'), ('vision'), ('transcription'), ('structured_output'), ('decision');

-- Admin-set rate with history (AC-54). None ever set = turns refused. "Set this month's rate" = the latest
-- valid_from is before the start of the current Persian month.
CREATE TABLE ai_exchange_rates (
    id               uuid          PRIMARY KEY DEFAULT uuidv7(),
    valid_from       timestamptz   NOT NULL DEFAULT now(),
    rials_per_usd    numeric(20,6) NOT NULL,
    created_by       uuid          NOT NULL,
    created_by_name  text          NOT NULL,
    CONSTRAINT ai_exchange_rates_valid_from_key UNIQUE (valid_from),
    CONSTRAINT ai_exchange_rates_positive CHECK (rials_per_usd > 0 AND rials_per_usd < 'Infinity'),
    CONSTRAINT ai_exchange_rates_name_length CHECK (char_length(created_by_name) <= 200)
);
CREATE TRIGGER ai_exchange_rates_append_only BEFORE UPDATE OR DELETE ON ai_exchange_rates
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- Every admin, owner opt-in and automatic action (AC-101), written in the action's own transaction.
CREATE TABLE ai_audit (
    id           uuid        PRIMARY KEY DEFAULT uuidv7(),
    occurred_at  timestamptz NOT NULL DEFAULT now(),
    actor_type   text        NOT NULL,
    actor_id     uuid,                             -- no FK; NULL for the system
    actor_name   text        NOT NULL DEFAULT '',
    action       text        NOT NULL,             -- e.g. 'enable', 'finalize', 'trip_kill_switch'
    object_type  text        NOT NULL,
    object_id    text        NOT NULL DEFAULT '',
    old_value    jsonb,                            -- settings only, from Go structs; no secret, no content
    new_value    jsonb,
    reason       text        NOT NULL DEFAULT '',
    CONSTRAINT ai_audit_actor CHECK (
        actor_type IN ('admin', 'owner', 'system') AND (actor_type = 'system') = (actor_id IS NULL)),
    CONSTRAINT ai_audit_action_format CHECK (action ~ '^[a-z_]{1,48}$'),
    CONSTRAINT ai_audit_object_type CHECK (object_type IN (
        'provider', 'model', 'routing', 'limits', 'owner', 'clinic', 'exchange_rate', 'usage', 'export',
        'pricing', 'statement', 'adjustment', 'spend_check', 'payment_block')),
    -- Mandatory for every admin change (AC-101). Exempt: actions that change no setting (K-6).
    CONSTRAINT ai_audit_reason CHECK (
        char_length(reason) <= 500
        AND (actor_type <> 'admin' OR reason <> '' OR object_type = 'export'
             OR (object_type = 'provider' AND action IN ('check', 'refresh')))),
    CONSTRAINT ai_audit_lengths CHECK (char_length(actor_name) <= 200 AND char_length(object_id) <= 64),
    CONSTRAINT ai_audit_values_size CHECK (pg_column_size(old_value) < 8192 AND pg_column_size(new_value) < 8192)
);
CREATE INDEX ai_audit_occurred_at_idx ON ai_audit (occurred_at);                      -- Q17
CREATE INDEX ai_audit_object_idx ON ai_audit (object_type, object_id, occurred_at);   -- Q17
CREATE TRIGGER ai_audit_append_only BEFORE UPDATE OR DELETE ON ai_audit
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- +goose Down

DROP TABLE ai_audit;
DROP TABLE ai_exchange_rates;
DROP TABLE ai_routing_policies;
DROP TABLE ai_model_prices;
DROP TABLE ai_models;
DROP TABLE ai_providers;
DROP TABLE ai_clinic_settings;
DROP TABLE ai_disclosures;
DROP TABLE ai_owner_settings;
DROP TABLE ai_settings;
DROP FUNCTION ai_append_only();
