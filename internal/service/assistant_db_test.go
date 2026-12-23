package service

import (
	"bytes"
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// assistantDB is the assistant on the test database, with the login of the server and a
// fake AI. One clinic may use it: 0.1 and 0.5 USD per million tokens, 1,000,000 rials per
// USD, 20 % markup.
type assistantDB struct {
	*testEnv
	ai        *fake.Chat
	assistant dentalv1connect.AssistantServiceClient
	clinicID  pgtype.UUID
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
		`INSERT INTO ai_owner_settings (owner_user_id, ai_enabled) SELECT owner_id, true FROM clinics`,
		`INSERT INTO ai_disclosures (version, language, body) VALUES (1, 'en', 'test')`,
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
	e.assistant = dentalv1connect.NewAssistantServiceClient(server.Client(), server.URL,
		connect.WithInterceptors(bearer(login.res.GetSessionToken())))
	return e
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
		{"budget of 1 rial", `UPDATE ai_owner_settings SET monthly_budget_rials = 1`, `UPDATE ai_owner_settings SET monthly_budget_rials = NULL`, reasonAiBudgetReached},
		{"no fixed model", `UPDATE ai_routing_policies SET mode = 'auto', fixed_model_id = NULL`,
			`UPDATE ai_routing_policies SET mode = 'fixed', fixed_model_id = (SELECT id FROM ai_models) WHERE task_type = 'assistant_tools'`, reasonAiNoModel},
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
		{"no daily cap", `UPDATE ai_settings SET daily_cost_cap_rials = NULL`, `UPDATE ai_settings SET daily_cost_cap_rials = 1000000`, reasonAiDisabled},
		{"kill switch", `UPDATE ai_settings SET ai_enabled = false`, `UPDATE ai_settings SET ai_enabled = true`, reasonAiDisabled},
		{"owner not allowed", `UPDATE ai_owner_settings SET ai_enabled = false`, `UPDATE ai_owner_settings SET ai_enabled = true`, reasonAiDisabled},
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
		category := map[int]provider.Category{502: provider.Unavailable, 504: provider.Timeout, 408: provider.Timeout, 400: provider.BadRequest}[statuses[n]]
		return provider.ChatReply{RequestID: "x"}, &provider.Error{Category: category, Status: statuses[n]}
	})
	counted := new(big.Rat)
	for i, status := range statuses {
		if turn := e.start(startRequest(byte(1+i), "Hello")); turn.GetFailureReason() != reasonAiUnavailable {
			t.Errorf("%d: %v", status, turn)
		}
		worst := new(big.Rat)
		if status != 400 {
			worst = rat(e.text(`SELECT reserved_cost_rials::text FROM ai_provider_calls ORDER BY created_at DESC LIMIT 1`))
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
		AND (cost_status, cost_rials = 0, http_status = 400) IN (('pending', false, false), ('estimated', true, true))`); n != 4 {
		t.Errorf("%d complete records of a failed call, want 4", n)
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
	if day, month := rat(e.text(countedDay)), rat(e.text(countedMonth)); asked != 3 || day.Cmp(rat("60")) != 0 || month.Sign() != 0 {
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

func TestClinicSwitchInDatabase(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	access := func() *dentalv1.GetAssistantAccessResponse {
		t.Helper()
		res, err := e.assistant.GetAssistantAccess(ctx, &dentalv1.GetAssistantAccessRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if a := access(); !a.GetAvailable() || !a.GetClinicEnabled() || a.GetReason() != "" {
		t.Fatalf("access: %v", a)
	}
	_, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: 1})
	wantReason(t, "switch on", err, reasonAiDisclosureOutdated)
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
	_, err = e.assistant.StartTurn(ctx, startRequest(1, "Hello"))
	wantReason(t, "start after the switch", err, reasonAiClinicNotEnabled)
}
