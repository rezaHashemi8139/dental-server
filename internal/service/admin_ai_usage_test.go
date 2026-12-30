package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/provider"
)

func TestAiUsageFilter(t *testing.T) {
	moment := func(text string) *timestamppb.Timestamp {
		at, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return timestamppb.New(at)
	}
	month := &dentalv1.AiMonth{Year: 1405, Month: 10}
	for name, wrong := range map[string]*dentalv1.AiUsageFilter{
		"month and range": {Month: month, From: moment("2026-12-01T00:00:00Z")},
		"empty range":     {From: moment("2026-12-01T00:00:00Z"), To: moment("2026-12-01T00:00:00Z")},
		"no such time":    {From: &timestamppb.Timestamp{Nanos: -1}, To: moment("2026-12-01T00:00:00Z")},
		"no period":       {OwnerId: bytes.Repeat([]byte{7}, 16)},
		"no end":          {From: moment("2026-12-01T00:00:00Z")},
		"no beginning":    {To: moment("2026-12-01T00:00:00Z")},
	} {
		if _, ok := aiUsageFilterFrom(wrong); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	id := bytes.Repeat([]byte{7}, 16)
	all, ok := aiUsageFilterFrom(&dentalv1.AiUsageFilter{Month: month, OwnerId: id, SubscriptionId: id, ClinicId: id, InstallationId: id, UserId: id, ModelId: id,
		ProviderId: "avalai", Task: dentalv1.AiTaskType_AI_TASK_TYPE_VISION, TurnOutcome: dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_OPEN,
		CostStatus: dentalv1.AiCostStatus_AI_COST_STATUS_HELD})
	if !ok || len(all.args) != 12 || strings.Count(all.where, " AND ") != 12 || !strings.Contains(all.where, "$12") || all.period != "1405-10" ||
		all.shown["task"] != "vision" || all.shown["turn_status"] != "open" || all.shown["cost_status"] != "held" {
		t.Errorf("filter = %+v, %v", all, ok)
	}
}

func TestPercentAndRounding(t *testing.T) {
	for _, test := range []struct {
		amount string
		budget int64
		want   uint32
	}{{"0", 0, 0}, {"-5", 100, 0}, {"1", 0, 100}, {"99.999999", 100, 99}, {"100", 100, 100}, {"250", 100, 250}, {"99999999999999999999", 1, 4294967295}} {
		if got := aiPercentOf(test.amount, test.budget); got != test.want {
			t.Errorf("%s of %d: %d %%, want %d", test.amount, test.budget, got, test.want)
		}
	}
	for in, want := range map[string]int64{"0": 0, "0.499999": 0, "0.5": 1, "2.5": 3, "-0.5": -1, "-0.499999": 0, "-2.5": -3, "-3": -3} {
		if got := wholeRials(rat(in)); got != want {
			t.Errorf("wholeRials(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestCSVCells(t *testing.T) {
	for in, want := range map[string]string{"": "", "Ali": "Ali", "=1+1": "'=1+1", "+1": "'+1", "-1": "'-1", "@a": "'@a", "\t=1": "' =1", "a\r\nb\tc": "a  b c", "a=1": "a=1",
		"x;=HYPERLINK(1)": "x =HYPERLINK(1)", ";=1": "' =1", "کلینیک": "کلینیک"} {
		if got := csvText(in); got != want {
			t.Errorf("csvText(%q) = %q, want %q", in, got, want)
		}
	}
	r := &dentalv1.AiUsageRecord{CreatedAt: timestamppb.New(time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)), OwnerName: "=HYPERLINK()",
		ProviderCostRialsDec: "10.5", ChargeRialsDec: "0"}
	row := aiUsageCSVRow(r)
	if len(row) != len(aiUsageCSVHeader) {
		t.Fatalf("%d cells for %d columns", len(row), len(aiUsageCSVHeader))
	}
	cell := func(name string) string { return row[slices.Index(aiUsageCSVHeader, name)] }
	if cell("created_at_tehran") != "2026-12-23 00:30:00" || cell("owner") != "'=HYPERLINK()" || cell("margin_rials") != "-10.5" {
		t.Errorf("row = %q", row)
	}
}

// aiSeed is a finished call to store. Its owner has one clinic, installation and user.
type aiSeed struct {
	owner              byte
	ownerName          string
	at                 time.Time
	task               string // assistant_text
	status             string // succeeded
	costStatus         string // estimated
	usd, cost, charge  string
	turnStatus         string // completed
	turnFailure        string
	exactUSD, heldText string      // stored exact cost, paid from dollar credit; reasons why it is held
	pricing            string      // mode of the version; the oldest one
	noUsage            bool        // the reply had no token counts
	account            pgtype.UUID // the owner's account, if owner is not one of its own
}

// seedAiCall stores a turn with one call, as the assistant would, and returns the call's id.
func (e *assistantDB) seedAiCall(s aiSeed) pgtype.UUID {
	e.t.Helper()
	or := func(value, usual string) string {
		if value == "" {
			return usual
		}
		return value
	}
	owner, conversation := aiTestID(s.owner), randomUUID()
	if s.account.Valid {
		owner = s.account
	}
	e.exec(`INSERT INTO ai_conversations (id, installation_id, user_id, created_at, last_turn_at) VALUES ($1, $2, $3, $4, $4)`, conversation, aiTestID(s.owner+1), aiTestID(s.owner+2), s.at)
	var id pgtype.UUID
	err := e.deps.DB.QueryRow(context.Background(), `
		WITH turn AS (
			INSERT INTO ai_turns (client_turn_id, conversation_id, owner_user_id, subscription_id, clinic_id, installation_id, user_id, owner_name, clinic_name,
				installation_name, user_name, client_role_id, user_is_owner, user_is_clinic_admin, user_is_doctor, tool_catalog_version, has_text, status,
				failure_reason, step, created_at, updated_at, completed_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, 'Clinic of ' || $7::text, 'PC', 'User of ' || $7::text, 'staff', false, false, false, 1, true,
				$8, $9, 1, $10, $10, $10)
			RETURNING id)
		INSERT INTO ai_provider_calls (turn_id, attempt_no, owner_user_id, subscription_id, clinic_id, installation_id, user_id, provider_key, model_id, task_type,
			operation, routing, client_request_id, provider_request_id, max_output_tokens, model_price_id, admin_rate_id, pricing_version_id, reserved_cost_rials,
			reserved_charge_rials, status, error_category, input_tokens, cached_input_tokens, output_tokens, reasoning_tokens, total_tokens, est_cost_usd, est_cost_rials,
			cost_status, cost_rials, charge_rials, rials_per_usd, rate_source, created_at, completed_at)
		SELECT turn.id, 1, $2, $3, $4, $5, $6, 'avalai', m.id, $11, 'chat', '{"stage":"answer","reason":"fixed","candidates":2,"estimated_cost_usd":"0.0050"}',
			gen_random_uuid(), 'seed-' || turn.id, 2048, m.price, (SELECT id FROM ai_exchange_rates ORDER BY valid_from LIMIT 1), (SELECT id FROM ai_pricing_versions WHERE $17 IN ('', mode) ORDER BY version_no LIMIT 1),
			1000, 1200, $12, CASE WHEN $12 = 'failed' THEN 'timeout' END, 1000 * u.n, 200 * u.n, 100 * u.n, 40 * u.n, 1100 * u.n, $13::numeric, $14::numeric, $15, $14::numeric, $16::numeric,
			(SELECT rials_per_usd FROM ai_exchange_rates ORDER BY valid_from LIMIT 1), 'admin', $10::timestamptz, $10::timestamptz
		FROM turn, (SELECT CASE WHEN NOT $18::boolean THEN 1 END AS n) u,
			(SELECT m.id, p.id AS price FROM ai_models m JOIN ai_model_prices p ON p.model_id = m.id ORDER BY m.id, p.valid_from LIMIT 1) m
		RETURNING id`,
		conversation, owner, aiTestID(s.owner+3), aiTestID(s.owner+4), aiTestID(s.owner+1), aiTestID(s.owner+2), s.ownerName,
		or(s.turnStatus, turnCompleted), s.turnFailure, s.at, or(s.task, taskAssistantText), or(s.status, "succeeded"), or(s.usd, "0.00015"), s.cost,
		or(s.costStatus, "estimated"), s.charge, s.pricing, s.noUsage).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	if s.exactUSD != "" {
		reasons, source := []string{}, "credit"
		if s.heldText != "" {
			reasons = strings.Split(s.heldText, ",")
		}
		if slices.Contains(reasons, "unknown_source") {
			source = "voucher"
		}
		e.exec(`INSERT INTO ai_provider_costs (provider_call_id, amount_usd, currency, paid_irt, paid_grant_irt, paid_source, rate_source, rials_per_usd, cost_rials, hold_reasons, fetched_at)
			SELECT id, $2::numeric, 'UNIT', 0, 0, $4, 'admin', rials_per_usd, round($2::numeric * rials_per_usd, 6), $3, now() FROM ai_provider_calls WHERE id = $1`, id, s.exactUSD, reasons, source)
	}
	return id
}

// usageAdmin is an administrator of the assistant's test server.
func (e *assistantDB) usageAdmin() dentalv1connect.AdminServiceClient {
	e.deps.AdminSessionTTL = 100_000 * time.Hour
	return e.admin(e.newAdmin("root"))
}

// A real turn of two calls, as the administrators see it.
func TestAiUsageOfTurn(t *testing.T) {
	e := newAssistantDB(t, searchThenAnswer)
	ctx := context.Background()
	first := e.start(startRequest(1, "Find Ali Rezaei"))
	if done := e.submit(results(first, oneMatch)); done.GetStatus() != completed {
		t.Fatalf("turn = %v", done)
	}
	admin := e.usageAdmin()
	list, err := admin.ListAiUsage(ctx, &dentalv1.ListAiUsageRequest{Filter: &dentalv1.AiUsageFilter{Month: aiMonthOf(time.Now())}})
	if err != nil || len(list.GetItems()) != 2 || list.GetTotalCount() != 2 || list.GetTotals().GetTurns() != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	answer := list.GetItems()[0] // the newest
	// 1000 tokens at 0.1 and 100 at 0.5 dollars a million: 0.00015 dollars, 150 rials, 180 with the markup.
	if answer.GetEstimatedCostDec() != "0.00015" || answer.GetProviderCostRialsDec() != "150" || answer.GetChargeRialsDec() != "180" || answer.GetExactCostDec() != "" ||
		answer.GetCostStatus() != dentalv1.AiCostStatus_AI_COST_STATUS_PENDING || answer.GetExchangeRateDec() != "1000000" || answer.GetAttempt() != 2 ||
		answer.GetTokens().GetInput() != 1000 || answer.GetModelId() != "m" || answer.GetPricingVersion() != 1 || !answer.GetSucceeded() || answer.Held != nil ||
		answer.GetExchangeRateSource() != dentalv1.AiRateSource_AI_RATE_SOURCE_ADMIN || answer.GetRoleId() != "staff" ||
		answer.GetTask() != dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS || answer.GetOperation() != dentalv1.AiOperation_AI_OPERATION_CHAT {
		t.Errorf("record = %v", answer)
	}

	turn, err := admin.GetAiTurn(ctx, &dentalv1.GetAiTurnRequest{TurnId: answer.GetTurnId()})
	if err != nil || turn.GetOutcome() != dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_COMPLETED || turn.GetSteps() != 2 || len(turn.GetCalls()) != 2 ||
		turn.GetCalls()[0].GetAttempt() != 1 || len(turn.GetRouting()) != 2 || turn.GetRouting()[0].GetReasonCode() != "fixed" ||
		turn.GetRouting()[0].GetStage() != "rules" || turn.GetRouting()[0].GetFallbackUsed() ||
		turn.GetRouting()[0].GetChosenModelId() != "m" || rat(turn.GetRouting()[0].GetEstimatedCostDec()).Sign() <= 0 || turn.GetTotals().GetCalls() != 2 {
		t.Errorf("turn = %v, %v", turn, err)
	}
	// No content of the request or the answer, whatever the message is.
	for _, text := range []string{list.String(), turn.String()} {
		if strings.Contains(text, "Rezaei") || strings.Contains(text, "p_x7q2mk9a4b") {
			t.Error("the usage holds content")
		}
	}
	_, err = admin.GetAiTurn(ctx, &dentalv1.GetAiTurnRequest{TurnId: make([]byte, 16)})
	wantReason(t, "unknown turn", err, "ai_turn_not_found")

	owner, err := admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: answer.GetOwnerId()})
	o := owner.GetOwner()
	if err != nil || rat(o.GetMonthChargeSplit().GetPendingRialsDec()).Cmp(big.NewRat(o.GetMonthChargeRials(), 1)) != 0 || o.GetMonthChargeRials() <= 180 ||
		o.PricingOverride != nil || o.GetPaymentBlocked() || o.GetPaymentBlockLifted() || o.GetTrialCreditGrantedRials() != 0 {
		t.Errorf("owner = %v, %v", o, err)
	}
	if _, err := admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: answer.GetOwnerId(), AiEnabled: true, MonthlyBudgetRials: &o.MonthChargeRials, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.SetAiOwnerPricing(ctx, &dentalv1.SetAiOwnerPricingRequest{OwnerId: answer.GetOwnerId(), Terms: multiplier("2"), Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if owner, err = admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: answer.GetOwnerId()}); err != nil || owner.GetOwner().GetBudgetUsedPercent() != 100 ||
		owner.GetOwner().GetPricingOverride().GetTerms().GetMultiplierDec() != "2" {
		t.Errorf("owner with a budget and a price = %v, %v", owner, err)
	}
}

func TestAiUsageReports(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.usageAdmin()
	start, end := persianMonthBounds(1405, 9)
	month := &dentalv1.AiMonth{Year: 1405, Month: 9}
	at := start.Add(48 * time.Hour)
	held := e.seedAiCall(aiSeed{owner: 100, ownerName: "=Ali", at: start, cost: "150", charge: "180", costStatus: "held", exactUSD: "0.002", heldText: "over_estimate"})
	e.seedAiCall(aiSeed{owner: 100, ownerName: "=Ali", at: at, cost: "200", charge: "240", costStatus: "exact", exactUSD: "0.0002"})
	failed := e.seedAiCall(aiSeed{owner: 100, ownerName: "Ali (new name)", at: at.Add(time.Hour), cost: "150.5", charge: "0", status: "failed", turnStatus: turnFailed, turnFailure: "ai_unavailable"})
	e.seedAiCall(aiSeed{owner: 120, ownerName: "Sara", at: end.Add(-time.Second), cost: "1000", charge: "1200.25", costStatus: "failed", task: "vision"})
	e.seedAiCall(aiSeed{owner: 120, ownerName: "Sara", at: at, cost: "10", charge: "12", costStatus: "pending"})
	// Not in the month: the moment before it and the moment after it.
	e.seedAiCall(aiSeed{owner: 120, ownerName: "Sara", at: start.Add(-time.Second), cost: "7777", charge: "7777"})
	e.seedAiCall(aiSeed{owner: 120, ownerName: "Sara", at: end, cost: "7777", charge: "7777"})

	list := func(filter *dentalv1.AiUsageFilter) *dentalv1.ListAiUsageResponse {
		t.Helper()
		res, err := admin.ListAiUsage(ctx, &dentalv1.ListAiUsageRequest{Filter: filter})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	all := list(&dentalv1.AiUsageFilter{Month: month})
	totals := all.GetTotals()
	if all.GetTotalCount() != 5 || totals.GetTurns() != 5 || totals.GetExactCalls() != 1 || totals.GetProviderCostRialsDec() != "1510.5" || totals.GetChargeRialsDec() != "1632.25" ||
		totals.GetMarginRialsDec() != "121.75" || totals.GetProviderCostUsdDec() != "0.0008" {
		t.Errorf("totals = %v", totals)
	}
	if s := totals.GetChargeSplit(); s.GetExactRialsDec() != "240" || s.GetEstimatedRialsDec() != "0" || s.GetPendingRialsDec() != "12" || s.GetFailedRialsDec() != "1200.25" || s.GetHeldRialsDec() != "180" {
		t.Errorf("charges by state = %v", s)
	}
	if s := totals.GetProviderCostSplit(); s.GetExactRialsDec() != "200" || s.GetEstimatedRialsDec() != "150.5" || s.GetHeldRialsDec() != "150" {
		t.Errorf("costs by state = %v", s)
	}
	id := func(n byte) []byte { return uuidBytes(aiTestID(n)) }
	for name, test := range map[string]struct {
		filter *dentalv1.AiUsageFilter
		want   uint32
	}{
		"owner":        {&dentalv1.AiUsageFilter{Month: month, OwnerId: id(100)}, 3},
		"installation": {&dentalv1.AiUsageFilter{Month: month, InstallationId: id(101)}, 3},
		"user":         {&dentalv1.AiUsageFilter{Month: month, UserId: id(122)}, 2},
		"subscription": {&dentalv1.AiUsageFilter{Month: month, SubscriptionId: id(103)}, 3},
		"clinic":       {&dentalv1.AiUsageFilter{Month: month, ClinicId: id(124)}, 2},
		"provider":     {&dentalv1.AiUsageFilter{Month: month, ProviderId: "other"}, 0},
		"photos":       {&dentalv1.AiUsageFilter{Month: month, Task: dentalv1.AiTaskType_AI_TASK_TYPE_VISION}, 1},
		"failed turns": {&dentalv1.AiUsageFilter{Month: month, TurnOutcome: dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_FAILED}, 1},
		"held":         {&dentalv1.AiUsageFilter{Month: month, CostStatus: dentalv1.AiCostStatus_AI_COST_STATUS_HELD}, 1},
		"range":        {&dentalv1.AiUsageFilter{From: timestamppb.New(at), To: timestamppb.New(at.Add(time.Hour))}, 2},
		"all of it":    {&dentalv1.AiUsageFilter{From: timestamppb.New(start.Add(-time.Hour)), To: timestamppb.New(end.Add(time.Hour))}, 7},
	} {
		if got := list(test.filter); got.GetTotalCount() != test.want || got.GetTotals().GetCalls() != test.want || len(got.GetItems()) != int(test.want) {
			t.Errorf("%s: %d calls, want %d", name, got.GetTotalCount(), test.want)
		}
	}
	if page, err := admin.ListAiUsage(ctx, &dentalv1.ListAiUsageRequest{Filter: &dentalv1.AiUsageFilter{Month: month}, Page: 2, PageSize: 2}); err != nil ||
		len(page.GetItems()) != 2 || page.GetTotalCount() != 5 || page.GetTotals().GetChargeRialsDec() != "1632.25" || !bytes.Equal(page.GetItems()[0].GetId(), all.GetItems()[2].GetId()) {
		t.Errorf("second page = %v, %v", page, err)
	}

	for _, r := range all.GetItems() {
		switch {
		case bytes.Equal(r.GetId(), uuidBytes(held)):
			// 0.002 dollars instead of 0.00015: shown beside the estimate, not instead of it.
			h := r.GetHeld()
			if h.GetCostRialsDec() != "2000" || h.GetChargeRialsDec() != "2400" || !h.GetCanAccept() || !slices.Equal(h.GetReasons(), []dentalv1.AiHoldReason{dentalv1.AiHoldReason_AI_HOLD_REASON_OVER_ESTIMATE}) ||
				r.GetProviderCostRialsDec() != "150" || r.GetExactCostDec() != "" {
				t.Errorf("held record = %v", r)
			}
		case bytes.Equal(r.GetId(), uuidBytes(failed)):
			if r.GetSucceeded() || r.GetErrorCategory() != "timeout" || r.GetChargeRialsDec() != "0" {
				t.Errorf("failed record = %v", r)
			}
		case r.GetCostStatus() == dentalv1.AiCostStatus_AI_COST_STATUS_EXACT:
			if r.GetExactCostDec() != "0.0002" || r.GetProviderCurrency() != "UNIT" {
				t.Errorf("exact record = %v", r)
			}
		}
		if r.GetCostStatus() != dentalv1.AiCostStatus_AI_COST_STATUS_HELD && r.Held != nil {
			t.Errorf("held figures of %v", r)
		}
	}

	// Every breakdown adds up to the list (AC-87).
	for dimension := range aiDimensions {
		res, err := admin.GetAiUsageBreakdown(ctx, &dentalv1.GetAiUsageBreakdownRequest{Filter: &dentalv1.AiUsageFilter{Month: month}, Dimension: dimension})
		if err != nil {
			t.Fatal(err)
		}
		charge, cost, calls := new(big.Rat), new(big.Rat), uint32(0)
		for _, g := range res.GetGroups() {
			charge.Add(charge, rat(g.GetTotals().GetChargeRialsDec()))
			cost.Add(cost, rat(g.GetTotals().GetProviderCostRialsDec()))
			calls += g.GetTotals().GetCalls()
		}
		if calls != 5 || charge.Cmp(rat("1632.25")) != 0 || cost.Cmp(rat("1510.5")) != 0 || res.GetTotals().GetChargeRialsDec() != "1632.25" {
			t.Errorf("%s: %d calls, cost %s, charge %s", dimension, calls, cost.FloatString(6), charge.FloatString(6))
		}
		if dimension == dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_OWNER &&
			(len(res.GetGroups()) != 2 || res.GetGroups()[0].GetLabel() != "Sara" || res.GetGroups()[1].GetLabel() != "Ali (new name)") {
			t.Errorf("owners = %v", res.GetGroups())
		}
	}

	export, err := admin.ExportAiUsage(ctx, &dentalv1.ExportAiUsageRequest{Filter: &dentalv1.AiUsageFilter{Month: month}})
	if err != nil || export.GetFileName() != "ai-usage-internal-1405-09.csv" {
		t.Fatalf("export = %v, %v", export, err)
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(export.GetCsv(), []byte(csvBOM)))).ReadAll()
	if err != nil || len(rows) != 6 || rows[5][slices.Index(aiUsageCSVHeader, "owner")] != "'=Ali" || rows[1][slices.Index(aiUsageCSVHeader, "charge_rials")] != "1200.25" {
		t.Errorf("export = %q, %v", rows, err)
	}
	if n := e.count(`ai_audit WHERE object_type = 'export' AND action = 'export' AND reason = '' AND new_value->>'rows' = '5' AND new_value->'filter'->>'month' = '1405-09'`); n != 1 {
		t.Errorf("%d audit records of the export", n)
	}
	_, err = admin.ListAiUsage(ctx, &dentalv1.ListAiUsageRequest{Filter: &dentalv1.AiUsageFilter{Month: month, To: timestamppb.New(at)}})
	wantReason(t, "month and range", err, "invalid_argument")
}

// A rate that was never set is a missing setting, not one that is out of date.
func TestAiDashboardWithoutRate(t *testing.T) {
	e := newTestEnv(t)
	res, err := e.admin(e.newAdmin("root")).GetAiDashboard(context.Background(), &dentalv1.GetAiDashboardRequest{Month: aiMonthOf(time.Now())})
	if err != nil {
		t.Fatal(err)
	}
	setup := false
	for _, a := range res.GetAlerts() {
		setup = setup || a.GetKind() == dentalv1.AiAlertKind_AI_ALERT_KIND_SETUP_INCOMPLETE
		if a.GetKind() == dentalv1.AiAlertKind_AI_ALERT_KIND_RATE_NOT_SET_THIS_MONTH {
			t.Error("an alert about this month's rate, but none was ever set")
		}
	}
	if !setup {
		t.Error("no alert about missing settings")
	}
}

func TestAiDashboard(t *testing.T) {
	e := newAssistantDB(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("Done"), nil })
	ctx := context.Background()
	admin := e.usageAdmin()
	now := time.Now()
	get := func() (*dentalv1.GetAiDashboardResponse, map[dentalv1.AiAlertKind]uint32) {
		t.Helper()
		res, err := admin.GetAiDashboard(ctx, &dentalv1.GetAiDashboardRequest{Month: aiMonthOf(now)})
		if err != nil {
			t.Fatal(err)
		}
		alerts := map[dentalv1.AiAlertKind]uint32{}
		for _, a := range res.GetAlerts() {
			alerts[a.GetKind()] = a.GetCount()
		}
		return res, alerts
	}

	res, alerts := get()
	if res.GetTotals().GetCalls() != 0 || res.GetTotals().GetMarginRialsDec() != "0" || len(res.GetCostStatuses()) != 5 || len(res.GetTopOwners()) != 0 || !res.GetAiEnabled() || len(alerts) != 0 {
		t.Errorf("without usage = %v", res)
	}

	if turn := e.start(startRequest(1, "Hello")); turn.GetStatus() != completed {
		t.Fatalf("turn = %v", turn)
	}
	for i := range byte(11) {
		e.seedAiCall(aiSeed{owner: 100 + 5*i, ownerName: "Owner", at: now, cost: "100", charge: big.NewRat(1000+int64(i), 1).FloatString(0)})
	}
	e.exec(`UPDATE ai_owner_settings SET monthly_budget_rials = 200`)
	if res, alerts = get(); res.GetTotals().GetCalls() != 12 || len(res.GetTopOwners()) != 10 || res.GetTopOwners()[0].GetChargeRialsDec() != "1010" || res.OldestPendingAt == nil {
		t.Errorf("with usage = %v", res)
	}
	// 180 of 200 rials; the warning comes at 80 %. The other owners have no account any more.
	if near := res.GetOwnersNearBudget(); len(near) != 1 || near[0].GetBudgetUsedPercent() != 90 || near[0].GetChargeSplit().GetPendingRialsDec() != "180" {
		t.Errorf("near their budget = %v", near)
	}
	if len(alerts) != 0 {
		t.Errorf("alerts = %v", alerts)
	}

	// Everything that can go wrong at once.
	e.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: now, cost: "1", charge: "1", costStatus: "failed"})
	e.seedAiCall(aiSeed{owner: 100, ownerName: "Owner", at: now, cost: "1", charge: "1", costStatus: "held", exactUSD: "0.002", heldText: "over_estimate"})
	e.exec(`UPDATE ai_owner_settings SET monthly_budget_rials = NULL`)
	e.exec(`UPDATE ai_settings SET daily_cost_cap_rials = 1`)
	if turn, err := e.assistant.StartTurn(ctx, startRequest(2, "Hello")); err == nil && turn.GetTurn().GetFailureReason() != reasonAiDailyCapReached {
		t.Fatalf("turn over the cap = %v", turn)
	}
	e.exec(`UPDATE ai_settings SET ai_enabled = false, ai_switched_by = 'system', ai_switched_by_id = NULL, unexplained_spend_trip_rials = NULL`)
	e.exec(`UPDATE ai_providers SET last_check_status = 'connection_error', last_check_at = now() WHERE key = 'avalai'`)
	e.deps.SystemTime = func() time.Time { return time.Now().Add(61 * time.Second) }
	e.deps.Now = func() time.Time { return now.AddDate(0, 0, 32) }
	res, alerts = get()
	for _, kind := range []dentalv1.AiAlertKind{dentalv1.AiAlertKind_AI_ALERT_KIND_PENDING_OVER_1H, dentalv1.AiAlertKind_AI_ALERT_KIND_RECONCILIATION_FAILED,
		dentalv1.AiAlertKind_AI_ALERT_KIND_COST_HELD, dentalv1.AiAlertKind_AI_ALERT_KIND_PROVIDER_ERROR, dentalv1.AiAlertKind_AI_ALERT_KIND_RATE_NOT_SET_THIS_MONTH,
		dentalv1.AiAlertKind_AI_ALERT_KIND_KILL_SWITCH_TRIPPED, dentalv1.AiAlertKind_AI_ALERT_KIND_SETUP_INCOMPLETE, dentalv1.AiAlertKind_AI_ALERT_KIND_CLOCK_DIFFERENCE} {
		if alerts[kind] != 1 {
			t.Errorf("%s: %d", kind, alerts[kind])
		}
	}
	if res.GetAiEnabled() || alerts[dentalv1.AiAlertKind_AI_ALERT_KIND_DAILY_CAP_REACHED] != 0 { // another day
		t.Errorf("a month later = %v", res.GetAlerts())
	}
	e.deps.Now = func() time.Time { return now }
	if _, alerts = get(); alerts[dentalv1.AiAlertKind_AI_ALERT_KIND_DAILY_CAP_REACHED] == 0 || alerts[dentalv1.AiAlertKind_AI_ALERT_KIND_PENDING_OVER_1H] != 0 {
		t.Errorf("on the day itself = %v", alerts)
	}
}
