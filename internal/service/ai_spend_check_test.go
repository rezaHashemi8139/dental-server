package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

func TestSpendCheckProblem(t *testing.T) {
	for _, test := range []struct {
		err    error
		want   string
		passed bool // no check at all
	}{
		{nil, "", false},
		{&provider.Error{Category: provider.RateLimited, Status: 429}, "rate_limited", false},
		{&provider.Error{Category: provider.Auth, Status: 401}, "refused", false},
		{&provider.Error{Category: provider.Timeout}, "unavailable", false},
		{&provider.Error{Category: provider.InvalidResponse, Status: 200}, "unavailable", false},
		{&provider.Error{Category: provider.BadRequest, Status: 400}, "unavailable", false},
		{&provider.Error{Category: provider.Cancelled}, "", true},
		{provider.ErrDisabled, "", true},
	} {
		if got, err := spendCheckProblem("balance", test.err); got != test.want || (err != nil) != test.passed {
			t.Errorf("%v: %q, %v", test.err, got, err)
		}
	}
}

func TestForeignCost(t *testing.T) {
	for want, cost := range map[string]provider.ExactCost{
		"50.0":  {Unit: "9", PaidIRT: "2", PaidGrantIRT: "3"},
		"200.0": {Unit: "2e-4", PaidIRT: "0", PaidGrantIRT: "0"},
		"0.0":   {Unit: "-1", PaidIRT: "0", PaidGrantIRT: "0"},
	} {
		if got := foreignCostRials(cost, "1000000").FloatString(1); got != want {
			t.Errorf("%+v: %s, want %s", cost, got, want)
		}
	}
	if got := asStored(rat("1.00000049")); got.Cmp(big.NewRat(1, 1)) != 0 {
		t.Errorf("rounded to %s", got)
	}
}

// spendTest is an AI account next to the test database, with a clock that is moved by hand.
type spendTest struct {
	*assistantDB
	clock   time.Time
	toman   string // balance; "" with err: no answer
	rate    string // toman for a dollar; "": not stated
	err     error  // of the balance
	listErr error
	costErr error
	list    []provider.Transaction
	costs   map[string]string // toman of a foreign transaction
	hours   []int             // what each list request asked for
	endless bool
}

// Thresholds: margin 1000 rials, floor 5000, trip 2000. AI was just switched on.
func newSpendTest(t *testing.T) *spendTest {
	t.Helper()
	s := &spendTest{assistantDB: newAssistantDB(t, answerDone), clock: time.Now().Truncate(time.Second), toman: "100000", costs: map[string]string{}}
	account := &fake.Account{Chat: fake.Chat{Provider: fake.Provider{ID: "avalai"}, Costs: func(ids []string) ([]provider.ExactCost, error) {
		var found []provider.ExactCost
		for _, id := range ids {
			if toman, ok := s.costs[id]; ok {
				found = append(found, provider.ExactCost{RequestID: id, Unit: "0.001", PaidIRT: toman, PaidGrantIRT: "0", Currency: "UNIT", Source: "balance"})
			}
		}
		return found, s.costErr
	}}}
	account.Credit = func() (provider.Balance, error) {
		return provider.Balance{IRT: s.toman, USD: "1.5", TomanPerUSD: s.rate}, s.err
	}
	account.List = func(hours, page int) (provider.TransactionPage, error) {
		s.hours = append(s.hours, hours)
		return provider.TransactionPage{Transactions: s.list, More: s.endless}, s.listErr
	}
	s.deps.AIProviders = []provider.Provider{account}
	s.deps.Now = func() time.Time { return s.clock }
	s.exec(`UPDATE ai_settings SET ai_switched_at = $1, spend_alarm_margin_rials = 1000, balance_floor_rials = 5000, unexplained_spend_trip_rials = 2000`, s.clock)
	return s
}

func (s *spendTest) after(d time.Duration) *spendTest {
	s.clock = s.clock.Add(d)
	return s
}

