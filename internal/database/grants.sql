-- What the running server's login, dental_app, may do (AC-130). It owns nothing and changes no schema; the login and
-- its password are made once per PostgreSQL cluster (roles.sql).
--
-- Not a migration: the owner applies the whole file after every migration run, in one transaction (migrate.go), so it
-- also repairs rights that drifted or are missing after a restore. A new table or view gives dental_app nothing until it
-- has a line here; grants_test.go fails without one. An insert-only table also belongs in insertOnlyTables (split.go).

REVOKE ALL ON ALL TABLES IN SCHEMA public FROM dental_app;      -- also removes column privileges
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM dental_app;
GRANT USAGE ON SCHEMA public TO dental_app;

-- Existing tables: as today, except the five logs below.
GRANT SELECT, INSERT, UPDATE, DELETE ON
    admin_sessions, admins, appointments, cities, clinic_members, clinic_patients, clinic_suppliers, clinics,
    installation_keys, installations, medical_alerts, patient_push_messages, patient_push_subscriptions, appointment_reminders,
    patient_sessions, patient_teeth, patients, payment_accounts, payments,
    plans, provinces, server_settings, sessions, subscriptions, suppliers, treatment_types, treatments, users
    TO dental_app;
-- Existing logs: insert-only. The first four say who looked at patient data (C-5a, R-009); employment events already
-- have a trigger.
GRANT SELECT, INSERT ON
    admin_patient_views, admin_treatment_views, admin_appointment_views, patient_history_views, employment_events
    TO dental_app;
GRANT SELECT ON goose_db_version TO dental_app;                 -- "migrations pending" check
GRANT USAGE ON SEQUENCE sync_revision_seq TO dental_app;

-- AI: insert-only. No UPDATE, no DELETE.
GRANT SELECT, INSERT ON
    ai_audit, ai_ledger, ai_provider_costs, ai_exchange_rates, ai_model_prices, ai_pricing_versions,
    ai_spend_checks, ai_statement_items, ai_trial_credits, ai_trial_credit_uses, ai_payment_block_lifts, ai_disclosures
    TO dental_app;

-- AI: read and insert, UPDATE of the named columns only.
GRANT SELECT, INSERT ON
    ai_owner_settings, ai_clinic_settings, ai_models, ai_conversations, ai_turns, ai_turn_states, ai_provider_calls,
    ai_cost_queue, ai_owner_month_spend, ai_daily_spend, ai_balances, ai_statements
    TO dental_app;
GRANT SELECT ON ai_settings, ai_providers, ai_routing_policies TO dental_app;      -- rows come from migrations
GRANT UPDATE (ai_enabled, ai_switched_by, ai_switched_by_id, ai_switched_at, decision_engine_enabled,
    default_monthly_budget_rials, daily_cost_cap_rials, budget_warn_percent, user_turns_per_minute,
    installation_open_turns, turn_max_provider_calls, turn_max_tool_calls, turn_max_images, turn_max_audio,
    turn_max_duration, call_max_output_tokens, spend_alarm_margin_rials, balance_floor_rials,
    unexplained_spend_trip_rials, spend_check_interval_minutes, provider_rate_band_percent, min_statement_rials,
    overdue_days, updated_at, updated_by) ON ai_settings TO dental_app;
GRANT UPDATE (enabled, is_default, last_check_status, last_check_at, last_refresh_at, last_refresh_result,
    updated_at, updated_by) ON ai_providers TO dental_app;
GRANT UPDATE (mode, fixed_model_id, fallback_model_id, updated_at, updated_by) ON ai_routing_policies TO dental_app;
GRANT UPDATE (ai_enabled, monthly_budget_rials, updated_at, updated_by) ON ai_owner_settings TO dental_app;
GRANT UPDATE (ai_enabled, disclosure_version, disclosure_language, changed_by, changed_by_name, changed_at,
    voice_enabled, voice_disclosure_version, voice_disclosure_language, voice_changed_by, voice_changed_by_name,
    voice_changed_at) ON ai_clinic_settings TO dental_app;
GRANT UPDATE (owned_by, mode, min_tier, context_tokens, max_output_tokens, supports_vision,
    supports_function_calling, supports_parallel_tools, supports_response_schema, supports_prompt_caching,
    supports_transcription, enabled, accepted_audio_formats, last_seen_at, missing_since) ON ai_models TO dental_app;
GRANT UPDATE (last_turn_at) ON ai_conversations TO dental_app;
GRANT UPDATE (request_hmac, status, step, provider_call_count, tool_call_count, failure_reason, updated_at,
    completed_at) ON ai_turns TO dental_app;
GRANT UPDATE (holds, sealed, step, expires_at, updated_at) ON ai_turn_states TO dental_app;
GRANT UPDATE (status, error_category, http_status, provider_request_id, input_tokens, cached_input_tokens,
    output_tokens, reasoning_tokens, total_tokens, audio_ms, image_count, latency_ms, est_cost_usd, est_cost_rials,
    cost_status, cost_rials, charge_rials, rials_per_usd, rate_source, completed_at)
    ON ai_provider_calls TO dental_app;
GRANT UPDATE (attempts, next_attempt_at, lease_until, last_error) ON ai_cost_queue TO dental_app;
GRANT UPDATE (reserved_charge_rials, charge_rials, cost_rials, calls, updated_at) ON ai_owner_month_spend TO dental_app;
GRANT UPDATE (reserved_cost_rials, cost_rials, calls, updated_at) ON ai_daily_spend TO dental_app;
GRANT UPDATE (credited_rials, charged_rials, reserved_rials, updated_at) ON ai_balances TO dental_app;
GRANT UPDATE (owner_full_name, owner_username, status, number, charges_rials, adjustments_rials, trial_credit_rials,
    total_due_rials, carried_to_next_rials, unused_credit_rials, provider_cost_rials, exact_lines, estimated_lines,
    pending_lines, held_lines, failed_lines, finalized_with_estimates, finalized_at, finalized_by, paid_amount_rials,
    paid_at, payment_reference, paid_by, void_reason, voided_at, voided_by, updated_at) ON ai_statements TO dental_app;

-- AI: the only three deletes. Conversations cascade to turns, calls and costs; a call younger than 24 months stops it.
GRANT DELETE ON ai_conversations, ai_turn_states, ai_cost_queue TO dental_app;
GRANT USAGE ON SEQUENCE ai_statement_number_seq TO dental_app;
GRANT SELECT ON ai_owner_balances, ai_owner_budgets, ai_owner_trial_credits, ai_owner_month_charges, ai_owner_month_adjustments, ai_owner_statements,
    ai_owner_statement_lines TO dental_app;
