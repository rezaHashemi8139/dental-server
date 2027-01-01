package service

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/disclosure"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
	"dental-server/internal/secure"
)

// assistantDB is the assistant on the test database, with the login of the server and a
// fake AI. One clinic may use it: 0.1 and 0.5 USD per million tokens, 1,000,000 rials per
// USD, 20 % markup.
type assistantDB struct {
	*testEnv
	ai        *fake.Chat
	assistant dentalv1connect.AssistantServiceClient // the owner's
	clinicID  pgtype.UUID
	as        func(token string) dentalv1connect.AssistantServiceClient
}

func newAssistantDB(t *testing.T, answer func(n int, req provider.ChatRequest) (provider.ChatReply, error)) *assistantDB {
	t.Helper()
	e := &assistantDB{testEnv: newTestEnv(t)}
	// The database keeps AvalAI's request ids unique.
	e.ai = &fake.Chat{Provider: fake.Provider{ID: "avalai"}, Answer: func(n int, req provider.ChatRequest) (provider.ChatReply, error) {
		reply, err := answer(n, req)
		if reply.RequestID != "" {
			reply.RequestID = "req-" + req.RequestID
		}
		return reply, err
	}}
	e.deps.AIProviders = []provider.Provider{e.ai}
	inst := e.register(1, "owner")
	if e.count(`subscriptions WHERE canceled_at IS NULL AND ends_at > now()`) == 0 {
		e.subscribe("owner", 1, 1, 30)
	}
	login, err := e.login(inst, "owner", "Passw0rd-owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.deps.DB.QueryRow(context.Background(), `SELECT id FROM clinics`).Scan(&e.clinicID); err != nil {
		t.Fatal(err)
	}
	e.deps.AIDisclosure = testDisclosure(1)
	for _, sql := range []string{
		`UPDATE ai_settings SET ai_enabled = true, ai_switched_by = 'admin', ai_switched_at = now(), daily_cost_cap_rials = 1000000,
			default_monthly_budget_rials = 40000000, spend_alarm_margin_rials = 1, balance_floor_rials = 1, unexplained_spend_trip_rials = 1,
			turn_max_provider_calls = 4, call_max_output_tokens = 2048, user_turns_per_minute = 6, installation_open_turns = 2`,
		`UPDATE ai_providers SET enabled = true`,
		`INSERT INTO ai_models (provider_key, model_key, mode, supports_function_calling, enabled) VALUES ('avalai', 'm', 'chat', true, true)`,
		`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, output_per_1m) SELECT id, now() - interval '1 hour', 0.1, 0.5 FROM ai_models`,
		`UPDATE ai_routing_policies SET mode = 'fixed', fixed_model_id = (SELECT id FROM ai_models) WHERE task_type IN ('assistant_text', 'assistant_tools')`,
		`INSERT INTO ai_exchange_rates (valid_from, rials_per_usd, created_by, created_by_name) VALUES (now() - interval '1 hour', 1000000, uuidv7(), 'test')`,
		`INSERT INTO ai_pricing_versions (valid_from, mode, markup_percent, reason, created_by, created_by_name) VALUES (now(), 'markup', 20, 'test', uuidv7(), 'test')`,
		`INSERT INTO ai_owner_settings (owner_user_id) SELECT owner_id FROM clinics`,
		`INSERT INTO ai_balances (owner_user_id, credited_rials) SELECT owner_id, 40000000 FROM clinics`,
		`INSERT INTO ai_disclosures (version, language, body) VALUES (1, 'en', 'Text 1')`,
		`INSERT INTO ai_clinic_settings (clinic_id, ai_enabled, disclosure_version, disclosure_language, changed_by, changed_by_name)
			SELECT id, true, 1, 'en', owner_id, 'test' FROM clinics`,
	} {
		e.exec(sql)
	}

	service := NewAssistantService(e.deps, mustTurnKeys(t), nil)
	service.poll = 10 * time.Millisecond
	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewAssistantServiceHandler(service, connect.WithInterceptors(ValidateInterceptor(), SessionInterceptor(e.deps))))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	e.as = func(token string) dentalv1connect.AssistantServiceClient {
		return dentalv1connect.NewAssistantServiceClient(server.Client(), server.URL, connect.WithInterceptors(bearer(token)))
	}
	e.assistant = e.as(login.res.GetSessionToken())
	return e
}

func testDisclosure(version uint32) *disclosure.Disclosure {
	return &disclosure.Disclosure{Version: version, Texts: map[string]string{"fa": fmt.Sprintf("Persian %d", version), "en": fmt.Sprintf("Text %d", version)}}
}

// session logs a user in on the first installation of the clinic, without a password.
func (e *assistantDB) session(user string, clinicID pgtype.UUID, billingOnly bool) dentalv1connect.AssistantServiceClient {
	e.t.Helper()
	token := fmt.Sprint(user, clinicID, billingOnly)
	e.exec(`INSERT INTO sessions (token_hash, user_id, installation_id, expires_at, billing_only)
		SELECT $1, $2, id, now() + interval '1 day', $3 FROM installations WHERE clinic_id = $4 ORDER BY id LIMIT 1`,
		secure.HashToken(token), optionalUUID(e.userID(user)), billingOnly, clinicID)
	return e.as(token)
}

func (e *assistantDB) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.deps.DB.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
}

func (e *assistantDB) text(sql string) string {
	e.t.Helper()
	var value string
	if err := e.deps.DB.QueryRow(context.Background(), sql).Scan(&value); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
	return value
}

