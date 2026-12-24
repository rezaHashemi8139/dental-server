package database

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// update returns an UPDATE statement that sets r where the condition holds.
func (r row) update(table, where string) string {
	var set []string
	for _, c := range slices.Sorted(maps.Keys(r)) {
		set = append(set, c+" = "+r[c])
	}
	return "UPDATE " + table + " SET " + strings.Join(set, ", ") + " WHERE " + where
}

func call(n int) string      { return "id = " + q(n) }
func statement(n int) string { return "id = " + q(n) }

// Every trigger of the AI tables is one that a test below knows.
func TestAITriggersAreKnown(t *testing.T) {
	db := openTestDB(t)
	got := queryAll[string](t, db, `
		SELECT tgname::text FROM pg_trigger
		WHERE NOT tgisinternal AND tgenabled = 'O' AND tgrelid::regclass::text LIKE 'ai\_%' ORDER BY tgname COLLATE "C"`)
	want := []string{
		"ai_audit_append_only", "ai_disclosures_append_only", "ai_exchange_rates_append_only",
		"ai_ledger_append_only", "ai_ledger_insert_guard", "ai_model_prices_append_only",
		"ai_payment_block_lifts_append_only", "ai_pricing_versions_append_only", "ai_provider_calls_guard",
		"ai_provider_costs_guard", "ai_spend_checks_append_only", "ai_statement_items_guard", "ai_statements_guard",
		"ai_trial_credit_uses_append_only", "ai_trial_credit_uses_guard", "ai_trial_credits_append_only",
		"ai_turn_states_clear_hmac", "ai_turn_states_guard",
	}
	if !slices.Equal(got, want) {
		t.Errorf("triggers %v\nwant %v", got, want)
	}
}

// Insert-only means that even the owner of the tables cannot change or delete a row.
func TestAIInsertOnly(t *testing.T) {
	tx := beginAI(t)
	tables := queryAll[string](t, tx, `
		SELECT tgrelid::regclass::text FROM pg_trigger WHERE tgfoid = 'ai_append_only'::regproc AND NOT tgisinternal ORDER BY 1`)
	if len(tables) != 10 {
		t.Errorf("%d insert-only tables, want 10: %v", len(tables), tables)
	}
	for _, table := range tables {
		exec(t, tx, valid[table].insert(table))
		column := slices.Sorted(maps.Keys(valid[table]))[0]
		refused(t, tx, restrict, "UPDATE "+table+" SET "+column+" = "+column)
		refused(t, tx, restrict, "DELETE FROM "+table)
	}
}