// check makes a check and compares: outcome, alerts, drop, recorded cost, foreign transactions
// and their cost, unexplained now and in 24 hours, why it switched AI off.
func (s *spendTest) check(what, want string) {
	s.t.Helper()
	id, err := s.deps.checkSpend(context.Background(), pgtype.UUID{}, nil)
	if err != nil {
		s.t.Fatalf("%s: %v", what, err)
	}
	var got string
	if err := s.deps.DB.QueryRow(context.Background(), `
		SELECT concat_ws(' ', outcome, '[' || array_to_string(alerts, ',') || ']', coalesce(trim_scale(balance_drop_rials)::text, '-'), coalesce(trim_scale(recorded_cost_rials)::text, '-'),
			foreign_transactions, trim_scale(foreign_cost_rials), trim_scale(unexplained_rials), trim_scale(unexplained_24h_rials), trip_reason, error_category, list_error)
		FROM ai_spend_checks WHERE id = $1`, id).Scan(&got); err != nil {
		s.t.Fatal(err)
	}
	if got != want {
		s.t.Errorf("%s:\n%s, want\n%s", what, got, want)
	}
}

func (s *spendTest) switchOn() {
	s.t.Helper()
	s.exec(`UPDATE ai_settings SET ai_enabled = true, ai_switched_by = 'admin', ai_switched_at = $1`, s.clock)
	s.deps.AIGate.Changed()
}

// ourCall is a call that is answered now, as the provider lists it.
func (s *spendTest) ourCall(rials string) {
	s.t.Helper()
	id := s.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: s.clock, cost: rials, charge: rials})
	var requestID string
	if err := s.deps.DB.QueryRow(context.Background(), `SELECT provider_request_id FROM ai_provider_calls WHERE id = $1`, id).Scan(&requestID); err != nil {
		s.t.Fatal(err)
	}
	s.list = append(s.list, provider.Transaction{ID: strings.ToUpper(requestID[:1]) + requestID[1:], At: s.clock})
}

func (s *spendTest) foreignCall(id, toman string) {
	s.list = append(s.list, provider.Transaction{ID: id, At: s.clock})
	if toman != "" {
		s.costs[id] = toman
	}
}

func TestSpendCheck(t *testing.T) {
	s := newSpendTest(t)
	const quarter = 15 * time.Minute
	s.foreignCall("before", "9999")
	s.after(3*time.Minute).check("the first ever only looks at the balance", "ok [] - - 0 0 0 0")
	if len(s.hours) != 0 {
		t.Error("the first check asked for the list")
	}

	s.after(5 * time.Minute).ourCall("300")
	s.toman = "99970"
	s.after(10*time.Minute).check("our own call", "ok [] 300 300 0 0 0 0")
	if !slices.Equal(s.hours, []int{2}) {
		t.Errorf("hours asked for: %v", s.hours)
	}

	// The last two minutes are left to the next check: the transaction counts there, once (K-18).
	s.after(quarter-2*time.Minute).foreignCall("late", "5")
	s.toman = "99965"
	s.after(2*time.Minute).check("made two minutes ago", "ok [] 50 0 0 0 0 0")
	s.after(quarter).check("one check later", "alert [spend_unexplained,foreign_transaction] 0 0 1 50 50 50")
	s.after(quarter).check("not twice", "alert [spend_unexplained] 0 0 0 0 0 50")

	s.toman = "199965"
	s.after(quarter).check("paid in", "alert [spend_unexplained] -1000000 0 0 0 0 50")
	s.toman = "499.9"
	s.exec(`UPDATE ai_settings SET unexplained_spend_trip_rials = NULL`)
	s.after(quarter).check("nearly empty, no limit set", "alert [balance_low,spend_unexplained] 1994651 0 0 0 1993651 1993701")
}

