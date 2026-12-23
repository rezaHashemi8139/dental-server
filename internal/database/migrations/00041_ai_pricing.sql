-- AI gateway: the global pricing policy and owner overrides as immutable versions (AC-42..51).

-- +goose Up

-- Every save is a new row. One version sequence for global and overrides. All values are admin-only (AC-128).
CREATE TABLE ai_pricing_versions (
    id                              uuid          PRIMARY KEY DEFAULT uuidv7(),
    version_no                      integer       GENERATED ALWAYS AS IDENTITY,
    owner_user_id                   uuid,         -- NULL = global; no FK, history outlives the owner
    valid_from                      timestamptz   NOT NULL,
    mode                            text          NOT NULL,   -- 'inherit' = the override ends, global applies
    markup_percent                  numeric(9,4),
    multiplier                      numeric(12,6),
    rate_input_per_1m_rials         numeric(24,6),
    rate_cached_input_per_1m_rials  numeric(24,6),
    rate_output_per_1m_rials        numeric(24,6),
    rate_audio_per_minute_rials     numeric(24,6),
    rate_per_image_rials            numeric(24,6),
    below_cost_confirmed            boolean       NOT NULL DEFAULT false,   -- AC-46
    reason                          text          NOT NULL,
    created_by                      uuid          NOT NULL,
    created_by_name                 text          NOT NULL,
    created_at                      timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT ai_pricing_versions_version_no_key UNIQUE (version_no),
    CONSTRAINT ai_pricing_versions_valid_from CHECK (valid_from >= created_at - interval '1 minute'),   -- AC-47
    CONSTRAINT ai_pricing_versions_mode CHECK (
        mode IN ('markup', 'multiplier', 'custom_rates', 'inherit')
        AND (mode <> 'inherit' OR owner_user_id IS NOT NULL)),
    -- Exactly the active mode's values (AC-42, AC-44).
    CONSTRAINT ai_pricing_versions_mode_values CHECK (
        (markup_percent IS NOT NULL) = (mode = 'markup')
        AND (multiplier IS NOT NULL) = (mode = 'multiplier')
        AND num_nonnulls(rate_input_per_1m_rials, rate_cached_input_per_1m_rials, rate_output_per_1m_rials,
                         rate_audio_per_minute_rials, rate_per_image_rials)
            = CASE WHEN mode = 'custom_rates' THEN 5 ELSE 0 END),
    -- The same ranges as contract 2.2.
    CONSTRAINT ai_pricing_versions_ranges CHECK (
        coalesce(markup_percent, 0) > -100 AND coalesce(markup_percent, 0) <= 10000
        AND coalesce(multiplier, 1) > 0 AND coalesce(multiplier, 1) <= 1000
        AND coalesce(rate_input_per_1m_rials, 0) >= 0 AND coalesce(rate_cached_input_per_1m_rials, 0) >= 0
        AND coalesce(rate_output_per_1m_rials, 0) >= 0 AND coalesce(rate_audio_per_minute_rials, 0) >= 0
        AND coalesce(rate_per_image_rials, 0) >= 0),
    CONSTRAINT ai_pricing_versions_finite CHECK (
        greatest(markup_percent, multiplier, rate_input_per_1m_rials, rate_cached_input_per_1m_rials,
                 rate_output_per_1m_rials, rate_audio_per_minute_rials, rate_per_image_rials) < 'Infinity'),
    CONSTRAINT ai_pricing_versions_text_length CHECK (
        char_length(reason) BETWEEN 1 AND 500 AND char_length(created_by_name) <= 200)
);
CREATE INDEX ai_pricing_versions_owner_version_idx ON ai_pricing_versions (owner_user_id, version_no DESC);  -- Q7
CREATE TRIGGER ai_pricing_versions_append_only BEFORE UPDATE OR DELETE ON ai_pricing_versions
    FOR EACH ROW EXECUTE FUNCTION ai_append_only();

-- +goose Down

DROP TABLE ai_pricing_versions;
