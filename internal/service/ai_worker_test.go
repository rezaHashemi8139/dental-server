package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

func TestCostLookupProblem(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{nil, "not_found"},
		{&provider.Error{Category: provider.RateLimited, Status: 429}, "rate_limited"},
		{&provider.Error{Category: provider.Timeout}, "timeout"},
		{&provider.Error{Category: provider.Unavailable, Status: 503}, "unavailable"},
		{&provider.Error{Category: provider.Auth, Status: 401}, "auth"},
		{fmt.Errorf("lookup: %w", &provider.Error{Category: provider.BadRequest, Status: 400}), "invalid_response"},
		// Not sent: it is no attempt.
		{&provider.Error{Category: provider.RateLimited}, ""},
		{&provider.Error{Category: provider.Cancelled}, ""},
		{errors.New("AI is switched off"), ""},
	} {
		if got := costLookupProblem(test.err); got != test.want {
			t.Errorf("%v: %q, want %q", test.err, got, test.want)
		}
	}
}

// With custom rates the price does not follow the cost, and a failed call is free: the exact
// cost of either changes the profit only.
func TestExactCharge(t *testing.T) {
	for _, test := range []struct {
		name      string
		pricing   aiPricing
		succeeded bool
		want      string
	}{
		{"markup", aiPricing{mode: "markup", markup: "20"}, true, "120.000000"},
		{"multiplier", aiPricing{mode: "multiplier", multiplier: "1.5"}, true, "150.000000"},
		{"failed call", aiPricing{mode: "markup", markup: "20"}, false, "77.000000"},
		{"custom rates", aiPricing{mode: "custom_rates"}, true, "77.000000"},
	} {
		if got := test.pricing.exactCharge(rat("100"), test.succeeded, "77").FloatString(6); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
}

// queueCost makes a stored call wait for its exact cost, and returns its request id.
func (e *assistantDB) queueCost(call pgtype.UUID, now time.Time) (requestID string) {
	e.t.Helper()
	e.exec(`INSERT INTO ai_cost_queue (provider_call_id, provider_key, provider_request_id, next_attempt_at, created_at)
		SELECT id, provider_key, provider_request_id, $2, $2 FROM ai_provider_calls WHERE id = $1`, call, now)
	if err := e.deps.DB.QueryRow(context.Background(), `SELECT provider_request_id FROM ai_provider_calls WHERE id = $1`, call).Scan(&requestID); err != nil {
		e.t.Fatal(err)
	}
	return requestID
}

func (e *assistantDB) bill() {
	e.t.Helper()
	if err := e.deps.runAiBilling(context.Background(), time.Time{}); err != nil {
		e.t.Fatal(err)
	}
}

// wantCall compares a call: cost status, cost, charge, rate and its source.
func (e *assistantDB) wantCall(what string, call pgtype.UUID, want string) {
	e.t.Helper()
	var got string
	if err := e.deps.DB.QueryRow(context.Background(), `
		SELECT concat_ws(' ', cost_status, trim_scale(cost_rials), trim_scale(charge_rials), trim_scale(rials_per_usd), rate_source)
		FROM ai_provider_calls WHERE id = $1`, call).Scan(&got); err != nil {
		e.t.Fatal(err)
	}
	if got != want {
		e.t.Errorf("%s: %s, want %s", what, got, want)
	}
}

// wantBooks checks that the counters of every month and day equal the ledger, and that no
// reservation is left.
func (e *assistantDB) wantBooks(what string) {
	e.t.Helper()
	for name, wrong := range map[string]string{
		"month": `ai_owner_month_spend s WHERE s.reserved_charge_rials <> 0
			OR s.cost_rials <> (SELECT coalesce(sum(c.cost_rials), 0) FROM ai_provider_calls c WHERE c.owner_user_id = s.owner_user_id
				AND c.created_at >= s.period_start AND c.created_at < s.period_start + interval '29 days')
			OR s.charge_rials <> (SELECT coalesce(sum(c.charge_rials), 0) FROM ai_provider_calls c WHERE c.owner_user_id = s.owner_user_id
				AND c.created_at >= s.period_start AND c.created_at < s.period_start + interval '29 days')`,
		"day": `ai_daily_spend s WHERE s.reserved_cost_rials <> 0
			OR s.cost_rials <> (SELECT coalesce(sum(c.cost_rials), 0) FROM ai_provider_calls c WHERE (c.created_at AT TIME ZONE 'Asia/Tehran')::date = s.day)`,
		"charge": `ai_provider_calls c WHERE (SELECT count(*) FROM ai_ledger l WHERE l.provider_call_id = c.id AND l.entry_type = 'charge') <> 1
			OR c.charge_rials <> (SELECT sum(charge_rials) FROM ai_ledger l WHERE l.provider_call_id = c.id)
			OR c.cost_rials <> (SELECT sum(provider_cost_rials) FROM ai_ledger l WHERE l.provider_call_id = c.id)`,
	} {
		if n := e.count(wrong); n != 0 {
			e.t.Errorf("%s: %d wrong rows (%s)", what, n, name)
		}
	}
}

// Every figure of contract 6.4: whose rate counts, what is held and why. The estimate is 150
// rials at 1,000,000 rials per USD (0.00015 USD), 20 % markup.
func TestExactCosts(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	at := time.Now().Add(-time.Hour)
	cost := func(unit, irt, grant, source string) provider.ExactCost {
		return provider.ExactCost{Unit: unit, PaidIRT: irt, PaidGrantIRT: grant, Currency: "UNIT", Source: source}
	}
	tests := []struct {
		name  string
		cost  provider.ExactCost
		want  string // of the call
		holds string
	}{
		// Paid from dollar credit: no rate of its own, so the administrator's.
		{"credit", cost("0.0002", "0", "0", "credit"), "exact 200 240 1000000 admin", ""},
		{"more digits than the column", cost("1.234567890123456e-4", "0", "0", "credit"), "exact 123.456789 148.148147 1000000 admin", ""},
		// 21 toman for 0.0002 USD: 1,050,000 rials per USD.
		{"balance", cost("0.0002", "21", "0", "balance"), "exact 210 252 1050000 provider", ""},
		{"package and grant", cost("0.0002", "10.5", "10.5", "credit_package"), "exact 210 252 1050000 provider", ""},
		// Below 20 toman, rounding would make the rate wrong.
		{"small amount", cost("0.0001", "13", "0", "balance"), "exact 100 120 1000000 admin", ""},
		{"ten times the estimate", cost("0.0015", "0", "0", "credit"), "exact 1500 1800 1000000 admin", ""},
		{"above ten times", cost("0.001501", "0", "0", "credit"), "held 150 180 1000000 admin", "over_estimate"},
		// The band is 25 % around the administrator's rate.
		{"edge of the band", cost("0.0002", "25", "0", "balance"), "exact 250 300 1250000 provider", ""},
		{"outside the band", cost("0.0002", "25.1", "0", "balance"), "held 150 180 1000000 admin", "rate_outside_band"},
		{"credit and toman", cost("0.0002", "20", "0", "credit"), "held 150 180 1000000 admin", "mixed_payment"},
		{"toman without dollars", cost("0", "20", "0", "balance"), "held 150 180 1000000 admin", "no_unit"},
		{"unknown source", cost("0.0002", "0", "0", "voucher"), "held 150 180 1000000 admin", "unknown_source"},
		{"negative", cost("-0.0002", "0", "0", "credit"), "held 150 180 1000000 admin", "negative"},
		{"two reasons", cost("0.003", "0", "0", "Gift Card!"), "held 150 180 1000000 admin", "over_estimate,unknown_source"},
	}
	e.exec(`UPDATE ai_settings SET provider_rate_band_percent = 25`)
	calls, known := make([]pgtype.UUID, len(tests)), []provider.ExactCost{}
	for i, test := range tests {
		calls[i] = e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: at, cost: "150", charge: "180", costStatus: "pending"})
		test.cost.RequestID = e.queueCost(calls[i], at)
		known = append(known, test.cost)
	}
	lookups := 0
	e.ai.Costs = func(ids []string) ([]provider.ExactCost, error) {
		lookups++
		if len(ids) != len(tests) {
			t.Errorf("%d calls in one lookup, want %d", len(ids), len(tests))
		}
		return known, nil
	}
	for range 2 { // the second time nothing is left to do
		e.bill()
	}
	if lookups != 1 {
		t.Errorf("%d lookups, want 1", lookups)
	}
	for i, test := range tests {
		e.wantCall(test.name, calls[i], test.want)
		var holds string
		if err := e.deps.DB.QueryRow(context.Background(), `SELECT array_to_string(hold_reasons, ',') FROM ai_provider_costs WHERE provider_call_id = $1`, calls[i]).
			Scan(&holds); err != nil || holds != test.holds {
			t.Errorf("%s: held for %q (%v), want %q", test.name, holds, err, test.holds)
		}
	}
	if n := e.count(`ai_cost_queue`); n != 0 {
		t.Errorf("%d calls still wait", n)
	}
	e.wantBooks("after the lookup")
}