// Missing money above the limit switches AI off, with both records, and nothing is sent after it.
func TestSpendCheckTrips(t *testing.T) {
	s := newSpendTest(t)
	ctx := context.Background()
	s.check("first", "ok [] - - 0 0 0 0")
	s.toman = "99700"
	s.after(15*time.Minute).check("up to the limit", "alert [spend_unexplained] 3000 0 0 0 2000 2000")
	s.toman = "99399.99999999"
	s.after(25*time.Hour).check("rounded as it is stored", "alert [spend_unexplained] 3000 0 0 0 2000 0")
	s.after(15*time.Minute).foreignCall("thief", "300.1")
	s.after(15*time.Minute).check("a foreign transaction above it", "tripped [spend_unexplained,foreign_transaction,kill_switch_tripped] 0 0 1 3001 3001 3001 window")

	if got := s.text(`SELECT concat_ws(' ', ai_enabled, ai_switched_by, ai_switched_by_id) FROM ai_settings`); got != "f system" {
		t.Errorf("switch = %s", got)
	}
	if got := s.text(`SELECT concat_ws(' ', actor_type, action, object_type, object_id, old_value ->> 'ai_enabled', new_value ->> 'ai_enabled', new_value ->> 'trip_reason', reason) FROM ai_audit`); got !=
		"system trip_kill_switch limits ai_enabled true false window Spend check: unexplained spend above the limit" {
		t.Errorf("audit = %s", got)
	}
	if n := s.count(`ai_audit a JOIN ai_spend_checks c ON c.id::text = a.new_value ->> 'spend_check_id' WHERE c.outcome = 'tripped'`); n != 1 {
		t.Error("the audit does not name the check")
	}
	if _, err := s.deps.checkSpend(ctx, pgtype.UUID{}, nil); !errors.Is(err, provider.ErrDisabled) {
		t.Errorf("while AI is off: %v", err)
	}
	if next, err := s.deps.nextSpendCheck(ctx, s.deps.DB); err != nil || next.Valid {
		t.Errorf("next check while AI is off = %v, %v", next, err)
	}

	// Switched on again: what happened meanwhile is reported, but only the check after it may stop AI (K-19).
	s.after(time.Hour).foreignCall("thief 2", "900")
	s.toman = "98000"
	s.after(time.Hour).switchOn()
	s.check("first after switching on", "alert [spend_unexplained,foreign_transaction] 14000 0 1 9000 13000 0")
	s.after(15*time.Minute).check("the second", "ok [] 0 0 0 0 0 0")
	s.toman = "97000"
	s.after(15*time.Minute).check("the third", "tripped [spend_unexplained,kill_switch_tripped] 10000 0 0 0 9000 9000 window")
}

// A thief who takes less than the margin each time is found over the day. What our calls cost
// is read again: the first check still saw an estimate.
func TestSpendCheckSlowDrain(t *testing.T) {
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	s.after(time.Minute)
	call := s.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: s.clock, cost: "100", charge: "100", costStatus: "pending"})
	s.exec(`INSERT INTO ai_provider_costs (provider_call_id, amount_usd, currency, paid_irt, paid_grant_irt, paid_source, rate_source, rials_per_usd, cost_rials, hold_reasons, fetched_at)
		SELECT id, 0.0009, 'UNIT', 0, 0, 'credit', 'admin', rials_per_usd, 900, '{over_estimate}', now() FROM ai_provider_calls WHERE id = $1`, call)
	s.exec(`UPDATE ai_provider_calls SET cost_status = 'held' WHERE id = $1`, call)
	s.toman = "99910"
	s.after(time.Minute).check("held cost of our own", "ok [] 900 900 0 0 0 0")
	for i, want := range []string{"ok [] 900 0 0 0 0 0", "alert [spend_unexplained] 900 0 0 0 0 800", "alert [spend_unexplained] 900 0 0 0 0 1700",
		"tripped [spend_unexplained,kill_switch_tripped] 900 0 0 0 0 2600 day"} {
		s.toman = fmt.Sprint(99910 - 90*(i+1))
		s.after(15*time.Minute).check(fmt.Sprintf("drain %d", i+1), want)
	}
}