func (e *assistantDB) start(req *dentalv1.StartTurnRequest) *dentalv1.AssistantTurn {
	e.t.Helper()
	res, err := e.assistant.StartTurn(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.GetTurn()
}

func (e *assistantDB) submit(req *dentalv1.SubmitToolResultsRequest) *dentalv1.AssistantTurn {
	e.t.Helper()
	res, err := e.assistant.SubmitToolResults(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.GetTurn()
}

func (e *assistantDB) clean(now time.Time) {
	e.t.Helper()
	if err := cleanTurns(context.Background(), e.deps.DB, now); err != nil {
		e.t.Fatal(err)
	}
}

const (
	countedDay   = `SELECT coalesce(sum(cost_rials + reserved_cost_rials), 0)::text FROM ai_daily_spend`
	countedMonth = `SELECT coalesce(sum(charge_rials + reserved_charge_rials), 0)::text FROM ai_owner_month_spend`
	reservedCost = `SELECT coalesce(sum(reserved_cost_rials), 0)::text FROM ai_provider_calls`
)

func answerDone(int, provider.ChatRequest) (provider.ChatReply, error) { return says("Done"), nil }

func TestAssistantTurnInDatabase(t *testing.T) {
	e := newAssistantDB(t, searchThenAnswer)
	req := startRequest(1, "Find Ali Rezaei")
	first := e.start(req)
	if first.GetStatus() != toolsRequired || len(first.GetToolCalls()) != 1 {
		t.Fatalf("first reply: %v", first)
	}
	if n := e.count(`ai_turn_states WHERE position('Rezaei'::bytea IN sealed) > 0`); n != 0 {
		t.Error("the content is readable in the database")
	}
	answer := results(first, oneMatch)
	if second := e.submit(answer); second.GetStatus() != completed || second.GetAssistantMessage() != "I found p_x7q2mk9a4b." {
		t.Fatalf("second reply: %v", second)
	}
	// Repeats cost nothing.
	if again := e.submit(answer); again.GetAssistantMessage() == "" {
		t.Errorf("repeated results: %v", again)
	}
	if again := e.start(req); again.GetStatus() != completed {
		t.Errorf("repeated start: %v", again)
	}
	if n := len(e.ai.Requests()); n != 2 {
		t.Errorf("%d paid calls, want 2", n)
	}

	if n := e.count(`ai_provider_calls WHERE status = 'succeeded' AND cost_status = 'pending' AND est_cost_rials = 150 AND cost_rials = 150
		AND charge_rials = 180 AND rials_per_usd = 1000000 AND input_tokens = 1000 AND output_tokens = 100 AND max_output_tokens = 2048
		AND model_price_id IS NOT NULL AND admin_rate_id IS NOT NULL AND pricing_version_id IS NOT NULL AND completed_at IS NOT NULL`); n != 2 {
		t.Errorf("%d complete records of a call, want 2", n)
	}
	if n := e.count(`ai_cost_queue q JOIN ai_provider_calls c ON c.id = q.provider_call_id AND c.provider_request_id = q.provider_request_id`); n != 2 {
		t.Errorf("%d calls wait for their exact cost, want 2", n)
	}
	if n := e.count(`ai_turns WHERE status = 'completed' AND step = 2 AND provider_call_count = 2 AND tool_call_count = 1
		AND owner_name = 'Dr. owner' AND clinic_name = 'Clinic owner' AND installation_name = 'clinic-pc' AND user_is_owner`); n != 1 {
		t.Error("the record of the turn is wrong")
	}
	// What the calls cost counts, not what they could have cost; each is in the ledger once.
	if day, month := rat(e.text(countedDay)), rat(e.text(countedMonth)); day.Cmp(rat("300")) != 0 || month.Cmp(rat("360")) != 0 {
		t.Errorf("counted %s today and %s this month", day.FloatString(6), month.FloatString(6))
	}
	if n := e.count(`ai_ledger l JOIN ai_statements s USING (owner_user_id, period_start) WHERE l.entry_type = 'charge' AND l.charge_rials = 180
		AND l.provider_cost_rials = 150 AND s.status = 'draft' AND s.owner_full_name = 'Dr. owner'`); n != 2 {
		t.Errorf("%d charges on the month's statement, want 2", n)
	}

	e.clean(time.Now().Add(11 * time.Minute))
	if n := e.count(`ai_turn_states`); n != 0 {
		t.Error("the content outlives its time")
	}
	if n := e.count(`ai_turns WHERE request_hmac IS NOT NULL`); n != 0 {
		t.Error("the fingerprint of the request outlives the content")
	}
	_, err := e.assistant.StartTurn(context.Background(), req)
	wantReason(t, "start repeated later", err, reasonAiTurnExpired)
}

// What reserve refuses costs nothing: no record of a call, nothing counted, nothing sent.
func TestReserveInDatabase(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	e.exec(`UPDATE ai_settings SET user_turns_per_minute = 60`)
	turn := byte(0)
	next := func() *dentalv1.StartTurnRequest {
		turn++
		return startRequest(turn, "Hello")
	}
	for _, test := range []struct{ name, change, back, reason string }{
		{"daily cap of 1 rial", `UPDATE ai_settings SET daily_cost_cap_rials = 1`, `UPDATE ai_settings SET daily_cost_cap_rials = 1000000`, reasonAiDailyCapReached},
		{"balance of 1 rial", `UPDATE ai_balances SET credited_rials = 1`, `UPDATE ai_balances SET credited_rials = 40000000`, reasonAiBalanceEmpty},
		{"model disabled", `UPDATE ai_models SET enabled = false`, `UPDATE ai_models SET enabled = true`, reasonAiNoModel},
		{"provider disabled", `UPDATE ai_providers SET enabled = false`, `UPDATE ai_providers SET enabled = true`, reasonAiNoModel},
	} {
		e.exec(test.change)
		if got := e.start(next()); got.GetStatus() != failedTurn || got.GetFailureReason() != test.reason {
			t.Errorf("%s: %v", test.name, got)
		}
		e.exec(test.back)
	}
	for _, test := range []struct{ name, change, back, reason string }{
		{"no balance", `UPDATE ai_balances SET credited_rials = 0`, `UPDATE ai_balances SET credited_rials = 40000000`, reasonAiBalanceEmpty},
		{"kill switch", `UPDATE ai_settings SET ai_enabled = false`, `UPDATE ai_settings SET ai_enabled = true`, reasonAiDisabled},
		{"owner stopped", `UPDATE ai_owner_settings SET ai_enabled = false`, `UPDATE ai_owner_settings SET ai_enabled = true`, reasonAiDisabled},
		{"clinic off", `UPDATE ai_clinic_settings SET ai_enabled = false`, `UPDATE ai_clinic_settings SET ai_enabled = true`, reasonAiClinicNotEnabled},
	} {
		e.exec(test.change)
		_, err := e.assistant.StartTurn(context.Background(), next())
		wantReason(t, test.name, err, test.reason)
		e.exec(test.back)
	}
	if n := e.count(`ai_provider_calls`); n != 0 || len(e.ai.Requests()) != 0 {
		t.Errorf("%d records and %d requests after refusals only", n, len(e.ai.Requests()))
	}
	if day, month := e.text(countedDay), e.text(countedMonth); rat(day).Sign() != 0 || rat(month).Sign() != 0 {
		t.Errorf("counted after refusals only: %s today, %s this month", day, month)
	}
	if got := e.start(next()); got.GetStatus() != completed {
		t.Errorf("everything allowed again: %v", got)
	}
}

// The panel shows the model that answers: the report and the call follow the same rules
// (AC-14, AC-21, AC-22, AC-106), and the worst case, the caps and the record are of that model.
func TestRoutedModelInDatabase(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.usageAdmin()
	e.exec(`UPDATE ai_settings SET user_turns_per_minute = 60, daily_cost_cap_rials = 100000000`)
	// Besides "m". The free one is the cheapest, but nothing would limit it.
	e.exec(`INSERT INTO ai_models (provider_key, model_key, mode, supports_function_calling, enabled)
		SELECT 'avalai', key, 'chat', key <> 'no-tools', true FROM unnest(ARRAY['cheap', 'dear', 'free', 'no-tools']) key`)
	e.exec(`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, output_per_1m)
		SELECT m.id, now() - interval '1 hour', p.i, p.o FROM ai_models m
		JOIN (VALUES ('cheap', 0.05, 0.1), ('dear', 5, 30), ('free', 0, 0), ('no-tools', 0.01, 0.01)) p (key, i, o) ON p.key = m.model_key`)
	route := func(fixed, fallback string) {
		t.Helper()
		e.exec(`UPDATE ai_routing_policies SET mode = CASE WHEN $1 = '' THEN 'auto' ELSE 'fixed' END,
			fixed_model_id = (SELECT id FROM ai_models WHERE model_key = $1), fallback_model_id = (SELECT id FROM ai_models WHERE model_key = $2)
			WHERE task_type = 'assistant_tools'`, fixed, fallback)
	}
	turn := byte(0)
	next := func() *dentalv1.StartTurnRequest {
		turn++
		return startRequest(turn, "Hello")
	}
	for _, test := range []struct {
		name, fixed, fallback, change string
		model, routedBy               string // no model: ai_no_model
	}{
		{"fixed", "m", "dear", ``, "m", "fixed"},
		{"fixed switched off", "m", "dear", `UPDATE ai_models SET enabled = false WHERE model_key = 'm'`, "dear", "fallback_fixed_not_eligible"},
		{"fixed switched off, no fallback", "m", "", `UPDATE ai_models SET enabled = false WHERE model_key = 'm'`, "", ""},
		{"fixed and fallback switched off", "m", "dear", `UPDATE ai_models SET enabled = false WHERE model_key IN ('m', 'dear')`, "", ""},
		{"fixed not listed", "m", "dear", `UPDATE ai_models SET missing_since = now() WHERE model_key = 'm'`, "cheap", "automatic_fixed_not_listed"},
		{"automatic", "", "", ``, "cheap", "automatic"},
		{"automatic, the cheapest switched off", "", "", `UPDATE ai_models SET enabled = false WHERE model_key = 'cheap'`, "m", "automatic"},
		{"automatic, none eligible", "", "", `UPDATE ai_models SET enabled = false WHERE model_key IN ('m', 'cheap', 'dear')`, "", ""},
		{"company switched off", "m", "dear", `UPDATE ai_providers SET enabled = false`, "", ""},
	} {
		route(test.fixed, test.fallback)
		if test.change != "" {
			e.exec(test.change)
		}
		routing, err := admin.GetAiRouting(ctx, &dentalv1.GetAiRoutingRequest{})
		if err != nil {
			t.Fatal(err)
		}
		shown := ""
		if id := routing.GetRoutes()[1].GetEffectiveModelId(); len(id) > 0 {
			if err := e.deps.DB.QueryRow(ctx, `SELECT model_key FROM ai_models WHERE id = $1`, optionalUUID(id)).Scan(&shown); err != nil {
				t.Fatal(err)
			}
		}
		if shown != test.model {
			t.Errorf("%s: the panel shows %q, want %q", test.name, shown, test.model)
		}
		sent, got := len(e.ai.Requests()), e.start(next())
		requests := e.ai.Requests()[sent:]
		if test.model == "" {
			if got.GetFailureReason() != reasonAiNoModel || len(requests) != 0 {
				t.Errorf("%s: %v, %d requests", test.name, got, len(requests))
			}
		} else {
			if got.GetStatus() != completed || len(requests) != 1 || requests[0].Model != test.model {
				t.Errorf("%s: %v, requests %v", test.name, got, requests)
			}
			// 1 USD is 1,000,000 rials, so a price per million tokens is one in rials per token.
			if n := e.count(`ai_provider_calls c JOIN ai_turns t ON t.id = c.turn_id JOIN ai_models m ON m.id = c.model_id JOIN ai_model_prices p ON p.id = c.model_price_id AND p.model_id = m.id
				WHERE t.client_turn_id = $1 AND m.model_key = $2 AND c.routing ->> 'stage' = 'rules' AND c.routing ->> 'reason' = $3 AND c.routing ->> 'fallback_used' = $4
				AND abs(c.reserved_cost_rials - ((c.routing ->> 'max_input_tokens')::numeric * p.input_per_1m + c.max_output_tokens * p.output_per_1m)) < 0.001`,
				optionalUUID(got.GetTurnId()), test.model, test.routedBy, strconv.FormatBool(test.model == "dear")); n != 1 {
				t.Errorf("%s: the call's record does not show %s, %s and its worst case", test.name, test.model, test.routedBy)
			}
		}
		e.exec(`UPDATE ai_models SET enabled = true, missing_since = NULL`)
		e.exec(`UPDATE ai_providers SET enabled = true`)
	}

	// The cap counts with the model that is chosen: room for the cheap one, not for the dear one.
	route("", "")
	e.start(next())
	e.exec(`UPDATE ai_settings SET daily_cost_cap_rials = (SELECT ceil(sum(d.cost_rials + d.reserved_cost_rials)) FROM ai_daily_spend d) +
		(SELECT ceil(2 * reserved_cost_rials) FROM ai_provider_calls ORDER BY created_at DESC, id DESC LIMIT 1)`)
	route("dear", "")
	if got := e.start(next()); got.GetFailureReason() != reasonAiDailyCapReached {
		t.Errorf("the dear model below its worst case: %v", got)
	}
	route("", "")
	if got := e.start(next()); got.GetStatus() != completed {
		t.Errorf("the cheap model with room: %v", got)
	}
	sent := len(e.ai.Requests())
	e.exec(`UPDATE ai_settings SET ai_enabled = false`)
	_, err := e.assistant.StartTurn(ctx, next())
	wantReason(t, "kill switch on automatic", err, reasonAiDisabled)
	if len(e.ai.Requests()) != sent {
		t.Error("a paid call after the kill switch")
	}
}

// Two calls at the same moment cannot both take the last room below the cap.
func TestTwoReservationsInDatabase(t *testing.T) {
	// The call that goes out runs until the other turn has its answer: a finished call no
	// longer counts with its worst case.
	otherEnded := make(chan struct{})
	e := newAssistantDB(t, func(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
		if n == 1 {
			<-otherEnded
		}
		return says("Done"), nil
	})
	e.start(startRequest(1, "Hello"))
	one := rat(e.text(reservedCost))
	cap := new(big.Rat).Mul(one, big.NewRat(3, 2)) // room for one more, not for two
	e.exec(`UPDATE ai_settings SET daily_cost_cap_rials = floor($1::numeric)`, cap.FloatString(6))

	var both sync.WaitGroup
	var end sync.Once
	turns := make([]*dentalv1.AssistantTurn, 2)
	for i := range turns {
		both.Go(func() {
			res, err := e.assistant.StartTurn(context.Background(), startRequest(byte(2+i), "Hello"))
			if err != nil {
				t.Error(err)
			}
			turns[i] = res.GetTurn()
			end.Do(func() { close(otherEnded) })
		})
	}
	both.Wait()
	done, refused := 0, 0
	for _, turn := range turns {
		switch {
		case turn.GetStatus() == completed:
			done++
		case turn.GetFailureReason() == reasonAiDailyCapReached:
			refused++
		}
	}
	if done != 1 || refused != 1 || len(e.ai.Requests()) != 2 {
		t.Errorf("%d calls went out and %d were refused, want 1 and 1; %d requests in all", done, refused, len(e.ai.Requests()))
	}
	if day := rat(e.text(countedDay)); day.Cmp(cap) > 0 {
		t.Errorf("counted %s, above the cap %s", day.FloatString(6), cap.FloatString(6))
	}
}

// A model that ignores its limit is counted in full.
func TestOverrunInDatabase(t *testing.T) {
	e := newAssistantDB(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		reply := says("Done")
		reply.Usage = &provider.Usage{Input: 1000, Output: 100_000, Total: 101_000}
		return reply, nil
	})
	e.start(startRequest(1, "Hello"))
	if day, month := rat(e.text(countedDay)), rat(e.text(countedMonth)); day.Cmp(rat("50100")) != 0 || month.Cmp(rat("60120")) != 0 {
		t.Errorf("counted %s today and %s this month", day.FloatString(6), month.FloatString(6))
	}
}

// An answer 5xx or 408 can come after paid work: it counts against the daily cap and is
// corrected by the exact cost, and the owner pays nothing. A refused request costs nothing
// (SEC-F-049).
func TestFailedCallsInDatabase(t *testing.T) {
	statuses := []int{502, 504, 408, 400}
	e := newAssistantDB(t, func(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
		status := statuses[n/maxAttempts] // a failed call is made once more
		category := map[int]provider.Category{502: provider.Unavailable, 504: provider.Timeout, 408: provider.Timeout, 400: provider.BadRequest}[status]
		return provider.ChatReply{RequestID: "x"}, &provider.Error{Category: category, Status: status}
	})
	counted := new(big.Rat)
	for i, status := range statuses {
		if turn := e.start(startRequest(byte(1+i), "Hello")); turn.GetFailureReason() != reasonAiUnavailable {
			t.Errorf("%d: %v", status, turn)
		}
		worst := new(big.Rat)
		if status != 400 {
			worst = rat(e.text(`SELECT sum(reserved_cost_rials)::text FROM ai_provider_calls WHERE turn_id = (SELECT id FROM ai_turns ORDER BY created_at DESC, id DESC LIMIT 1)`))
			counted.Add(counted, worst)
		}
		if day := rat(e.text(countedDay)); worst.Sign() == 0 != (status == 400) || new(big.Rat).Sub(counted, day).Cmp(big.NewRat(1, 1000)) > 0 || day.Cmp(counted) > 0 {
			t.Errorf("%d: %s counted today, want %s", status, day.FloatString(6), counted.FloatString(6))
		}
	}
	if month := rat(e.text(countedMonth)); month.Sign() != 0 {
		t.Errorf("the owner is charged %s", month.FloatString(6))
	}
	if n := e.count(`ai_provider_calls WHERE status = 'failed' AND provider_request_id IS NOT NULL
		AND (cost_status, cost_rials = 0, http_status = 400) IN (('pending', false, false), ('estimated', true, true))`); n != 4*maxAttempts {
		t.Errorf("%d complete records of a failed call, want %d", n, 4*maxAttempts)
	}

	asked := 0
	e.ai.Costs = func(ids []string) (costs []provider.ExactCost, err error) {
		asked = len(ids)
		for _, id := range ids {
			costs = append(costs, provider.ExactCost{RequestID: id, Unit: "0.00002", PaidIRT: "0", PaidGrantIRT: "0", Currency: "UNIT", Source: "credit"})
		}
		return costs, nil
	}
	e.exec(`UPDATE ai_cost_queue SET next_attempt_at = now() - interval '1 minute'`)
	e.bill()
	if day, month := rat(e.text(countedDay)), rat(e.text(countedMonth)); asked != 3*maxAttempts || day.Cmp(rat("120")) != 0 || month.Sign() != 0 {
		t.Errorf("after %d exact costs: %s today and %s this month", asked, day.FloatString(6), month.FloatString(6))
	}
	e.wantBooks("failed calls")
}

func TestTurnLimitsInDatabase(t *testing.T) {
	e := newAssistantDB(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return calls(provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Ali Rezaei"}`}), nil
	})
	ctx := context.Background()
	refused := func(what string, req *dentalv1.StartTurnRequest, reason string) {
		t.Helper()
		_, err := e.assistant.StartTurn(ctx, req)
		wantReason(t, what, err, reason)
	}
	cancel := func(turn byte) *dentalv1.AssistantTurn {
		t.Helper()
		res, err := e.assistant.CancelTurn(ctx, &dentalv1.CancelTurnRequest{TurnId: bytes.Repeat([]byte{turn}, 16)})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetTurn()
	}
	e.start(startRequest(1, "Hello"))
	e.start(startRequest(2, "Hello"))
	refused("third open turn", startRequest(3, "Hello"), reasonAiRateLimited)

	for range 2 { // cancelling again changes nothing
		if got := cancel(1); got.GetStatus() != cancelledTurn {
			t.Errorf("cancel: %v", got)
		}
	}
	if n := e.count(`ai_turn_states`); n != 1 {
		t.Errorf("%d contents after a cancel, want 1", n)
	}
	if n := e.count(`ai_turns WHERE status = 'cancelled' AND request_hmac IS NOT NULL`); n != 0 {
		t.Error("the fingerprint of a cancelled request is kept")
	}
	refused("start repeated after a cancel", startRequest(1, "Hello"), reasonAiTurnExpired)

	for turn := byte(3); turn <= 6; turn++ {
		cancel(turn - 1)
		e.start(startRequest(turn, "Hello"))
	}
	cancel(6)
	refused("seventh turn in a minute", startRequest(7, "Hello"), reasonAiRateLimited)

	// The owner's conversation, continued too late and by someone else.
	late := &newTurn{session: Session{UserID: optionalUUID(e.userID("owner")), ClinicID: e.clinicID}, clientTurnID: randomUUID(),
		conversationID: optionalUUID(startRequest(8, "Hello").GetConversationId()), roleID: "staff", catalogVersion: 1, hasText: true,
		requestMAC: make([]byte, 32), seal: func([]byte) ([]byte, error) { return []byte("sealed"), nil }}
	if err := e.deps.DB.QueryRow(ctx, `SELECT id FROM installations`).Scan(&late.session.InstallationID); err != nil {
		t.Fatal(err)
	}
	store := &dbTurnStore{d: e.deps}
	_, _, err := store.start(ctx, late, time.Now().Add(61*time.Minute))
	wantReason(t, "conversation continued after an hour", err, reasonAiConversationExpired)
	late.session.UserID = optionalUUID(e.signUp("other").GetId())
	_, _, err = store.start(ctx, late, time.Now())
	wantReason(t, "another user's conversation", err, reasonAiConversationMismatch)
}

// The server stopped in the middle of a call: its worst case counts, and the desktop is told.
func TestLostTurnInDatabase(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	e := newAssistantDB(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		close(asked)
		<-release
		return says("Done"), nil
	})
	req := startRequest(1, "Hello")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = e.assistant.StartTurn(context.Background(), req)
	}()
	select {
	case <-asked:
	case <-ended:
		t.Fatal("no call was made")
	}
	defer func() { close(release); <-ended }()

	e.clean(time.Now())
	if n := e.count(`ai_provider_calls WHERE status = 'in_flight'`); n != 1 {
		t.Fatal("a running call was closed")
	}
	e.clean(time.Now().Add(lostAfter + time.Second))
	if n := e.count(`ai_provider_calls WHERE status = 'unknown_outcome' AND cost_status = 'estimated' AND cost_rials = reserved_cost_rials
		AND charge_rials = 0 AND rials_per_usd = 1000000 AND est_cost_usd > 0`); n != 1 {
		t.Error("the lost call is not recorded with its worst case")
	}
	if n := e.count(`ai_turn_states WHERE holds = 'failed' AND sealed IS NULL`); n != 1 {
		t.Error("the content of the lost turn is kept")
	}
	if got := e.start(req); got.GetStatus() != failedTurn || got.GetFailureReason() != reasonAiUnavailable || got.GetStep() != 1 {
		t.Errorf("start repeated after a lost turn: %v", got)
	}
}