// The margin of custom rates moves with the exact cost, the price does not (N-6).
func TestExactCostOfCustomRates(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	e.exec(`INSERT INTO ai_pricing_versions (valid_from, mode, rate_input_per_1m_rials, rate_cached_input_per_1m_rials, rate_output_per_1m_rials,
		rate_audio_per_minute_rials, rate_per_image_rials, reason, created_by, created_by_name) VALUES (now(), 'custom_rates', 1000, 1000, 1000, 0, 0, 'test', uuidv7(), 'test')`)
	at := time.Now().Add(-time.Hour)
	call := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: at, cost: "150", charge: "77", costStatus: "pending", pricing: "custom_rates"})
	// A reply without token counts was charged the worst case.
	silent := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: at, cost: "150", charge: "99", costStatus: "pending", pricing: "custom_rates", noUsage: true})
	var costs []provider.ExactCost
	for _, id := range []pgtype.UUID{call, silent} {
		costs = append(costs, provider.ExactCost{RequestID: e.queueCost(id, at), Unit: "0.0002", PaidIRT: "0", PaidGrantIRT: "0", Currency: "UNIT", Source: "credit"})
	}
	e.ai.Costs = func([]string) ([]provider.ExactCost, error) { return costs, nil }
	e.bill()
	e.wantCall("custom rates", call, "exact 200 77 1000000 admin")
	e.wantCall("custom rates without usage", silent, "exact 200 99 1000000 admin")
	e.wantBooks("custom rates")
}