// The balance shows a theft at once and the list one check later: it counts once in the sum of
// the day. Money that is paid in does not hide a foreign transaction.
func TestSpendCheckCountsATheftOnce(t *testing.T) {
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	s.after(14*time.Minute).foreignCall("thief", "180")
	s.toman = "99820"
	s.after(time.Minute).check("in the balance", "alert [spend_unexplained] 1800 0 0 0 800 800")
	s.after(15*time.Minute).check("in the list", "alert [spend_unexplained,foreign_transaction] 0 0 1 1800 1800 1800")
	s.after(time.Minute).foreignCall("thief 2", "10")
	s.toman = "999810"
	s.after(14*time.Minute).check("paid in", "alert [spend_unexplained,foreign_transaction] -8999900 0 1 100 100 1900")
}

// Whoever uses the account's limit up cannot silence the check (C-1a).
func TestSpendCheckBlocked(t *testing.T) {
	limited, down := &provider.Error{Category: provider.RateLimited, Status: 429}, &provider.Error{Category: provider.Unavailable, Status: 503}
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	failed := func(err error, want string) {
		t.Helper()
		s.err = err
		s.after(15*time.Minute).check(fmt.Sprint(err), want)
	}
	failed(limited, "failed [] - - 0 0 0 0 rate_limited")
	failed(limited, "failed [] - - 0 0 0 0 rate_limited")
	failed(down, "failed [] - - 0 0 0 0 unavailable")
	for range 5 {
		failed(down, "failed [] - - 0 0 0 0 unavailable")
	}
	failed(limited, "failed [] - - 0 0 0 0 rate_limited")
	failed(&provider.Error{Category: provider.Auth, Status: 401}, "failed [] - - 0 0 0 0 refused")

	// The balance is judged without the list, and the next list covers the time again.
	s.foreignCall("thief", "5")
	s.err, s.listErr, s.toman = nil, limited, "400"
	s.exec(`UPDATE ai_settings SET unexplained_spend_trip_rials = 99000000`)
	s.after(15*time.Minute).check("no list", "alert [balance_low,spend_unexplained,list_failed] 996000 0 0 0 995000 995000 rate_limited")
	if n := s.count(`ai_spend_checks WHERE list_error IS NOT NULL AND window_to IS NULL AND window_from = (SELECT max(window_to) FROM ai_spend_checks)`); n != 1 {
		t.Error("window of the check without a list")
	}
	s.listErr, s.costErr = nil, limited
	s.after(15*time.Minute).check("the fourth: no cost of the foreign one", "tripped [balance_low,spend_unexplained,foreign_transaction,list_failed,kill_switch_tripped] 0 0 1 0 0 995000 blocked rate_limited")
	s.after(time.Minute).switchOn()
	s.costErr = nil
	s.check("counted from the last switch-on", "alert [balance_low,spend_unexplained,foreign_transaction] 0 0 1 50 50 0")
}

func TestSpendCheckListIsCapped(t *testing.T) {
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	s.after(time.Minute).ourCall("10")
	s.endless, s.toman = true, "99999"
	s.after(800*time.Hour).check("too many", "alert [list_capped] 10 10 0 0 0 0")
	if len(s.hours) != maxSpendPages || s.hours[0] != maxSpendHours {
		t.Errorf("%d pages of %v hours", len(s.hours), s.hours)
	}
	s.endless = false
	s.after(15*time.Minute).check("goes on after it", "ok [] 0 0 0 0 0 0")

	// The provider lists only 30 days: what is older was not compared (DBA-032).
	s.after(718*time.Hour).check("nearly 30 days", "ok [] 0 0 0 0 0 0")
	s.after(720*time.Hour).check("longer than the list", "alert [list_capped] 0 0 0 0 0 0")
}