func (e *assistantDB) access(client dentalv1connect.AssistantServiceClient, language string) *dentalv1.GetAssistantAccessResponse {
	e.t.Helper()
	res, err := client.GetAssistantAccess(context.Background(), &dentalv1.GetAssistantAccessRequest{Language: language})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func switchOn(client dentalv1connect.AssistantServiceClient, version uint32, language string) error {
	_, err := client.SetClinicAiEnabled(context.Background(), &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: version, DisclosureLanguage: language})
	return err
}

func TestClinicSwitchInDatabase(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	access := func() *dentalv1.GetAssistantAccessResponse {
		t.Helper()
		return e.access(e.assistant, "")
	}
	if a := access(); !a.GetAvailable() || !a.GetClinicEnabled() || a.GetReason() != "" {
		t.Fatalf("access: %v", a)
	}
	// Already on: nothing changes, also not in the audit.
	if err := switchOn(e.assistant, 1, "en"); err != nil || e.aiAudits("enable", "clinic") != 0 {
		t.Errorf("on again: %v, %d audit rows", err, e.aiAudits("enable", "clinic"))
	}
	for range 2 {
		if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(`ai_audit WHERE actor_type = 'owner' AND actor_name = 'Dr. owner' AND action = 'disable' AND object_type = 'clinic'`); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
	if a := access(); a.GetAvailable() || a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled {
		t.Errorf("access after the switch: %v", a)
	}
	_, err := e.assistant.StartTurn(ctx, startRequest(1, "Hello"))
	wantReason(t, "start after the switch", err, reasonAiClinicNotEnabled)

	// On again by reading the text and accepting it.
	a := access()
	if a.GetDisclosureVersion() != 1 || a.GetDisclosureText() != "Persian 1" || a.GetDisclosureLanguage() != "fa" || a.GetDisclosureAccepted() {
		t.Fatalf("the text to accept: %v", a)
	}
	res, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: 1})
	if err != nil || !res.GetEnabled() || res.GetVoiceEnabled() {
		t.Fatalf("switch on: %v, %v", res, err)
	}
	if n := e.count(`ai_clinic_settings s JOIN clinics c ON c.id = s.clinic_id JOIN ai_disclosures d ON d.version = s.disclosure_version AND d.language = s.disclosure_language
		WHERE s.ai_enabled AND NOT s.voice_enabled AND s.changed_by = c.owner_id AND s.changed_by_name = 'Dr. owner' AND d.version = 1 AND d.language = 'fa' AND d.body = 'Persian 1'`); n != 1 {
		t.Error("the acceptance and its exact text are not stored")
	}
	if n := e.count(`ai_audit WHERE actor_type = 'owner' AND actor_id = $1 AND actor_name = 'Dr. owner' AND action = 'enable' AND object_type = 'clinic' AND object_id = $2
		AND old_value ->> 'ai_enabled' = 'false' AND new_value ->> 'ai_enabled' = 'true' AND new_value ->> 'disclosure_version' = '1' AND new_value ->> 'disclosure_language' = 'fa'`,
		optionalUUID(e.userID("owner")), e.clinicID.String()); n != 1 {
		t.Errorf("%d audit rows for the acceptance, want 1", n)
	}
	if a := access(); !a.GetAvailable() || !a.GetClinicEnabled() || !a.GetDisclosureAccepted() {
		t.Errorf("access after the acceptance: %v", a)
	}
	// Off again, the yes to this text is still known; one to another text or of another person is none.
	if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{}); err != nil {
		t.Fatal(err)
	}
	if a := access(); a.GetClinicEnabled() || !a.GetDisclosureAccepted() {
		t.Errorf("access switched off after the acceptance: %v", a)
	}
	e.deps.AIDisclosure = testDisclosure(2)
	if a := access(); a.GetDisclosureAccepted() {
		t.Errorf("a yes to an earlier text counts: %v", a)
	}
	e.deps.AIDisclosure = testDisclosure(1)
	e.signUp("buyer")
	e.subscribe("buyer", 1, 1, 30)
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id, is_admin) VALUES ($1, $2, true)`, e.clinicID, optionalUUID(e.userID("buyer")))
	owner := optionalUUID(e.userID("owner"))
	e.exec(`UPDATE clinics SET owner_id = $1 WHERE id = $2`, optionalUUID(e.userID("buyer")), e.clinicID)
	if a := e.access(e.session("buyer", e.clinicID, false), "fa"); a.GetDisclosureAccepted() {
		t.Errorf("a yes of the earlier owner counts: %v", a)
	}
	e.exec(`UPDATE clinics SET owner_id = $1 WHERE id = $2`, owner, e.clinicID)
	if err := switchOn(e.assistant, 1, "fa"); err != nil {
		t.Fatal(err)
	}
	if turn := e.start(startRequest(2, "Hello")); turn.GetStatus() != completed {
		t.Errorf("a turn after the acceptance: %v", turn)
	}
}

// Every way around the lock of the first switch-on (SEC-046): nothing is stored, no call is paid.
func TestClinicSwitchRefusals(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	e.exec(`UPDATE ai_clinic_settings SET ai_enabled = false`)

	// The same owner's other clinic, and another owner's.
	var second, foreign pgtype.UUID
	e.exec(`UPDATE subscriptions SET max_clinics = 2`)
	if err := e.deps.DB.QueryRow(ctx, `
		WITH clinic AS (INSERT INTO clinics (name, license_number, phone, city, province_id, city_id, address, latitude, longitude, owner_id)
			SELECT 'Second', 'LIC-second', phone, city, province_id, city_id, address, latitude, longitude, owner_id FROM clinics WHERE id = $1 RETURNING id, owner_id),
		member AS (INSERT INTO clinic_members (clinic_id, user_id) SELECT id, owner_id FROM clinic)
		SELECT id FROM clinic`, e.clinicID).Scan(&second); err != nil {
		t.Fatal(err)
	}
	e.register(2, "stranger")
	e.subscribe("stranger", 1, 1, 30)
	e.exec(`INSERT INTO ai_owner_settings (owner_user_id, ai_enabled) VALUES ($1, true)`, optionalUUID(e.userID("stranger")))
	if err := e.deps.DB.QueryRow(ctx, `SELECT c.id FROM clinics c JOIN users u ON u.id = c.owner_id WHERE u.username = 'stranger'`).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO installations (clinic_id, machine_id_hash, secret_hash, access_expires_at)
		VALUES ($1, sha256('second-machine'), sha256('second'), now() + interval '7 days')`, second)
	e.signUp("nurse")
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id, is_admin) VALUES ($1, $2, true)`, e.clinicID, optionalUUID(e.userID("nurse")))
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id, is_admin) VALUES ($1, $2, true)`, e.clinicID, optionalUUID(e.userID("stranger")))

	staff, billing := e.session("nurse", e.clinicID, false), e.session("owner", e.clinicID, true)
	otherClinic, otherOwner := e.session("owner", second, false), e.session("stranger", foreign, false)
	// Owns a clinic, but is staff in the first one.
	visitor := e.session("stranger", e.clinicID, false)

	for _, test := range []struct {
		name     string
		client   dentalv1connect.AssistantServiceClient
		version  uint32
		language string
		reason   string
	}{
		{"staff", staff, 1, "", reasonNotClinicOwner},
		{"an owner of another clinic", visitor, 1, "", reasonNotClinicOwner},
		{"billing-only session", billing, 1, "", reasonSubscriptionRequired},
		{"a later version", e.assistant, 2, "", reasonAiDisclosureOutdated},
		{"the text of a test", e.assistant, 1<<32 - 1, "en", reasonAiDisclosureOutdated},
		{"a language without a text", e.assistant, 1, "de", reasonAiDisclosureOutdated},
		{"no version", e.assistant, 0, "", reasonInvalidArgument},
	} {
		wantReason(t, test.name, switchOn(test.client, test.version, test.language), test.reason)
	}
	yes := true
	_, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: 1, VoiceEnabled: &yes})
	wantReason(t, "voice", err, reasonAiVoiceNotEnabled)
	// No text is approved; the text changed.
	text := e.deps.AIDisclosure
	e.deps.AIDisclosure = nil
	wantReason(t, "no approved text", switchOn(e.assistant, 1, ""), reasonAiDisclosureOutdated)
	e.deps.AIDisclosure = testDisclosure(2)
	wantReason(t, "old version", switchOn(e.assistant, 1, ""), reasonAiDisclosureOutdated)
	// Version 1 with other words than those once accepted: refused, not overwritten.
	e.deps.AIDisclosure = &disclosure.Disclosure{Version: 1, Texts: map[string]string{"fa": "Persian 1", "en": "Other words"}}
	if err := switchOn(e.assistant, 1, "en"); connect.CodeOf(err) != connect.CodeInternal || e.text(`SELECT body FROM ai_disclosures WHERE version = 1 AND language = 'en'`) != "Text 1" {
		t.Errorf("changed words of version 1: %v", err)
	}
	e.deps.AIDisclosure = text
	if on, audits := e.count(`ai_clinic_settings WHERE ai_enabled OR voice_enabled`), e.aiAudits("enable", "clinic"); on != 0 || audits != 0 {
		t.Errorf("refused switches left %d clinics on and %d audit rows", on, audits)
	}

	// Only owners get the text, each for his own clinic.
	for name, client := range map[string]dentalv1connect.AssistantServiceClient{"staff": staff, "visitor": visitor} {
		if a := e.access(client, ""); a.GetAvailable() || a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled ||
			a.GetDisclosureVersion() != 0 || a.GetDisclosureText() != "" || a.GetDisclosureLanguage() != "" {
			t.Errorf("access of %s: %v", name, a)
		}
	}
	if a := e.access(e.assistant, "de"); a.GetDisclosureText() != "Persian 1" || a.GetDisclosureLanguage() != "fa" {
		t.Errorf("a language without a text: %v", a)
	}

	for name, client := range map[string]dentalv1connect.AssistantServiceClient{"other clinic": otherClinic, "other owner": otherOwner} {
		if a := e.access(client, "en"); a.GetAvailable() || a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled || a.GetDisclosureText() != "Text 1" {
			t.Errorf("access of %s: %v", name, a)
		}
	}

	// One clinic is on. That is no yes for the owner's other clinic.
	if err := switchOn(e.assistant, 1, "en"); err != nil {
		t.Fatal(err)
	}
	for name, client := range map[string]dentalv1connect.AssistantServiceClient{"other clinic": otherClinic, "other owner": otherOwner} {
		_, err := client.StartTurn(ctx, startRequest(1, "Hello"))
		wantReason(t, "start in "+name, err, reasonAiClinicNotEnabled)
	}
	// Every owner can say yes, without anyone allowing the clinic first; then only the balance counts.
	if err := switchOn(otherOwner, 1, "en"); err != nil {
		t.Fatal(err)
	}
	_, err = otherOwner.StartTurn(ctx, startRequest(1, "Hello"))
	wantReason(t, "another owner without a balance", err, reasonAiBalanceEmpty)
	if err := switchOn(otherClinic, 1, "en"); err != nil {
		t.Fatal(err)
	}
	if a := e.access(otherClinic, "en"); !a.GetAvailable() || a.GetSharedBalanceRials() != 40_000_000 {
		t.Errorf("the owner's other clinic: %v", a)
	}
	// Staff use what the owner accepted.
	if a := e.access(staff, ""); !a.GetAvailable() || a.GetDisclosureText() != "" {
		t.Errorf("staff of the first clinic: %v", a)
	}
	if len(e.ai.Requests()) != 0 {
		t.Errorf("%d paid calls", len(e.ai.Requests()))
	}
}