// A cost that does not come is asked for again, less and less often, and given up only after
// a day and five lookups. What was not sent is no attempt (AC-79).
func TestExactCostNotFound(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	start := time.Now()
	now := start
	e.deps.Now = func() time.Time { return now }
	call := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: start, cost: "150", charge: "180", costStatus: "pending"})
	e.queueCost(call, start)
	queue := func(what, want string) {
		t.Helper()
		if got := e.text(`SELECT concat_ws(' ', attempts, last_error, lease_until IS NOT NULL) FROM ai_cost_queue`); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	lookups := 0
	var answer error
	e.ai.Costs = func([]string) ([]provider.ExactCost, error) { lookups++; return nil, answer }

	answer = &provider.Error{Category: provider.RateLimited} // our own limit: not sent
	e.bill()
	queue("own rate limit", "0 f")
	answer = &provider.Error{Category: provider.RateLimited, Status: 429}
	e.bill()
	queue("AvalAI's limit", "1 rate_limited f")
	answer = nil
	e.bill()
	if lookups != 2 {
		t.Errorf("%d lookups, want 2: the next one is due after a minute", lookups)
	}
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute} {
		now = now.Add(wait)
		e.bill()
		queue("not found", fmt.Sprint(i+2, " not_found f"))
	}

	// The kill switch: nothing is asked for a day, and nothing is given up.
	e.exec(`UPDATE ai_settings SET ai_enabled = false`)
	e.deps.AIGate.Changed()
	now = start.Add(25 * time.Hour)
	e.bill()
	queue("AI switched off", "4 not_found f")
	e.exec(`UPDATE ai_settings SET ai_enabled = true`)
	e.deps.AIGate.Changed()
	// A server that stopped in the middle of a lookup: its claim ends.
	e.exec(`UPDATE ai_cost_queue SET lease_until = $1`, now.Add(time.Minute))
	e.bill()
	queue("claimed", "4 not_found t")
	now = now.Add(costLease)
	e.bill()
	e.wantCall("given up", call, "failed 150 180 1000000 admin")
	if n := e.count(`ai_cost_queue`); n != 0 || lookups != 6 {
		t.Errorf("%d calls wait after %d lookups", n, lookups)
	}
	e.wantBooks("given up")
}

