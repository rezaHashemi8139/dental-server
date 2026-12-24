package database

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// id returns a fixed test id.
func id(n int) string { return fmt.Sprintf("00000000-0000-7000-8000-%012d", n) }

// q returns the id as an SQL literal.
func q(n int) string { return "'" + id(n) + "'" }

// The rows of the fixture.
const (
	owner1 = iota + 1
	clinic1
	installation1
	subscription1
	admin1
	model1
	price1
	rate1
	pricing1
	conversation1
	turn1
	call1 // completed, cost pending
	call2 // in flight
	statement1
)

// The billing month of the fixture: Azar 1405, already over.
const (
	monthStart = "'2026-11-22 00:00+03:30'"
	monthEnd   = "'2026-12-22 00:00+03:30'"
	inMonth    = "'2026-12-01 12:00+03:30'"
	afterMonth = "'2026-12-22 00:10+03:30'"
	nextStart  = "'2026-12-22 00:00+03:30'"
	nextEnd    = "'2027-01-21 00:00+03:30'"
)

// row is a table row as column -> SQL expression.
type row map[string]string

// with returns a copy of r with the columns of the others set.
func (r row) with(others ...row) row {
	out := maps.Clone(r)
	for _, other := range others {
		maps.Copy(out, other)
	}
	return out
}