// A call whose reply was lost is ours, once, and gets its exact cost asked for (SEC-018 4.2).
func TestSpendCheckFindsLostCalls(t *testing.T) {
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	s.after(time.Minute)
	answered := s.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: s.clock, cost: "10", charge: "10"})
	lost := func(turnOf pgtype.UUID, attempt int, status string) (id, identifier pgtype.UUID) {
		t.Helper()
		if err := s.deps.DB.QueryRow(context.Background(), `
			INSERT INTO ai_provider_calls SELECT (jsonb_populate_record(c, jsonb_build_object('id', gen_random_uuid(), 'client_request_id', gen_random_uuid(),
				'provider_request_id', NULL, 'attempt_no', $2::integer, 'status', $3::text, 'charge_rials', 0) || CASE WHEN $3 = 'in_flight' THEN
				'{"completed_at": null, "cost_status": null, "cost_rials": null, "charge_rials": null, "est_cost_usd": null, "est_cost_rials": null, "rials_per_usd": null, "rate_source": null,
				"input_tokens": null, "cached_input_tokens": null, "output_tokens": null, "reasoning_tokens": null, "total_tokens": null}'::jsonb ELSE '{}' END)).*
			FROM ai_provider_calls c WHERE id = $1 RETURNING id, client_request_id`, turnOf, attempt, status).Scan(&id, &identifier); err != nil {
			t.Fatal(err)
		}
		return id, identifier
	}
	unknown, first := lost(answered, 2, "unknown_outcome")
	_, late := lost(answered, 3, "unknown_outcome")
	var used pgtype.UUID // of a call that has the provider's id
	if err := s.deps.DB.QueryRow(context.Background(), `SELECT client_request_id FROM ai_provider_calls WHERE id = $1`, answered).Scan(&used); err != nil {
		t.Fatal(err)
	}
	for id, tx := range map[string]struct {
		identifier pgtype.UUID
		after      time.Duration
	}{"tx-lost": {first, time.Second}, "tx-copy": {first, 2 * time.Second}, "tx-late": {late, 6 * time.Minute}, "tx-used": {used, time.Second}} {
		s.list = append(s.list, provider.Transaction{ID: id, At: s.clock.Add(tx.after), SafetyIdentifier: tx.identifier.String()})
	}
	s.list = append(s.list, provider.Transaction{ID: "tx-none", At: s.clock, SafetyIdentifier: "not a uuid"})
	s.toman = "99997"
	s.after(15*time.Minute).check("one of five is ours", "alert [foreign_transaction] 30 30 4 0 0 0")
	s.wantCall("found", unknown, "pending 10 0 1000000 admin")
	if n := s.count(`ai_cost_queue q JOIN ai_provider_calls c ON c.id = q.provider_call_id WHERE q.provider_request_id = 'tx-lost' AND c.provider_request_id = 'tx-lost'`); n != 1 || s.count(`ai_cost_queue`) != 1 {
		t.Error("its exact cost is not asked for")
	}

	// Again after that: a copy of the identifier no longer hides anything.
	s.list = append(s.list, provider.Transaction{ID: "tx-copy-2", At: s.clock.Add(-time.Minute), SafetyIdentifier: first.String()})
	s.after(15*time.Minute).check("a later copy", "alert [foreign_transaction] 0 0 1 0 0 0")

	// Still open, because the server stopped in the middle: ours, and closed later by the cleaner.
	s.after(time.Second)
	call, open := lost(s.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: s.clock, cost: "10", charge: "10"}), 2, "in_flight")
	s.list = []provider.Transaction{{ID: "tx-open", At: s.clock.Add(-10 * time.Second), SafetyIdentifier: open.String()}}
	s.after(3*time.Minute).check("an open call", "ok [] 0 10 0 0 0 0")
	if n := s.count(fmt.Sprintf(`ai_provider_calls WHERE id = '%s' AND status = 'in_flight' AND provider_request_id IS NULL`, call)); n != 1 {
		t.Error("the open call was changed")
	}
}