// AvalAI may list a call before its cost is final, and a call is corrected only once: 0 is
// asked for again (SEC-041, N-9). At the end only a call without any work is free.
func TestExactCostZero(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	start := time.Now()
	now := start
	e.deps.Now = func() time.Time { return now }
	seed := func(status string, noUsage bool) pgtype.UUID {
		charge := "180"
		if status == "failed" {
			charge = "0"
		}
		return e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: start, cost: "150", charge: charge, status: status, costStatus: "pending", noUsage: noUsage})
	}
	later, answered, silent, failed := seed("succeeded", false), seed("succeeded", false), seed("succeeded", true), seed("failed", true)
	costs := map[string]string{}
	names := map[pgtype.UUID]string{}
	for _, call := range []pgtype.UUID{later, answered, silent, failed} {
		names[call] = e.queueCost(call, start)
		costs[names[call]] = "0"
	}
	e.ai.Costs = func(ids []string) (found []provider.ExactCost, err error) {
		for _, id := range ids {
			found = append(found, provider.ExactCost{RequestID: id, Unit: costs[id], PaidIRT: "0.0", PaidGrantIRT: "0", Currency: "UNIT", Source: "credit"})
		}
		return found, nil
	}
	e.bill()
	for _, call := range []pgtype.UUID{later, answered, silent} {
		e.wantCall("early 0", call, "pending 150 180 1000000 admin")
	}
	e.wantCall("early 0 of a failed call", failed, "pending 150 0 1000000 admin")

	costs[names[later]] = "0.0002"
	now = now.Add(time.Minute)
	e.bill()
	e.wantCall("final cost", later, "exact 200 240 1000000 admin")

	for _, wait := range []time.Duration{2 * time.Minute, 5 * time.Minute, 24 * time.Hour} {
		now = now.Add(wait)
		e.bill()
	}
	e.wantCall("still 0", answered, "failed 150 180 1000000 admin")
	e.wantCall("still 0, no token counts", silent, "failed 150 180 1000000 admin")
	e.wantCall("still 0, no work", failed, "exact 0 0 1000000 admin")
	if n := e.count(`ai_cost_queue`); n != 0 {
		t.Errorf("%d calls still wait", n)
	}
	e.wantBooks("0 for good")
}

// A panic in one part stops neither the others nor the next round, and gives the lock back (N-8).
func TestBillingGoesOnAfterPanic(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	_, end := persianMonthBounds(1405, 9)
	e.deps.Now = func() time.Time { return end.Add(time.Hour) }
	call := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: end.Add(-time.Minute), cost: "150", charge: "180", costStatus: "pending"})
	id := e.queueCost(call, end)
	broken := true
	e.ai.Costs = func([]string) ([]provider.ExactCost, error) {
		if broken {
			panic("test")
		}
		return []provider.ExactCost{{RequestID: id, Unit: "0.0002", PaidIRT: "0", PaidGrantIRT: "0", Currency: "UNIT", Source: "credit"}}, nil
	}
	if err := e.deps.runAiBilling(context.Background(), time.Time{}); err == nil {
		t.Error("the panic is no error")
	}
	if got := e.text(`SELECT status FROM ai_statements`); got != "provisional" {
		t.Errorf("the month is %s after a panic in another part", got)
	}
	broken = false
	e.deps.Now = func() time.Time { return end.Add(time.Hour + costLease + time.Second) }
	e.bill()
	e.wantCall("next round", call, "exact 200 240 1000000 admin")
}