// insert returns the INSERT statement of r.
func (r row) insert(table string) string {
	columns := slices.Sorted(maps.Keys(r))
	values := make([]string, len(columns))
	for i, c := range columns {
		values[i] = r[c]
	}
	return "INSERT INTO " + table + " (" + strings.Join(columns, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
}

// callAttribution is the part of a call and a turn that says whose it is.
var callAttribution = row{
	"owner_user_id": q(owner1), "subscription_id": q(subscription1), "clinic_id": q(clinic1),
	"installation_id": q(installation1), "user_id": q(owner1),
}

// done completes a call: AvalAI's documented example of 0.0000135 USD at 1,150,000 rials.
var done = row{
	"status": "'succeeded'", "completed_at": inMonth, "est_cost_usd": "0.0000135", "est_cost_rials": "15.525",
	"cost_status": "'pending'", "cost_rials": "15.525", "charge_rials": "20.1825", "rials_per_usd": "1150000",
	"rate_source": "'admin'",
}

// failed completes a call that is not charged.
var failed = done.with(row{"status": "'failed'", "error_category": "'timeout'", "charge_rials": "0"})

// totals are the 15 fields of a finalized statement, for a month without any entry.
var totals = row{
	"number": "1", "charges_rials": "0", "adjustments_rials": "0", "trial_credit_rials": "0", "total_due_rials": "0",
	"carried_to_next_rials": "0", "unused_credit_rials": "0", "provider_cost_rials": "0", "exact_lines": "0",
	"estimated_lines": "0", "pending_lines": "0", "held_lines": "0", "failed_lines": "0", "finalized_at": afterMonth,
	"finalized_by": q(admin1),
}

// valid holds one row for every AI table that can be added to the fixture as it is.
// ai_settings and ai_routing_policies have all their rows already.
var valid = map[string]row{
	"ai_owner_settings":  {"owner_user_id": q(owner1)},
	"ai_disclosures":     {"version": "2", "language": "'en'", "body": "'Text'"},
	"ai_clinic_settings": {"clinic_id": q(clinic1), "changed_by": q(owner1), "changed_by_name": "'Owner'"},
	"ai_providers":       {"key": "'other'"},
	"ai_models":          {"provider_key": "'avalai'", "model_key": "'test/model-2'", "mode": "'chat'"},
	"ai_model_prices":    {"model_id": q(model1), "valid_from": "'2026-02-01 00:00+00'", "input_per_1m": "0.15"},
	"ai_exchange_rates": {
		"valid_from": "'2026-02-01 00:00+00'", "rials_per_usd": "1150000", "created_by": q(admin1), "created_by_name": "'Admin'"},
	"ai_audit": {"actor_type": "'system'", "action": "'trip_kill_switch'", "object_type": "'spend_check'"},
	"ai_pricing_versions": {
		"valid_from": "now()", "mode": "'markup'", "markup_percent": "30", "reason": "'Test'", "created_by": q(admin1),
		"created_by_name": "'Admin'"},
	"ai_conversations": {"id": q(100), "installation_id": q(installation1), "user_id": q(owner1)},
	"ai_turns": callAttribution.with(row{
		"client_turn_id": q(101), "conversation_id": q(conversation1), "owner_name": "'Owner'", "clinic_name": "'Clinic'",
		"installation_name": "'PC'", "user_name": "'Owner'", "client_role_id": "'manager'", "user_is_owner": "true",
		"user_is_clinic_admin": "true", "user_is_doctor": "false", "tool_catalog_version": "1", "has_text": "true"}),
	"ai_turn_states": {
		"turn_id": q(turn1), "sealed": `'\x00'`, "step": "0", "expires_at": "now() + interval '30 minutes'",
		"hard_expires_at": "now() + interval '60 minutes'"},
	"ai_provider_calls": callAttribution.with(row{
		"turn_id": q(turn1), "attempt_no": "9", "provider_key": "'avalai'", "model_id": q(model1),
		"task_type": "'assistant_text'", "operation": "'chat'", "routing": "'{}'", "client_request_id": "gen_random_uuid()",
		"max_output_tokens": "4096", "model_price_id": q(price1), "admin_rate_id": q(rate1),
		"pricing_version_id": q(pricing1), "reserved_cost_rials": "100", "reserved_charge_rials": "130",
		"created_at": inMonth}),
	"ai_provider_costs": {
		"provider_call_id": q(call1), "amount_usd": "0.0000135", "currency": "'UNIT'", "paid_unit": "0.0000135",
		"paid_irt": "0", "paid_grant_irt": "1.55", "paid_source": "'credit_package'", "rate_source": "'admin'",
		"rials_per_usd": "1150000", "cost_rials": "15.525"},
	"ai_cost_queue": {
		"provider_call_id": q(call1), "provider_key": "'avalai'", "provider_request_id": "'request-1'",
		"next_attempt_at": "now()"},
	"ai_owner_month_spend": {"owner_user_id": q(owner1), "period_start": monthStart},
	"ai_daily_spend":       {"day": "'2026-12-01'"},
	"ai_balances":          {"owner_user_id": q(owner1)},
	"ai_spend_checks": {
		"outcome": "'ok'", "run_by": "'system'", "balance_rials": "1000000", "window_to": "now()"},
	"ai_statements": {
		"owner_user_id": q(owner1), "owner_full_name": "'Owner'", "owner_username": "'owner'", "jalali_year": "1405",
		"jalali_month": "10", "period_start": nextStart, "period_end": nextEnd, "status": "'draft'"},
	"ai_ledger": {
		"owner_user_id": q(owner1), "period_start": monthStart, "entry_type": "'admin_debit'", "charge_rials": "100",
		"created_by": q(admin1), "reason": "'Test'", "occurred_at": inMonth, "request_id": "uuidv7()"},
	"ai_trial_credits": {
		"owner_user_id": q(admin1), "amount_rials": "1000", "reason": "'Test'", "granted_by": q(admin1), "request_id": "uuidv7()"},
	"ai_trial_credit_uses": {"statement_id": q(statement1), "owner_user_id": q(owner1), "amount_rials": "10"},
	"ai_payment_block_lifts": {
		"statement_id": q(statement1), "owner_user_id": q(owner1), "reason": "'Test'", "lifted_by": q(admin1)},
	"ai_statement_items": {
		"statement_id": q(statement1), "line_no": "1", "kind": "'request_group'", "group_key": "'text_voice'",
		"charge_rials": "0"},
}

// fixture adds one owner with a clinic, a model with price and rate, a conversation with a
// completed and a running call, and the owner's provisional statement of the month.
func fixture(t *testing.T, tx querier) {
	t.Helper()
	exec(t, tx, `INSERT INTO users (id, username, password_hash, full_name) VALUES ($1, 'ai-test-owner', 'x', 'Owner')`, id(owner1))
	exec(t, tx, `INSERT INTO clinics (id, name, license_number, phone, city, address, owner_id)
		VALUES ($1, 'Clinic', 'AI-TEST-1', '', '', '', $2)`, id(clinic1), id(owner1))
	exec(t, tx, valid["ai_disclosures"].with(row{"version": "1"}).insert("ai_disclosures"))
	exec(t, tx, valid["ai_models"].with(row{"id": q(model1), "model_key": "'test/model-1'"}).insert("ai_models"))
	exec(t, tx, valid["ai_model_prices"].with(row{"id": q(price1), "valid_from": "'2026-01-01 00:00+00'"}).insert("ai_model_prices"))
	exec(t, tx, valid["ai_exchange_rates"].with(row{"id": q(rate1), "valid_from": "'2026-01-01 00:00+00'"}).insert("ai_exchange_rates"))
	exec(t, tx, valid["ai_pricing_versions"].with(row{"id": q(pricing1)}).insert("ai_pricing_versions"))
	exec(t, tx, valid["ai_conversations"].with(row{
		"id": q(conversation1), "created_at": inMonth, "last_turn_at": inMonth}).insert("ai_conversations"))
	exec(t, tx, valid["ai_turns"].with(row{
		"id": q(turn1), "client_turn_id": q(turn1), "request_hmac": `'\x` + strings.Repeat("ab", 32) + "'"}).insert("ai_turns"))
	exec(t, tx, valid["ai_provider_calls"].with(done, row{
		"id": q(call1), "attempt_no": "1", "provider_request_id": "'request-1'"}).insert("ai_provider_calls"))
	exec(t, tx, valid["ai_provider_calls"].with(row{"id": q(call2), "attempt_no": "2"}).insert("ai_provider_calls"))
	exec(t, tx, valid["ai_statements"].with(row{
		"id": q(statement1), "jalali_month": "9", "period_start": monthStart, "period_end": monthEnd}).insert("ai_statements"))
	exec(t, tx, `UPDATE ai_statements SET status = 'provisional', updated_at = `+afterMonth+` WHERE id = $1`, id(statement1))
	exec(t, tx, `INSERT INTO ai_trial_credits (owner_user_id, amount_rials, reason, granted_by, request_id) VALUES ($1, 100, 'Test', $2, uuidv7())`,
		id(owner1), id(admin1))
}

// begins a transaction with the fixture in it.
func beginAI(t *testing.T) pgx.Tx {
	t.Helper()
	tx := begin(t, openTestDB(t))
	fixture(t, tx)
	return tx
}

// Every CHECK of the AI tables refuses what it is there for. The rows differ from a valid
// one only in what is named here. The triggers are off, so that the CHECKs answer.
func TestAIChecks(t *testing.T) {
	tx := beginAI(t)
	for table := range valid {
		exec(t, tx, "ALTER TABLE "+table+" DISABLE TRIGGER USER")
	}

	long := func(n int) string { return fmt.Sprintf("repeat('x', %d)", n) }
	big := "jsonb_build_object('a', repeat('x', 9000))"
	hold := func(reasons ...string) row {
		return row{"hold_reasons": "ARRAY['" + strings.Join(reasons, "', '") + "']"}
	}
	tripped := row{"outcome": "'tripped'", "alerts": "ARRAY['kill_switch_tripped']", "trip_rials": "100"}
	null, nan := "NULL", "'NaN'"

	refusals := []struct {
		constraint string // starts with the table's name
		table      string
		set        row
	}{
		{"budget", "ai_owner_settings", row{"monthly_budget_rials": "-1"}},

		{"version", "ai_disclosures", row{"version": "0"}},
		{"language", "ai_disclosures", row{"language": "'Farsi'"}},
		{"body_length", "ai_disclosures", row{"body": "''"}},

		{"disclosure", "ai_clinic_settings", row{"ai_enabled": "true"}},
		{"disclosure", "ai_clinic_settings", row{"disclosure_version": "1"}},
		// Voice without AI, without its own text, and without a name (B-2, E-3).
		{"voice", "ai_clinic_settings", row{"voice_enabled": "true", "voice_disclosure_version": "1", "voice_disclosure_language": "'en'",
			"voice_changed_by": q(owner1), "voice_changed_by_name": "'Owner'", "voice_changed_at": "now()"}},
		{"voice", "ai_clinic_settings", row{"ai_enabled": "true", "disclosure_version": "1", "disclosure_language": "'en'",
			"voice_enabled": "true", "voice_changed_by": q(owner1), "voice_changed_by_name": "'Owner'", "voice_changed_at": "now()"}},
		{"voice", "ai_clinic_settings", row{"voice_changed_by": q(owner1)}},
		{"name_length", "ai_clinic_settings", row{"changed_by_name": long(201)}},

		{"key_format", "ai_providers", row{"key": "'Avalai'"}},
		{"check_status", "ai_providers", row{"last_check_status": "'fine'"}},
		{"refresh_result_size", "ai_providers", row{"last_refresh_result": big}},

		{"model_key_format", "ai_models", row{"model_key": "'a b'"}},
		{"owned_by_format", "ai_models", row{"owned_by": "'<b>'"}},
		{"mode", "ai_models", row{"mode": "'video'"}},
		{"audio_formats", "ai_models", row{"accepted_audio_formats": "ARRAY['audio/wav', 'audio/ogg']"}},
		{"limits", "ai_models", row{"context_tokens": "0"}},

		{"currency", "ai_model_prices", row{"currency": "'EUR'"}},
		{"non_negative", "ai_model_prices", row{"per_image": "-0.1"}},
		{"finite", "ai_model_prices", row{"audio_per_minute": nan}},

		{"positive", "ai_exchange_rates", row{"rials_per_usd": "0"}},
		{"positive", "ai_exchange_rates", row{"rials_per_usd": nan}},
		{"name_length", "ai_exchange_rates", row{"created_by_name": long(201)}},

		{"actor", "ai_audit", row{"actor_type": "'owner'"}},
		{"action_format", "ai_audit", row{"action": "'Trip!'"}},
		{"object_type", "ai_audit", row{"object_type": "'patient'"}},
		{"reason", "ai_audit", row{"actor_type": "'admin'", "actor_id": q(admin1)}},
		{"reason", "ai_audit", row{"actor_type": "'admin'", "actor_id": q(admin1), "object_type": "'model'", "action": "'refresh'"}},
		{"lengths", "ai_audit", row{"object_id": long(65)}},
		{"values_size", "ai_audit", row{"new_value": big}},

		{"valid_from", "ai_pricing_versions", row{"valid_from": "now() - interval '2 minutes'"}},
		{"mode", "ai_pricing_versions", row{"mode": "'inherit'", "markup_percent": null}},
		{"mode_values", "ai_pricing_versions", row{"multiplier": "1.3"}},
		{"mode_values", "ai_pricing_versions", row{"mode": "'custom_rates'", "markup_percent": null, "rate_input_per_1m_rials": "1"}},
		{"ranges", "ai_pricing_versions", row{"markup_percent": "-100"}},
		{"finite", "ai_pricing_versions", row{"mode": "'custom_rates'", "markup_percent": null, "rate_input_per_1m_rials": nan,
			"rate_cached_input_per_1m_rials": "1", "rate_output_per_1m_rials": "1", "rate_audio_per_minute_rials": "1",
			"rate_per_image_rials": "1"}},
		{"text_length", "ai_pricing_versions", row{"reason": "''"}},

		{"last_turn_at", "ai_conversations", row{"last_turn_at": "now() - interval '1 day'"}},

		{"names_length", "ai_turns", row{"clinic_name": long(256)}},
		{"client_role", "ai_turns", row{"client_role_id": "'Reception'"}}, // never a role's name (C-13)
		{"request_hmac_length", "ai_turns", row{"request_hmac": `'\x00'`}},
		{"tool_catalog_version_range", "ai_turns", row{"tool_catalog_version": "-1"}},
		{"input_present", "ai_turns", row{"has_text": "false"}},
		{"counts", "ai_turns", row{"audio_count": "2"}},
		{"status", "ai_turns", row{"status": "'paused'", "completed_at": "now()"}},
		{"failure_reason", "ai_turns", row{"status": "'failed'", "completed_at": "now()", "failure_reason": "'Some text'"}},
		{"failure_reason", "ai_turns", row{"status": "'failed'", "completed_at": "now()"}},
		{"completed_at", "ai_turns", row{"completed_at": "now()"}},

		{"holds", "ai_turn_states", row{"holds": "'failed'"}},
		{"holds", "ai_turn_states", row{"sealed": null}},
		{"sealed_size", "ai_turn_states", row{"sealed": "convert_to(repeat('x', 33554433), 'UTF8')"}},
		{"expiry", "ai_turn_states", row{"expires_at": "now() + interval '61 minutes'"}},

		{"task_type", "ai_provider_calls", row{"task_type": "'chat'"}},
		{"operation", "ai_provider_calls", row{"operation": "'embedding'"}},
		// No transcription without its length, none over 3 minutes, and no length on anything else (C-2).
		{"input_audio", "ai_provider_calls", row{"operation": "'transcription'"}},
		{"input_audio", "ai_provider_calls", row{"operation": "'transcription'", "input_audio_ms": "180001"}},
		{"input_audio", "ai_provider_calls", row{"operation": "'transcription'", "input_audio_ms": "0"}},
		{"input_audio", "ai_provider_calls", row{"input_audio_ms": "1000"}},
		{"routing_size", "ai_provider_calls", row{"routing": big}},
		{"provider_request_id_format", "ai_provider_calls", row{"provider_request_id": "'a b'"}},
		{"status", "ai_provider_calls", failed.with(row{"status": "'lost'", "error_category": null})},
		{"error_category", "ai_provider_calls", failed.with(row{"error_category": "'text of the provider'"})},
		{"error_when_failed", "ai_provider_calls", failed.with(row{"error_category": null})},
		{"cost_status", "ai_provider_calls", done.with(row{"cost_status": "'guess'"})},
		{"rate_source", "ai_provider_calls", done.with(row{"rate_source": "'account'"})},
		{"completed", "ai_provider_calls", row{"status": "'succeeded'"}},
		{"completed", "ai_provider_calls", row{"cost_rials": "1"}},
		{"only_success_charged", "ai_provider_calls", failed.with(row{"charge_rials": "1"})},
		{"provider_rate_is_exact", "ai_provider_calls", done.with(row{"rate_source": "'provider'"})},
		{"non_negative", "ai_provider_calls", row{"reserved_cost_rials": "-1"}},
		{"finite", "ai_provider_calls", row{"reserved_charge_rials": nan}},

		{"formats", "ai_provider_costs", row{"currency": "'EUR'"}},
		{"finite", "ai_provider_costs", row{"paid_unit": nan}},
		{"rate_rule", "ai_provider_costs", row{"cost_rials": "15.5"}},
		{"always_held", "ai_provider_costs", hold("other")},

		{"attempts", "ai_cost_queue", row{"attempts": "-1"}},
		{"last_error", "ai_cost_queue", row{"last_error": "'text of the provider'"}},

		{"non_negative", "ai_balances", row{"reserved_rials": "-0.000001"}},
		{"finite", "ai_balances", row{"credited_rials": nan}},
		{"balance_clinic", "ai_provider_calls", row{"balance_clinic_id": q(owner1)}},
		{"balance_clinic", "ai_ledger", row{"entry_type": "'carry_over'", "created_by": null, "request_id": "NULL", "balance_clinic_id": q(clinic1),
			"from_period_start": "'2026-10-23 00:00+03:30'", "from_statement_id": q(statement1)}},
		{"amounts", "ai_ledger", row{"entry_type": "'top_up'"}},
		{"non_negative", "ai_owner_month_spend", row{"reserved_charge_rials": "-0.000001"}},
		{"finite", "ai_owner_month_spend", row{"charge_rials": nan}},
		{"non_negative", "ai_daily_spend", row{"reserved_cost_rials": "-0.000001"}},
		{"finite", "ai_daily_spend", row{"cost_rials": nan}},

		{"outcome", "ai_spend_checks", row{"outcome": "'unknown'"}},
		{"run_by", "ai_spend_checks", row{"run_by": "'admin'"}},
		{"errors", "ai_spend_checks", row{"outcome": "'failed'", "balance_rials": null, "window_to": null, "error_category": "'other'"}},
		{"balance", "ai_spend_checks", row{"balance_rials": null}},
		{"window", "ai_spend_checks", row{"window_to": null}},
		{"window", "ai_spend_checks", row{"window_from": "now() + interval '1 minute'"}},
		{"alerts", "ai_spend_checks", row{"alerts": "ARRAY['other']"}},
		{"amounts", "ai_spend_checks", row{"unexplained_rials": "-1"}},
		{"finite", "ai_spend_checks", row{"balance_drop_rials": nan}},
		// A trip proves itself: a reason, above the limit, or refused by AvalAI (C-1).
		{"tripped", "ai_spend_checks", tripped},
		{"tripped", "ai_spend_checks", tripped.with(row{"trip_reason": "'window'", "unexplained_rials": "100"})},
		{"tripped", "ai_spend_checks", tripped.with(row{"trip_reason": "'day'", "unexplained_rials": "200"})},
		{"tripped", "ai_spend_checks", tripped.with(row{"trip_reason": "'blocked'"})},
		{"tripped", "ai_spend_checks", tripped.with(row{"trip_reason": "'blocked'", "list_error": "'unavailable'", "window_to": null})},
		{"tripped", "ai_spend_checks", row{"trip_reason": "'day'", "trip_rials": "1", "unexplained_24h_rials": "2"}},

		{"month", "ai_statements", row{"jalali_month": "13"}},
		{"period", "ai_statements", row{"period_end": "'2027-02-21 00:00+03:30'"}},
		{"names_length", "ai_statements", row{"owner_username": long(256)}},
		{"status", "ai_statements", totals.with(row{"status": "'open'"})},
		{"finalized_fields", "ai_statements", row{"status": "'finalized'"}},
		{"finalized_fields", "ai_statements", row{"number": "1"}},
		{"amounts", "ai_statements", totals.with(row{"status": "'finalized'", "total_due_rials": "-1"})},
		{"amounts", "ai_statements", totals.with(row{"status": "'finalized'", "carried_to_next_rials": "5"})},
		{"paid_fields", "ai_statements", totals.with(row{"status": "'paid'"})},
		// Full payment only (AC-94).
		{"paid_fields", "ai_statements", totals.with(row{"status": "'paid'", "total_due_rials": "10", "paid_amount_rials": "9",
			"paid_at": "now()", "payment_reference": "'R1'", "paid_by": q(admin1)})},
		{"void_fields", "ai_statements", totals.with(row{"status": "'void'"})},

		{"entry_type", "ai_ledger", row{"entry_type": "'turn_fee'", "created_by": null}},
		{"call_entries", "ai_ledger", row{"entry_type": "'charge'", "created_by": null}},
		{"admin_entries", "ai_ledger", row{"reason": "''"}},
		{"admin_entries", "ai_ledger", row{"created_by": null}},
		{"from", "ai_ledger", row{"from_period_start": "'2026-10-23 00:00+03:30'"}},
		{"amounts", "ai_ledger", row{"charge_rials": "-1"}},
		{"amounts", "ai_ledger", row{"entry_type": "'admin_credit'"}},
		{"request", "ai_ledger", row{"request_id": "NULL"}},
		{"request", "ai_trial_credits", row{"request_id": "NULL"}},
		{"amounts", "ai_ledger", row{"charge_rials": "0.5"}},
		{"finite", "ai_ledger", row{"charge_rials": nan}},

		{"values", "ai_trial_credits", row{"amount_rials": "0"}},
		{"amount", "ai_trial_credit_uses", row{"amount_rials": "0"}},
		{"reason_length", "ai_payment_block_lifts", row{"reason": "''"}},
		{"kind", "ai_statement_items", row{"kind": "'voice'"}}, // no line for voice alone (C-12)
		{"values", "ai_statement_items", row{"calls": "-1"}},
		{"values", "ai_statement_items", row{"from_period_start": monthStart}},
		{"finite", "ai_statement_items", row{"charge_rials": nan}},
	}
	seen := map[string]bool{}
	for _, r := range refusals {
		name := r.table + "_" + r.constraint
		seen[name] = true
		refused(t, tx, name, valid[r.table].with(r.set).insert(r.table))
	}

	// The two tables whose rows come from the migration.
	for _, r := range []struct{ constraint, sql string }{
		{"ai_settings_single_row", `UPDATE ai_settings SET id = false`},
		{"ai_settings_switched_by", `UPDATE ai_settings SET ai_switched_by = 'owner'`},
		{"ai_settings_amounts", `UPDATE ai_settings SET daily_cost_cap_rials = 0`},
		{"ai_settings_limits", `UPDATE ai_settings SET turn_max_duration = '111 seconds'`},
		{"ai_settings_spend_check_interval", `UPDATE ai_settings SET spend_check_interval_minutes = 4`},
		{"ai_settings_rate_band", `UPDATE ai_settings SET provider_rate_band_percent = 0`},
		{"ai_settings_overdue_days", `UPDATE ai_settings SET overdue_days = 0`},
		{"ai_settings_ttls", `UPDATE ai_settings SET turn_state_max_ttl = '61 minutes'`}, // C-3
		{"ai_routing_policies_task_type", `UPDATE ai_routing_policies SET task_type = 'other' WHERE task_type = 'vision'`},
		{"ai_routing_policies_mode", `UPDATE ai_routing_policies SET mode = 'fixed' WHERE task_type = 'vision'`},
		{"ai_routing_policies_fallback_differs", `UPDATE ai_routing_policies SET mode = 'fixed', fixed_model_id = ` + q(model1) +
			`, fallback_model_id = ` + q(model1) + ` WHERE task_type = 'vision'`},
	} {
		seen[r.constraint] = true
		refused(t, tx, r.constraint, r.sql)
	}
	refused(t, tx, "ai_settings_pkey", `INSERT INTO ai_settings DEFAULT VALUES`)

	// Rows that look similar and are allowed.
	for _, r := range []struct {
		table string
		set   row
	}{
		{"ai_audit", row{"actor_type": "'admin'", "actor_id": q(admin1), "object_type": "'provider'", "action": "'refresh'"}},
		{"ai_clinic_settings", row{"ai_enabled": "true", "disclosure_version": "1", "disclosure_language": "'en'",
			"voice_enabled": "true", "voice_disclosure_version": "1", "voice_disclosure_language": "'en'",
			"voice_changed_by": q(owner1), "voice_changed_by_name": "'Owner'", "voice_changed_at": "now()"}},
		{"ai_provider_calls", row{"operation": "'transcription'", "input_audio_ms": "180000", "task_type": "'transcription'"}},
		{"ai_provider_calls", failed.with(row{"status": "'unknown_outcome'", "error_category": null, "cost_status": "'estimated'"})},
		{"ai_spend_checks", tripped.with(row{"trip_reason": "'window'", "unexplained_rials": "101"})},
		{"ai_spend_checks", tripped.with(row{"trip_reason": "'day'", "unexplained_24h_rials": "101"})},
		{"ai_spend_checks", tripped.with(row{"trip_reason": "'blocked'", "balance_rials": null, "window_to": null, "error_category": "'refused'"})},
		// The list failed, the balance is judged all the same (C-1a).
		{"ai_spend_checks", tripped.with(row{"trip_reason": "'day'", "unexplained_24h_rials": "101", "window_to": null, "list_error": "'unavailable'"})},
	} {
		insertAndUndo(t, tx, r.table, valid[r.table].with(r.set))
	}

	for _, name := range queryAll[string](t, tx, `
		SELECT conname::text FROM pg_constraint
		WHERE contype = 'c' AND connamespace = 'public'::regnamespace AND conrelid::regclass::text LIKE 'ai\_%' ORDER BY 1`) {
		if !seen[name] {
			t.Errorf("no test for the CHECK %s", name)
		}
	}
}

// insertAndUndo inserts r, which must be accepted, and rolls it back.
func insertAndUndo(t *testing.T, tx pgx.Tx, table string, r row) {
	t.Helper()
	undo := fmt.Errorf("undo")
	err := pgx.BeginFunc(t.Context(), tx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), r.insert(table)); err != nil {
			return err
		}
		return undo
	})
	if err != undo {
		t.Errorf("want accepted: %v\n%s", err, r.insert(table))
	}
}