// What an accepted text is worth later: with a newer text, after a test, with a new owner.
func TestAcceptedDisclosureLater(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	refused := func(what string) {
		t.Helper()
		_, err := e.assistant.StartTurn(ctx, startRequest(1, "Hello"))
		wantReason(t, what, err, reasonAiClinicNotEnabled)
	}

	e.signUp("nurse")
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id) VALUES ($1, $2)`, e.clinicID, optionalUUID(e.userID("nurse")))
	staff := e.session("nurse", e.clinicID, false)

	// Switched off, nothing runs. The owner can read the text again and say yes again.
	if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{}); err != nil || e.aiAudits("disable", "clinic") != 1 {
		t.Errorf("off: %v", err)
	}
	refused("switched off")
	if a := e.access(e.assistant, "en"); a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled || a.GetDisclosureText() != "Text 1" {
		t.Errorf("access switched off: %v", a)
	}
	if err := switchOn(e.assistant, 1, "en"); err != nil {
		t.Fatal(err)
	}

	// A newer text: off until it is accepted, and the owner hears that first.
	e.deps.AIDisclosure = testDisclosure(2)
	refused("newer text")
	e.exec(`UPDATE ai_settings SET ai_enabled = false`)
	if a := e.access(e.assistant, "en"); a.GetAvailable() || a.GetClinicEnabled() || a.GetReason() != reasonAiDisclosureOutdated || a.GetDisclosureText() != "Text 2" {
		t.Errorf("access with a newer text: %v", a)
	}
	e.exec(`UPDATE ai_settings SET ai_enabled = true`)
	if a := e.access(staff, ""); a.GetReason() != reasonAiClinicNotEnabled {
		t.Errorf("staff with a newer text: %v", a)
	}
	// The administrator does not see the old yes as on either, nor a voice that hangs on it.
	admin := e.usageAdmin()
	e.exec(`UPDATE ai_clinic_settings SET voice_enabled = true, voice_disclosure_version = 1, voice_disclosure_language = 'en',
		voice_changed_by = changed_by, voice_changed_by_name = 'before', voice_changed_at = now()`)
	shown := func(what string, on bool, version uint32) {
		t.Helper()
		res, err := admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: e.userID("owner")})
		if err != nil {
			t.Fatal(err)
		}
		if c := res.GetOwner().GetClinics()[0]; c.GetEnabled() != on || c.GetVoiceEnabled() || c.GetDisclosureVersion() != version {
			t.Errorf("the administrator's page, %s: %v", what, c)
		}
	}
	shown("newer text", false, 1)
	if err := switchOn(e.assistant, 2, "en"); err != nil || !e.access(e.assistant, "").GetAvailable() {
		t.Errorf("the newer text accepted: %v", err)
	}
	shown("the newer text accepted", true, 2)
	// A yes to this text is none to voice: an earlier one ends.
	if n := e.count(`ai_clinic_settings WHERE ai_enabled AND NOT voice_enabled AND voice_changed_by = changed_by AND voice_changed_by_name = 'Dr. owner' AND voice_changed_at = changed_at`); n != 1 {
		t.Error("voice stayed on after a new yes")
	}
	if n := e.count(`ai_audit WHERE action = 'enable' AND old_value ->> 'voice_enabled' = 'true' AND new_value ->> 'voice_enabled' = 'false' AND old_value ->> 'disclosure_version' = '1' AND new_value ->> 'disclosure_version' = '2'`); n != 1 {
		t.Errorf("%d audit rows from version 1 to 2, want 1", n)
	}

	// The yes of a former owner does not count.
	e.exec(`UPDATE ai_clinic_settings SET changed_by = $1`, optionalUUID(e.userID("nurse")))
	refused("another owner's yes")
	if a := e.access(e.assistant, ""); a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled {
		t.Errorf("access with another owner's yes: %v", a)
	}

	// No approved text at all: no yes counts.
	if err := switchOn(e.assistant, 2, "en"); err != nil {
		t.Fatal(err)
	}
	e.deps.AIDisclosure = nil
	refused("no approved text")
	e.deps.AIDisclosure = testDisclosure(2)

	// The local trial's text counts in the trial's own build only, and never as an earlier text.
	if testDisclosureVersion != 0 {
		return
	}
	e.exec(`INSERT INTO ai_disclosures (version, language, body) VALUES (4294967295, 'en', 'LOCAL TEST')`)
	e.exec(`UPDATE ai_clinic_settings SET disclosure_version = 4294967295, disclosure_language = 'en'`)
	refused("the trial's yes")
	if a := e.access(e.assistant, ""); a.GetClinicEnabled() || a.GetReason() != reasonAiClinicNotEnabled {
		t.Errorf("access with the trial's yes: %v", a)
	}
}