func TestGuarded(t *testing.T) {
	want := errors.New("x")
	if err := guarded("test", func() error { return want }); err != want {
		t.Errorf("error %v", err)
	}
	if err := guarded("test", func() error { return nil }); err != nil {
		t.Errorf("error %v", err)
	}
	if err := guarded("test", func() error { panic("test") }); err == nil {
		t.Error("no error after a panic")
	}
}

// A call is billed once, whoever tries it and however often.
func TestBillCallOnce(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	call := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: time.Now(), cost: "150", charge: "180"})
	failed := make(chan error, 8)
	for range cap(failed) {
		go func() {
			failed <- pgx.BeginFunc(context.Background(), e.deps.DB, func(tx pgx.Tx) error {
				_, err := billCall(context.Background(), tx, call, time.Now())
				return err
			})
		}()
	}
	for range cap(failed) {
		if err := <-failed; err != nil {
			t.Error(err)
		}
	}
	e.wantBooks("eight at once")
	if n := e.count(`ai_statements`); n != 1 {
		t.Errorf("%d statements, want 1", n)
	}
}

// The draft of a month closes five minutes after its end, but not while the clocks differ.
func TestCloseAiMonths(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	_, end := persianMonthBounds(1405, 9)
	e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: end.Add(-time.Second), cost: "150", charge: "180"})
	status := func(what string, now time.Time, want string) {
		t.Helper()
		e.deps.Now = func() time.Time { return now }
		e.bill()
		if got := e.text(`SELECT status FROM ai_statements`); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	status("before the end", end.Add(4*time.Minute), "draft")
	e.deps.SystemTime = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	status("clocks differ", end.Add(5*time.Minute), "draft")
	e.deps.SystemTime = nil
	status("five minutes later", end.Add(5*time.Minute), "provisional")
}

func TestResolveAiHeldCost(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.usageAdmin()
	at := time.Now().Add(-time.Hour)
	seed := func(reasons string) pgtype.UUID {
		usd := "0.0002"
		if reasons == "negative" {
			usd = "-0.0002"
		}
		return e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali", at: at, cost: "150", charge: "180", costStatus: "held", exactUSD: usd, heldText: reasons})
	}
	resolve := func(id pgtype.UUID, accept bool) (*dentalv1.ResolveAiHeldCostResponse, error) {
		return admin.ResolveAiHeldCost(ctx, &dentalv1.ResolveAiHeldCostRequest{UsageId: uuidBytes(id), Accept: accept, Reason: "checked with AvalAI"})
	}
	accepted, kept, negative := seed("unknown_source"), seed("unknown_source"), seed("negative")
	e.bill()

	res, err := resolve(accepted, true)
	if err != nil {
		t.Fatal(err)
	}
	if r := res.GetRecord(); r.GetCostStatus() != dentalv1.AiCostStatus_AI_COST_STATUS_EXACT || r.GetProviderCostRialsDec() != "200" || r.GetChargeRialsDec() != "240" || r.GetHeld() != nil {
		t.Errorf("accepted: %v", r)
	}
	if res, err = resolve(kept, false); err != nil || res.GetRecord().GetCostStatus() != dentalv1.AiCostStatus_AI_COST_STATUS_ESTIMATED || res.GetRecord().GetChargeRialsDec() != "180" {
		t.Errorf("kept: %v, %v", res, err)
	}
	_, err = resolve(negative, true)
	wantReason(t, "negative cost accepted", err, reasonAiCostNegative)
	_, err = resolve(accepted, false)
	wantReason(t, "decided twice", err, reasonAiCostNotHeld)
	_, err = resolve(randomUUID(), true)
	wantReason(t, "no such call", err, reasonAiUsageNotFound)
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("no such call: %v", err)
	}
	if n := e.count(`ai_audit WHERE object_type = 'usage' AND reason = 'checked with AvalAI'
		AND (action, new_value ->> 'charge_rials', old_value ->> 'held_cost_rials') IN (('accept', '240', '200'), ('keep_estimate', '180', '200'))`); n != 2 {
		t.Errorf("%d audit rows, want 2", n)
	}
	if _, err := resolve(negative, false); err != nil {
		t.Error(err)
	}
	e.wantBooks("decided")
}