// Every valid row is accepted with the triggers on, so a refusal above has only the reason named there.
func TestAIValidRows(t *testing.T) {
	tx := beginAI(t)
	for table, r := range valid {
		insertAndUndo(t, tx, table, r)
	}
}

// The rate rule of contract 6.4 (AC-54, AC-82, D-098, D-101) for ten payments, one per case:
// what is stored, and which reasons must hold it.
func TestAIRateRule(t *testing.T) {
	tx := beginAI(t)
	const adminRate = "1150000"
	payments := []struct {
		name                        string
		unit, paid, grant, source   string
		rateSource, rate, costRials string
		reasons                     string // as an SQL array
	}{
		// AvalAI's three documented examples (the third is a summary, used here as one payment).
		{"dollar credit", "0.0000066", "0", "0", "credit", "admin", adminRate, "7.59", "{}"},
		{"package below 20 toman", "0.0000135", "0", "1.55", "credit_package", "admin", adminRate, "15.525", "{}"},
		{"toman and grant", "0.0146689", "131.73", "1552.85", "grant", "provider", "1148402.402361", "16845.8", "{}"},
		{"19.99 toman", "0.0001", "19.99", "0", "balance", "admin", adminRate, "115", "{}"},
		{"20 toman", "0.0001", "20", "0", "balance", "provider", "2000000", "200", "{rate_outside_band}"},
		{"mixed", "0.001", "50", "0", "credit", "admin", adminRate, "1150", "{mixed_payment}"},
		{"mixed below 20 toman", "0.001", "5", "0", "credit", "admin", adminRate, "1150", "{mixed_payment}"},
		{"negative", "0.001", "-5", "0", "balance", "admin", adminRate, "1150", "{negative}"},
		{"toman without a unit", "0", "30", "0", "balance", "admin", adminRate, "0", "{no_unit}"},
		{"unknown source", "0.001", "115", "0", "voucher", "provider", "1150000", "1150", "{unknown_source}"},
	}
	cost := func(unit, paid, grant, source, rateSource, rate, rials, reasons string) row {
		return valid["ai_provider_costs"].with(row{
			"amount_usd": unit, "paid_irt": paid, "paid_grant_irt": grant, "paid_source": "'" + source + "'",
			"rate_source": "'" + rateSource + "'", "rials_per_usd": rate, "cost_rials": rials, "hold_reasons": "'" + reasons + "'"})
	}
	for _, p := range payments {
		insertAndUndo(t, tx, "ai_provider_costs", cost(p.unit, p.paid, p.grant, p.source, p.rateSource, p.rate, p.costRials, p.reasons))

		// The other rate, another cost.
		other := "provider"
		if p.rateSource == "provider" {
			other = "admin"
		}
		refused(t, tx, "ai_provider_costs_rate_rule", cost(p.unit, p.paid, p.grant, p.source, "admin", adminRate,
			p.costRials+" + 0.000001", withoutBand(p.reasons)).insert("ai_provider_costs"))
		wrong := cost(p.unit, p.paid, p.grant, p.source, other, adminRate, "round("+p.unit+" * "+adminRate+", 6)", withoutBand(p.reasons))
		refused(t, tx, "ai_provider_costs_rate_rule", wrong.insert("ai_provider_costs"))

		// A reason left out, and one that is not true.
		if must := withoutBand(p.reasons); must != "{}" {
			refused(t, tx, "ai_provider_costs_always_held",
				cost(p.unit, p.paid, p.grant, p.source, p.rateSource, p.rate, p.costRials, "{}").insert("ai_provider_costs"))
		}
		for _, reason := range []string{"negative", "mixed_payment", "no_unit", "unknown_source"} {
			if strings.Contains(p.reasons, reason) {
				continue
			}
			reasons := strings.TrimSuffix(strings.TrimSuffix(p.reasons, "}")+","+reason, "}") + "}"
			refused(t, tx, "ai_provider_costs_always_held", cost(p.unit, p.paid, p.grant, p.source, p.rateSource, p.rate,
				p.costRials, strings.Replace(reasons, "{,", "{", 1)).insert("ai_provider_costs"))
		}
	}

	// Two reasons at once: source credit, no unit, toman paid.
	insertAndUndo(t, tx, "ai_provider_costs", cost("0", "30", "0", "credit", "admin", adminRate, "0", "{mixed_payment,no_unit}"))
	refused(t, tx, "ai_provider_costs_always_held",
		cost("0", "30", "0", "credit", "admin", adminRate, "0", "{mixed_payment}").insert("ai_provider_costs"))
	// A derived rate cannot be outside the band when the admin rate was used.
	refused(t, tx, "ai_provider_costs_always_held",
		cost("0.0000066", "0", "0", "credit", "admin", adminRate, "7.59", "{rate_outside_band}").insert("ai_provider_costs"))

	// plausible follows from the reasons and cannot be sent.
	exec(t, tx, cost("0.0000066", "0", "0", "credit", "admin", adminRate, "7.59", "{over_estimate}").insert("ai_provider_costs"))
	if queryOne[bool](t, tx, `SELECT plausible FROM ai_provider_costs WHERE provider_call_id = $1`, id(call1)) {
		t.Error("a held cost counts as plausible")
	}
}

// withoutBand removes the reason that Go finds, not the database.
func withoutBand(reasons string) string {
	return strings.Replace(reasons, "rate_outside_band", "", 1)
}