// Sealed content: 60 minutes at most, 10 once the turn has ended, and never longer by a change (RC-1, C-3).
func TestAITurnStates(t *testing.T) {
	tx := beginAI(t)
	state := valid["ai_turn_states"]
	where := "turn_id = " + q(turn1)

	refused(t, tx, restrict, state.with(row{"holds": "'final_reply'"}).insert("ai_turn_states"))
	refused(t, tx, restrict, state.with(row{"hard_expires_at": "now() + interval '61 minutes'"}).insert("ai_turn_states"))
	// The database's clock counts, whatever the server sends.
	exec(t, tx, state.with(row{"stored_at": "now() + interval '1 day'"}).insert("ai_turn_states"))
	if !queryOne[bool](t, tx, `SELECT stored_at = now() FROM ai_turn_states`) {
		t.Error("stored_at was not set by the database")
	}

	exec(t, tx, row{"sealed": `'\x01'`, "step": "1", "expires_at": "now() + interval '40 minutes'"}.update("ai_turn_states", where))
	refused(t, tx, restrict, row{"hard_expires_at": "hard_expires_at + interval '1 minute'"}.update("ai_turn_states", where))
	refused(t, tx, restrict, row{"stored_at": "stored_at + interval '1 minute'"}.update("ai_turn_states", where))

	for _, ended := range []row{{"holds": "'final_reply'"}, {"holds": "'failed'", "sealed": "NULL"}} {
		sub, err := tx.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		refused(t, sub, restrict, ended.with(row{"expires_at": "now() + interval '11 minutes'"}).update("ai_turn_states", where))
		exec(t, sub, ended.with(row{"expires_at": "now() + interval '10 minutes'"}).update("ai_turn_states", where))
		refused(t, sub, restrict, row{"expires_at": "now()"}.update("ai_turn_states", where))
		if err := sub.Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	// RC-2: the fingerprint of the request goes with the state.
	exec(t, tx, `DELETE FROM ai_turn_states`)
	if !queryOne[bool](t, tx, `SELECT request_hmac IS NULL FROM ai_turns WHERE id = $1`, id(turn1)) {
		t.Error("request_hmac is still there after its turn state was deleted")
	}
}

// A call is completed once; after that only its cost moves, in the allowed steps.
func TestAIProviderCalls(t *testing.T) {
	tx := beginAI(t)
	to := func(status string) row { return row{"cost_status": "'" + status + "'"} }
	exact := row{"cost_status": "'exact'", "cost_rials": "15.525", "charge_rials": "20.1825", "rate_source": "'admin'"}

	refused(t, tx, restrict, row{"max_output_tokens": "1"}.update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, done.with(row{"max_output_tokens": "1"}).update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, done.with(to("exact")).update("ai_provider_calls", call(call2)))
	exec(t, tx, done.with(row{"provider_request_id": "'request-2'", "latency_ms": "900"}).update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, row{"latency_ms": "1"}.update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, row{"charge_rials": "0"}.update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, row{"est_cost_rials": "1"}.update("ai_provider_calls", call(call2)))

	// Exact: only with a stored exact cost of the same amount, rate and source (AC-81).
	refused(t, tx, restrict, exact.update("ai_provider_calls", call(call2)))
	exec(t, tx, valid["ai_provider_costs"].with(row{"provider_call_id": q(call2)}).insert("ai_provider_costs"))
	refused(t, tx, restrict, exact.with(row{"cost_rials": "15.5"}).update("ai_provider_calls", call(call2)))
	refused(t, tx, restrict, exact.with(row{"rials_per_usd": "1150001"}).update("ai_provider_calls", call(call2)))
	exec(t, tx, exact.update("ai_provider_calls", call(call2)))
	for _, status := range []string{"pending", "held", "failed", "estimated"} {
		refused(t, tx, restrict, to(status).update("ai_provider_calls", call(call2)))
	}

	// Held, then the estimate is kept.
	exec(t, tx, to("held").update("ai_provider_calls", call(call1)))
	refused(t, tx, restrict, to("failed").update("ai_provider_calls", call(call1)))
	refused(t, tx, restrict, to("pending").update("ai_provider_calls", call(call1)))
	exec(t, tx, to("estimated").update("ai_provider_calls", call(call1)))
	refused(t, tx, restrict, to("pending").update("ai_provider_calls", call(call1))) // it has AvalAI's id already

	newCall := func(n int, attempt string, set row) {
		t.Helper()
		exec(t, tx, valid["ai_provider_calls"].with(row{"id": q(n), "attempt_no": "'" + attempt + "'"}, set).insert("ai_provider_calls"))
	}

	// Given up.
	newCall(30, "3", done)
	exec(t, tx, to("failed").update("ai_provider_calls", call(30)))
	refused(t, tx, restrict, to("exact").update("ai_provider_calls", call(30)))

	// A lost reply is matched once by the spend check (C-1).
	newCall(31, "4", failed.with(row{"status": "'unknown_outcome'", "error_category": "NULL", "cost_status": "'estimated'"}))
	refused(t, tx, restrict, row{"provider_request_id": "'found-1'"}.update("ai_provider_calls", call(31)))
	exec(t, tx, row{"provider_request_id": "'found-1'", "cost_status": "'pending'"}.update("ai_provider_calls", call(31)))
	refused(t, tx, restrict, row{"provider_request_id": "'found-2'"}.update("ai_provider_calls", call(31)))
	refused(t, tx, "ai_provider_calls_provider_request_key", valid["ai_provider_calls"].with(done, row{
		"provider_request_id": "'found-1'"}).insert("ai_provider_calls"))

	// A negative cost can only be rejected.
	newCall(32, "5", done.with(row{"provider_request_id": "'request-5'"}))
	exec(t, tx, valid["ai_provider_costs"].with(row{
		"provider_call_id": q(32), "paid_irt": "-5", "hold_reasons": "'{negative}'"}).insert("ai_provider_costs"))
	exec(t, tx, to("held").update("ai_provider_calls", call(32)))
	refused(t, tx, restrict, exact.update("ai_provider_calls", call(32)))
	exec(t, tx, to("estimated").update("ai_provider_calls", call(32)))

	// A held mixed payment can be accepted; it costs unit x the admin rate (D-098).
	newCall(33, "6", done.with(row{"provider_request_id": "'request-6'"}))
	exec(t, tx, valid["ai_provider_costs"].with(row{
		"provider_call_id": q(33), "amount_usd": "0.001", "paid_irt": "50", "paid_source": "'credit'", "cost_rials": "1150",
		"hold_reasons": "'{mixed_payment}'"}).insert("ai_provider_costs"))
	exec(t, tx, to("held").update("ai_provider_calls", call(33)))
	exec(t, tx, exact.with(row{"cost_rials": "1150", "charge_rials": "1495"}).update("ai_provider_calls", call(33)))
}

// An exact cost at the admin rate uses the rate fixed on its call, and is never changed.
func TestAIProviderCosts(t *testing.T) {
	tx := beginAI(t)
	cost := valid["ai_provider_costs"]
	refused(t, tx, restrict, cost.with(row{"rials_per_usd": "1200000", "cost_rials": "16.2"}).insert("ai_provider_costs"))
	exec(t, tx, cost.insert("ai_provider_costs"))
	refused(t, tx, restrict, `UPDATE ai_provider_costs SET fetched_at = now()`)
	refused(t, tx, restrict, `DELETE FROM ai_provider_costs`)
	refused(t, tx, "ai_provider_costs_pkey", cost.insert("ai_provider_costs"))
}

// Usage goes only with its conversation and only after 24 months, by the database's clock.
func TestAIRetention(t *testing.T) {
	tx := beginAI(t)
	refused(t, tx, restrict, `DELETE FROM ai_provider_calls`)
	refused(t, tx, restrict, `DELETE FROM ai_turns`)
	refused(t, tx, restrict, `DELETE FROM ai_conversations`)

	old := row{"created_at": "now() - interval '25 months'"}
	exec(t, tx, valid["ai_conversations"].with(old, row{"last_turn_at": old["created_at"]}).insert("ai_conversations"))
	exec(t, tx, valid["ai_turns"].with(old, row{"id": q(101), "conversation_id": q(100)}).insert("ai_turns"))
	exec(t, tx, valid["ai_provider_calls"].with(done, old, row{"id": q(102), "turn_id": q(101)}).insert("ai_provider_calls"))
	exec(t, tx, valid["ai_provider_costs"].with(row{"provider_call_id": q(102)}).insert("ai_provider_costs"))
	exec(t, tx, valid["ai_cost_queue"].with(row{"provider_call_id": q(102)}).insert("ai_cost_queue"))
	refused(t, tx, restrict, `DELETE FROM ai_provider_calls WHERE id = $1`, id(102)) // not by itself
	exec(t, tx, `DELETE FROM ai_conversations WHERE last_turn_at < now() - interval '24 months 1 day'`)
	if n := queryOne[int](t, tx, `
		SELECT (SELECT count(*) FROM ai_turns WHERE id = $1) + (SELECT count(*) FROM ai_provider_calls WHERE id = $2)
			+ (SELECT count(*) FROM ai_provider_costs) + (SELECT count(*) FROM ai_cost_queue)`, id(101), id(102)); n != 0 {
		t.Errorf("%d rows left of an old conversation", n)
	}
	if n := queryOne[int](t, tx, `SELECT count(*) FROM ai_provider_calls WHERE turn_id = $1`, id(turn1)); n != 2 {
		t.Errorf("%d calls of the young conversation, want 2", n)
	}
}

// chargeEntry is the ledger entry of call1.
var chargeEntry = callAttribution.with(row{
	"period_start": monthStart, "entry_type": "'charge'", "charge_rials": "20.1825", "provider_cost_rials": "15.525",
	"provider_call_id": q(call1), "turn_id": q(turn1), "model_id": q(model1), "task_type": "'assistant_text'",
	"pricing_version_id": q(pricing1), "model_price_id": q(price1), "rials_per_usd": "1150000", "rate_source": "'admin'",
	"occurred_at": inMonth,
})

// finalize is the step from provisional with a debit of 100, one charge and 100 trial credit:
// round(100 + 20.1825) - 100 = 20.
var finalize = totals.with(row{
	"status": "'finalized'", "number": "nextval('ai_statement_number_seq')", "charges_rials": "20.1825",
	"adjustments_rials": "100", "provider_cost_rials": "15.525", "trial_credit_rials": "100", "total_due_rials": "20",
	"updated_at": afterMonth,
})

// A month from its first entry to a paid replacement: every step that is allowed, and what is not.
func TestAIStatementLife(t *testing.T) {
	tx := beginAI(t)
	st := statement(statement1)
	use := valid["ai_trial_credit_uses"]
	item := valid["ai_statement_items"]

	// Entries need an open statement of the same owner and month.
	exec(t, tx, valid["ai_ledger"].insert("ai_ledger"))
	exec(t, tx, chargeEntry.insert("ai_ledger"))
	refused(t, tx, "ai_ledger_charge_key", chargeEntry.insert("ai_ledger"))
	refused(t, tx, restrict, valid["ai_ledger"].with(row{"period_start": nextStart}).insert("ai_ledger"))
	refused(t, tx, restrict, valid["ai_ledger"].with(row{"owner_user_id": q(admin1)}).insert("ai_ledger"))

	// Never more trial credit than was granted.
	refused(t, tx, restrict, use.with(row{"amount_rials": "101"}).insert("ai_trial_credit_uses"))
	exec(t, tx, use.with(row{"amount_rials": "100"}).insert("ai_trial_credit_uses"))
	exec(t, tx, item.insert("ai_statement_items"))
	refused(t, tx, restrict, `UPDATE ai_statement_items SET label = 'x'`)
	refused(t, tx, restrict, `DELETE FROM ai_statement_items`)

	// F-8: not while a call of the month is running.
	refused(t, tx, restrict, finalize.update("ai_statements", st))
	exec(t, tx, failed.with(row{"cost_status": "'estimated'"}).update("ai_provider_calls", call(call2)))

	// The totals are those of the ledger, to the rial.
	for column, wrong := range map[string]string{
		"charges_rials": "20.18", "adjustments_rials": "99", "provider_cost_rials": "15", "trial_credit_rials": "99",
		"total_due_rials": "21", "unused_credit_rials": "1",
	} {
		refused(t, tx, restrict, finalize.with(row{column: wrong}).update("ai_statements", st))
	}
	refused(t, tx, restrict, finalize.with(row{"period_end": "period_end + interval '1 day'"}).update("ai_statements", st))
	exec(t, tx, finalize.update("ai_statements", st))

	// Closed: nothing is added, changed or deleted.
	refused(t, tx, restrict, valid["ai_ledger"].insert("ai_ledger"))
	refused(t, tx, restrict, item.with(row{"line_no": "2"}).insert("ai_statement_items"))
	refused(t, tx, restrict, `UPDATE ai_statements SET total_due_rials = 1`)
	refused(t, tx, restrict, `UPDATE ai_statements SET status = 'provisional'`)
	refused(t, tx, restrict, `DELETE FROM ai_statements`)
	if left := queryOne[int](t, tx, `SELECT remaining_rials FROM ai_owner_trial_credits WHERE owner_user_id = $1`, id(owner1)); left != 0 {
		t.Errorf("%d rials of trial credit left, want 0", left)
	}

	// Void: the credit is free again, and only a replacement may follow (F-9).
	void := row{"status": "'void'", "void_reason": "'Test'", "voided_at": afterMonth, "voided_by": q(admin1)}
	refused(t, tx, restrict, void.with(row{"total_due_rials": "0"}).update("ai_statements", st))
	exec(t, tx, void.update("ai_statements", st))
	if left := queryOne[int](t, tx, `SELECT remaining_rials FROM ai_owner_trial_credits WHERE owner_user_id = $1`, id(owner1)); left != 100 {
		t.Errorf("%d rials of trial credit left after voiding, want 100", left)
	}
	month := valid["ai_statements"].with(row{"jalali_month": "9", "period_start": monthStart, "period_end": monthEnd})
	replacement := month.with(row{"id": q(40), "status": "'provisional'", "replaces_statement_id": q(statement1)})
	refused(t, tx, restrict, month.insert("ai_statements"))
	refused(t, tx, restrict, month.with(row{"status": "'provisional'"}).insert("ai_statements"))
	refused(t, tx, restrict, replacement.with(row{"period_start": nextStart, "period_end": nextEnd}).insert("ai_statements"))
	exec(t, tx, replacement.insert("ai_statements"))
	exec(t, tx, valid["ai_statements"].insert("ai_statements"))
	refused(t, tx, "ai_statements_owner_month_key", valid["ai_statements"].insert("ai_statements"))

	// The same entries give the same total.
	exec(t, tx, use.with(row{"statement_id": q(40), "amount_rials": "100"}).insert("ai_trial_credit_uses"))
	exec(t, tx, finalize.update("ai_statements", statement(40)))
	exec(t, tx, row{"status": "'paid'", "paid_amount_rials": "20", "paid_at": afterMonth, "payment_reference": "'R1'",
		"paid_by": q(admin1)}.update("ai_statements", statement(40)))
	refused(t, tx, restrict, void.with(row{"paid_amount_rials": "NULL", "paid_at": "NULL", "payment_reference": "NULL",
		"paid_by": "NULL"}).update("ai_statements", statement(40)))
}

// A month becomes provisional 5 minutes after its end, and is finalized only from there.
func TestAIStatementTooEarly(t *testing.T) {
	tx := beginAI(t)
	exec(t, tx, valid["ai_statements"].with(row{"id": q(40)}).insert("ai_statements"))
	refused(t, tx, restrict, row{"status": "'provisional'", "updated_at": "period_end + interval '4 minutes 59 seconds'"}.
		update("ai_statements", statement(40)))
	refused(t, tx, restrict, totals.with(row{"status": "'finalized'"}).update("ai_statements", statement(40)))
	refused(t, tx, restrict, valid["ai_trial_credit_uses"].with(row{"statement_id": q(40)}).insert("ai_trial_credit_uses"))
	refused(t, tx, restrict, valid["ai_statement_items"].with(row{"statement_id": q(40)}).insert("ai_statement_items"))
	exec(t, tx, row{"status": "'provisional'", "updated_at": "period_end + interval '5 minutes'"}.update("ai_statements", statement(40)))
}

// Small amounts and unused credit move to the next month, once and unchanged (AC-93, AC-127).
func TestAICarryOver(t *testing.T) {
	testURL(t) // skips the whole test, not only its parts
	carry := func(amount string) string {
		return valid["ai_ledger"].with(row{
			"entry_type": "'carry_over'", "period_start": nextStart, "charge_rials": amount, "created_by": "NULL", "request_id": "NULL",
			"from_period_start": monthStart, "from_statement_id": q(statement1)}).insert("ai_ledger")
	}
	for _, c := range []struct {
		name          string
		entry, totals row
		wrong, right  string
	}{
		{"small amount", row{}, row{"status": "'carried_over'", "adjustments_rials": "100", "carried_to_next_rials": "100"}, "99", "100"},
		{"unused credit", row{"entry_type": "'admin_credit'", "charge_rials": "-700"},
			row{"status": "'finalized'", "adjustments_rials": "-700", "unused_credit_rials": "700"}, "700", "-700"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx := beginAI(t)
			exec(t, tx, failed.update("ai_provider_calls", call(call2)))
			exec(t, tx, valid["ai_ledger"].with(c.entry).insert("ai_ledger"))
			exec(t, tx, valid["ai_statements"].insert("ai_statements"))
			refused(t, tx, restrict, carry(c.right)) // the statement is not closed yet
			exec(t, tx, totals.with(c.totals).update("ai_statements", statement(statement1)))
			refused(t, tx, restrict, carry(c.wrong))
			exec(t, tx, carry(c.right))
			refused(t, tx, "ai_ledger_carry_over_key", carry(c.right))
			// A replacement would give the credit a second time.
			refused(t, tx, restrict, row{"status": "'void'", "void_reason": "'Test'", "voided_at": "now()", "voided_by": q(admin1),
				"carried_to_next_rials": "0"}.update("ai_statements", statement(statement1)))
		})
	}
}