func TestDueSpendCheck(t *testing.T) {
	s := newSpendTest(t)
	ctx := context.Background()
	run := func(what string, want int) {
		t.Helper()
		if err := s.deps.runDueSpendCheck(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n := s.count("ai_spend_checks"); n != want {
			t.Errorf("%s: %d checks, want %d", what, n, want)
		}
	}
	run("at once after switching on", 1)
	run("not again", 1)
	s.after(14 * time.Minute)
	run("too early", 1)
	s.after(time.Minute)
	run("after the interval", 2)
	s.after(-24 * time.Hour)
	run("the clock was set back", 3)
	run("then as usual", 3)

	s.after(time.Hour)
	if err := s.deps.alone(ctx, "ai_spend_check", func() error {
		run("another one is running", 3)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.exec(`UPDATE ai_settings SET ai_enabled = false`)
	run("AI off", 3)
	s.switchOn()
	s.deps.AIProviders = []provider.Provider{&fake.Account{Chat: fake.Chat{Provider: fake.Provider{ID: "avalai", NotConfigured: true}}}}
	run("no key", 3)
	s.deps.AIProviders = nil
	run("no provider", 3)
}

func TestSpendCheckCalls(t *testing.T) {
	s := newSpendTest(t)
	ctx := context.Background()
	admin := s.usageAdmin()
	empty, err := admin.GetAiSpendCheck(ctx, &dentalv1.GetAiSpendCheckRequest{})
	if err != nil || empty.Latest != nil || empty.LastTrip != nil || !empty.GetNextRunAt().AsTime().Equal(s.clock) {
		t.Fatalf("before the first = %v, %v", empty, err)
	}
	run := func(reason string) (*dentalv1.AiSpendCheck, error) {
		res, err := admin.RunAiSpendCheck(ctx, &dentalv1.RunAiSpendCheckRequest{Reason: reason})
		return res.GetCheck(), err
	}
	_, err = run(" ")
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	first, err := run("Test")
	if err != nil || first.GetOutcome() != dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_OK || first.GetRunBy() != dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_ADMIN ||
		first.GetBalanceRialsDec() != "1000000" || first.GetBalanceUsdDec() != "1.5" || first.GetBalanceDropRialsDec() != "" || first.WindowFrom != nil || first.WindowTo == nil ||
		first.GetMarginRials() != 1000 || first.GetTripRials() != 2000 || len(first.GetAlerts()) != 0 {
		t.Fatalf("first = %v, %v", first, err)
	}
	if got := s.text(`SELECT concat_ws(' ', actor_type, action, object_type, reason, object_id = new_value ->> 'spend_check_id', object_id = (SELECT id::text FROM ai_spend_checks)) FROM ai_audit WHERE object_type = 'spend_check'`); got != "admin run spend_check Test t t" {
		t.Errorf("audit = %s", got)
	}

	s.err = &provider.Error{Category: provider.Unavailable}
	for range 2 {
		s.after(15 * time.Minute)
		if failed, err := run("Test"); err != nil || failed.GetOutcome() != dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_FAILED || failed.GetErrorCategory() != "unavailable" ||
			failed.GetBalanceRialsDec() != "" || failed.WindowTo != nil {
			t.Errorf("no answer = %v, %v", failed, err)
		}
	}
	alerts := func() map[dentalv1.AiAlertKind]uint32 {
		t.Helper()
		res, err := admin.GetAiDashboard(ctx, &dentalv1.GetAiDashboardRequest{Month: aiMonthOf(s.clock)})
		if err != nil {
			t.Fatal(err)
		}
		found := map[dentalv1.AiAlertKind]uint32{}
		for _, a := range res.GetAlerts() {
			found[a.GetKind()] = a.GetCount()
		}
		return found
	}
	if got := alerts(); got[dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_CHECK_FAILED] != 2 || got[dentalv1.AiAlertKind_AI_ALERT_KIND_BALANCE_LOW] != 0 {
		t.Errorf("alerts after two failures = %v", got)
	}

	s.err, s.endless, s.toman = nil, true, "10"
	s.foreignCall("thief", "1")
	s.foreignCall("thief 2", "1")
	s.after(15 * time.Minute)
	trip, err := run("Test")
	if err != nil || trip.GetOutcome() != dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_TRIPPED || trip.GetTripReason() != dentalv1.AiTripReason_AI_TRIP_REASON_UNEXPLAINED ||
		trip.GetForeignTransactions() != 2 || trip.GetForeignCostRialsDec() != "20" || trip.GetBalanceDropRialsDec() != "999900" || trip.GetUnexplainedRialsDec() != "998900" ||
		trip.GetUnexplained_24HRialsDec() != "998900" || len(trip.GetAlerts()) != 5 || slices.Contains(trip.GetAlerts(), dentalv1.AiAlertKind_AI_ALERT_KIND_UNSPECIFIED) {
		t.Errorf("trip = %v, %v", trip, err)
	}
	got := alerts()
	for kind, want := range map[dentalv1.AiAlertKind]uint32{dentalv1.AiAlertKind_AI_ALERT_KIND_BALANCE_LOW: 1, dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_UNEXPLAINED: 1,
		dentalv1.AiAlertKind_AI_ALERT_KIND_FOREIGN_TRANSACTION: 2, dentalv1.AiAlertKind_AI_ALERT_KIND_KILL_SWITCH_TRIPPED: 1, dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_CHECK_FAILED: 0} {
		if got[kind] != want {
			t.Errorf("%s: %d, want %d", kind, got[kind], want)
		}
	}
	_, err = run("Test")
	wantCode(t, err, connect.CodeFailedPrecondition, reasonAiDisabled)

	s.after(time.Minute).switchOn()
	s.listErr = &provider.Error{Category: provider.Unavailable}
	s.after(15 * time.Minute)
	if _, err := run("Test"); err != nil {
		t.Fatal(err)
	}
	if got := alerts(); got[dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_LIST_FAILED] != 1 || got[dentalv1.AiAlertKind_AI_ALERT_KIND_FOREIGN_TRANSACTION] != 2 {
		t.Errorf("alerts without a list = %v", got)
	}
	state, err := admin.GetAiSpendCheck(ctx, &dentalv1.GetAiSpendCheckRequest{})
	if err != nil || state.GetLatest().GetListErrorCategory() != "unavailable" || string(state.GetLastTrip().GetId()) != string(trip.GetId()) ||
		!state.GetNextRunAt().AsTime().Equal(s.clock.Add(15*time.Minute)) {
		t.Errorf("state = %v, %v", state, err)
	}
	for outcome, want := range map[dentalv1.AiSpendCheckOutcome]int{dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_UNSPECIFIED: 5, dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_FAILED: 2,
		dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_TRIPPED: 1} {
		list, err := admin.ListAiSpendChecks(ctx, &dentalv1.ListAiSpendChecksRequest{Outcome: outcome})
		if err != nil || len(list.GetChecks()) != want || list.GetTotalCount() != uint32(want) {
			t.Errorf("%s: %d checks, %v", outcome, len(list.GetChecks()), err)
		}
	}

	if err := s.deps.alone(ctx, "ai_spend_check", func() error {
		_, err := run("Test")
		wantCode(t, err, connect.CodeResourceExhausted, reasonAiRateLimited)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.deps.AIProviders = nil
	_, err = run("Test")
	wantCode(t, err, connect.CodeFailedPrecondition, reasonAiProviderNotConfigured)
}

// The check, the switch and the audit are stored together or not at all.
func TestSpendCheckIsOneTransaction(t *testing.T) {
	s := newSpendTest(t)
	s.check("first", "ok [] - - 0 0 0 0")
	s.toman = "1000"
	s.after(15 * time.Minute)
	broken := errors.New("broken")
	if _, err := s.deps.checkSpend(context.Background(), pgtype.UUID{}, func(pgx.Tx, pgtype.UUID, time.Time) error { return broken }); !errors.Is(err, broken) {
		t.Fatalf("error = %v", err)
	}
	if s.count("ai_spend_checks") != 1 || s.count("ai_settings WHERE ai_enabled") != 1 || s.count("ai_audit") != 0 {
		t.Error("a part of the check was stored")
	}
}