// What the owner's queries read (AC-91, AC-128, C-12): two groups of requests, the names, no zero lines.
func TestAIOwnerViews(t *testing.T) {
	tx := beginAI(t)
	exec(t, tx, `UPDATE ai_settings SET default_monthly_budget_rials = 5000`)
	budget := func(want int) {
		t.Helper()
		if got := queryOne[int](t, tx, `SELECT budget_rials FROM ai_owner_budgets WHERE owner_user_id = $1`, id(owner1)); got != want {
			t.Errorf("budget %d, want %d", got, want)
		}
	}
	budget(5000)
	exec(t, tx, `INSERT INTO ai_owner_settings (owner_user_id, monthly_budget_rials) VALUES ($1, 0)`, id(owner1))
	budget(0)

	exec(t, tx, chargeEntry.insert("ai_ledger"))
	exec(t, tx, chargeEntry.with(row{"entry_type": "'cost_correction'", "charge_rials": "-0.1825"}).insert("ai_ledger"))
	exec(t, tx, chargeEntry.with(row{"provider_call_id": q(50), "task_type": "'transcription'", "charge_rials": "10"}).insert("ai_ledger"))
	exec(t, tx, chargeEntry.with(row{"provider_call_id": q(51), "task_type": "'vision'", "charge_rials": "7"}).insert("ai_ledger"))
	exec(t, tx, valid["ai_ledger"].insert("ai_ledger"))
	exec(t, tx, chargeEntry.with(row{"provider_call_id": q(52), "entry_type": "'late_correction'", "charge_rials": "3",
		"from_period_start": "'2026-10-23 00:00+03:30'"}).insert("ai_ledger"))

	// The names stay after the clinic is gone (AC-76, F-10).
	exec(t, tx, `DELETE FROM clinics WHERE id = $1`, id(clinic1))
	got := queryAll[string](t, tx, `
		SELECT format('%s %s %s %s', request_group, round(charge_rials, 2), clinic_name, user_name)
		FROM ai_owner_month_charges WHERE owner_user_id = $1 ORDER BY request_group`, id(owner1))
	if want := []string{"photos 7.00 Clinic Owner", "text_voice 30.00 Clinic Owner"}; !slices.Equal(got, want) {
		t.Errorf("charges %q, want %q", got, want)
	}
	got = queryAll[string](t, tx, `
		SELECT format('%s %s', kind, round(amount_rials)) FROM ai_owner_month_adjustments WHERE owner_user_id = $1 ORDER BY kind`, id(owner1))
	if want := []string{"admin_debit 100", "late_correction 3"}; !slices.Equal(got, want) {
		t.Errorf("adjustments %q, want %q", got, want)
	}

	for i, kind := range []string{"request_group", "clinic", "user", "adjustment", "model_task", "installation", "subscription", "pricing_version"} {
		exec(t, tx, `INSERT INTO ai_statement_items (statement_id, line_no, kind, charge_rials) VALUES ($1, $2, $3, 0)`, id(statement1), i, kind)
	}
	got = queryAll[string](t, tx, `SELECT kind FROM ai_owner_statement_lines WHERE owner_user_id = $1 ORDER BY line_no`, id(owner1))
	if want := []string{"request_group", "clinic", "user", "adjustment"}; !slices.Equal(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
}

// resetAI empties the AI tables as the owner and keeps the rows of the migrations (db-design, F-7).
func resetAI(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	exec(t, db, `
		TRUNCATE ai_audit, ai_exchange_rates, ai_model_prices, ai_pricing_versions, ai_conversations, ai_turns,
			ai_turn_states, ai_provider_calls, ai_provider_costs, ai_cost_queue, ai_owner_month_spend, ai_daily_spend,
			ai_spend_checks, ai_statements, ai_statement_items, ai_ledger, ai_trial_credits, ai_trial_credit_uses,
			ai_payment_block_lifts, ai_balances, ai_clinic_settings, ai_disclosures RESTART IDENTITY;
		UPDATE ai_routing_policies SET mode = 'auto', fixed_model_id = NULL, fallback_model_id = NULL;
		DELETE FROM ai_models;
		UPDATE ai_providers SET enabled = false, is_default = false, last_check_status = 'missing_credentials',
			last_check_at = NULL, last_refresh_at = NULL, last_refresh_result = NULL;
		DELETE FROM ai_settings;
		INSERT INTO ai_settings DEFAULT VALUES;
		ALTER SEQUENCE ai_statement_number_seq RESTART;
		DELETE FROM clinics WHERE license_number = 'AI-TEST-1';
		DELETE FROM users WHERE username = 'ai-test-owner'`)
}

// An entry that arrives while the month is being finalized waits, and is then refused: no
// entry can slip in after the totals were taken.
func TestAILedgerWaitsForFinalization(t *testing.T) {
	db := openTestDB(t)
	resetAI(t, db)
	t.Cleanup(func() { resetAI(t, db) })
	fixture(t, db)
	exec(t, db, failed.update("ai_provider_calls", call(call2)))

	ctx := context.Background()
	finalizing := begin(t, db)
	exec(t, finalizing, totals.with(row{"status": "'finalized'"}).update("ai_statements", statement(statement1)))

	result := make(chan error, 1)
	go func() {
		_, err := db.Exec(ctx, valid["ai_ledger"].insert("ai_ledger"))
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("the entry did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := finalizing.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](<-result); !ok || pgErr.Code != restrict {
		t.Errorf("want refused by %s, got %v", restrict, pgErr)
	}
	if n := queryOne[int](t, db, `SELECT count(*) FROM ai_ledger`); n != 0 {
		t.Errorf("%d entries in a closed month", n)
	}
}

// Two statements finalized at once never use more trial credit than was granted.
func TestAITrialCreditAtTheSameTime(t *testing.T) {
	db := openTestDB(t)
	resetAI(t, db)
	t.Cleanup(func() { resetAI(t, db) })
	fixture(t, db)
	exec(t, db, valid["ai_statements"].with(row{"id": q(40)}).insert("ai_statements"))
	exec(t, db, row{"status": "'provisional'", "updated_at": "period_end + interval '5 minutes'"}.update("ai_statements", statement(40)))

	ctx := context.Background()
	use := func(tx pgx.Tx, n int) error {
		_, err := tx.Exec(ctx, valid["ai_trial_credit_uses"].with(row{"statement_id": q(n), "amount_rials": "60"}).insert("ai_trial_credit_uses"))
		return err
	}
	first := begin(t, db)
	if err := use(first, statement1); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return use(tx, 40) }) }()
	time.Sleep(300 * time.Millisecond)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](<-result); !ok || pgErr.Code != restrict {
		t.Errorf("60 and 60 of a credit of 100: want the second refused by %s, got %v", restrict, pgErr)
	}
}
