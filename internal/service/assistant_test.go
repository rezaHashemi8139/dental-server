package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/catalog"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
	"dental-server/internal/languages"
	"dental-server/internal/secure"
)

// memoryTurns is a turnStore without a database, for the tests of the turn itself. The
// database's own store is tested with the database (assistant_db_test.go).
type memoryTurns struct {
	mu       sync.Mutex
	standing *aiStanding
	models   []*aiModel
	route    aiRoute
	voice    []*aiModel // for transcription
	vision   []*aiModel // for photos
	decision *aiModel   // the topic filter's; nil: the filter is off
	unlisted bool       // the fixed model left the provider's catalogue
	turns    []*storedTurn
	calls    []*aiCall
	results  []callResult
	month    *big.Rat
	day      *big.Rat
}

func (m *memoryTurns) find(id pgtype.UUID) *storedTurn {
	for _, t := range m.turns {
		if t.id == id {
			return t
		}
	}
	return nil
}

func (m *memoryTurns) load(_ context.Context, session Session, clientTurnID pgtype.UUID, now time.Time) (*storedTurn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.turns {
		if t.installationID == session.InstallationID && t.userID == session.UserID && t.clientTurnID == clientTurnID {
			found := *t
			if !now.Before(found.expiresAt) {
				found.holds, found.sealed, found.requestMAC = "", nil, nil
			}
			return &found, nil
		}
	}
	return nil, nil
}

func (m *memoryTurns) start(ctx context.Context, next *newTurn, now time.Time) (*storedTurn, bool, error) {
	if t, _ := m.load(ctx, next.session, next.clientTurnID, now); t != nil {
		return t, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if reason := m.standing.refusal(); reason != "" {
		return nil, false, refuse(reason)
	}
	if reason := m.standing.photoRefusal(next.images); reason != "" {
		return nil, false, refuse(reason)
	}
	if reason := m.standing.voiceRefusal(); next.hasAudio && reason != "" {
		return nil, false, refuse(reason)
	}
	t := &storedTurn{id: randomUUID(), clientTurnID: next.clientTurnID, subscriptionID: m.standing.subscriptionID,
		installationID: next.session.InstallationID, userID: next.session.UserID, catalogVersion: next.catalogVersion,
		status: turnOpen, requestMAC: next.requestMAC, holds: statesWorking, expiresAt: now.Add(m.standing.stateIdle), hardExpiresAt: now.Add(m.standing.stateMax)}
	var err error
	t.sealed, err = next.seal(uuidBytes(t.id))
	kept := *t
	m.turns = append(m.turns, &kept)
	return t, true, err
}

func (m *memoryTurns) answer(_ context.Context, turn *storedTurn, sealed []byte, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.find(turn.id)
	if t.status != turnAwaitingTools || t.step != turn.step {
		return false, nil
	}
	t.status, t.sealed = turnOpen, sealed
	turn.status, turn.sealed = turnOpen, sealed
	return true, nil
}

func (m *memoryTurns) reserve(_ context.Context, turn *storedTurn, req *aiRequest, _ pgtype.UUID, _ time.Time) (*aiCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	left := new(big.Rat).Sub(new(big.Rat).SetInt64(memoryBalance), m.month)
	m.standing.sharedBalance, m.standing.dayUsed = left.FloatString(6), m.day.FloatString(6)
	models, route := m.models, m.route
	if req.audio != nil {
		models, route = m.voice, aiRoute{}
	}
	if req.task() == taskVision {
		models, route = m.vision, aiRoute{}
	}
	call, reason := planCall(m.standing, turn, models, route, !m.unlisted, req)
	if reason != "" {
		return nil, refuse(reason)
	}
	month, day := new(big.Rat).Add(m.month, call.reservedCharge), new(big.Rat).Add(m.day, call.reservedCost)
	if call.reservedCharge.Cmp(left) > 0 {
		return nil, refuse(reasonAiBalanceEmpty)
	}
	if day.Cmp(new(big.Rat).SetInt64(*m.standing.limits.DailyCostCapRials)) > 0 {
		return nil, refuse(reasonAiDailyCapReached)
	}
	t := m.find(turn.id)
	if t.status != turnOpen {
		return nil, refuse(reasonAiTurnLimit)
	}
	m.month, m.day = month, day
	t.providerCalls++
	turn.providerCalls++
	turn.maxToolCalls = m.standing.limits.TurnMaxToolCalls
	m.calls = append(m.calls, call)
	return call, nil
}

func (m *memoryTurns) settle(_ context.Context, _ *aiCall, result callResult, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.results = append(m.results, result)
	return nil
}

func (m *memoryTurns) finish(_ context.Context, turn *storedTurn, end *turnEnd, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find(turn.id).status != turnOpen {
		return false, nil
	}
	end.apply(turn, m.standing.stateIdle, now)
	*m.find(turn.id) = *turn
	return true, nil
}

func (m *memoryTurns) cancel(_ context.Context, turn *storedTurn, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.find(turn.id)
	if t.status != turnOpen && t.status != turnAwaitingTools {
		return false, nil
	}
	t.status, t.holds, t.sealed, t.requestMAC = turnCancelled, "", nil, nil
	return true, nil
}

// assistantEnv is the assistant behind real Connect calls, with a fake AI and no database.
type assistantEnv struct {
	t       *testing.T
	store   *memoryTurns
	ai      *fake.Chat
	session Session
	clock   time.Time
	client  dentalv1connect.AssistantServiceClient
	service *AssistantService
}

const assistantModel = "gpt-test"

// memoryBalance is what the owner of memoryTurns has at the start.
const memoryBalance = 1_000_000

func newAssistantEnv(t *testing.T, answer func(n int, req provider.ChatRequest) (provider.ChatReply, error)) *assistantEnv {
	t.Helper()
	cap, amount := int64(1_000_000), int64(1000)
	yes := true
	model := aiTestModel(1, assistantModel, func(m *aiModel) {
		m.FunctionCalling = &yes
		m.Price = provider.Price{InputPer1M: "0.15", OutputPer1M: "0.6"}
	})
	e := &assistantEnv{t: t, clock: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
		session: Session{UserID: aiTestID(20), InstallationID: aiTestID(21), ClinicID: aiTestID(22), IsOwner: true},
		store: &memoryTurns{models: []*aiModel{model}, route: aiRoute{fixed: model.id}, month: new(big.Rat), day: new(big.Rat), standing: &aiStanding{
			aiEnabled: true, ownerEnabled: true, clinicOptIn: true, ownerID: aiTestID(20), clinicBalance: "0", sharedBalance: "1000000", dayUsed: "0",
			limits: aiLimitsRow{DailyCostCapRials: &cap, UserTurnsPerMinute: 6, InstallationOpenTurns: 2,
				TurnMaxProviderCalls: 4, TurnMaxToolCalls: 8, TurnMaxAudio: 1, TurnMaxImages: 3, TurnMaxSeconds: 110, CallMaxOutputTokens: 2048,
				SpendAlarmMarginRials: &amount, BalanceFloorRials: &amount, UnexplainedSpendTripRials: &amount},
			stateIdle: 30 * time.Minute, stateMax: time.Hour, conversationIdle: time.Hour, conversationMax: 12 * time.Hour,
			subscriptionID: aiTestID(30),
			rateID:         aiTestID(31), rate: "1000000", pricingID: aiTestID(32), pricing: aiPricing{mode: "markup", markup: "20"},
		}},
		ai: &fake.Chat{Provider: fake.Provider{ID: "avalai"}, Answer: answer},
	}
	keys, err := secure.NewTurnKeys(secure.RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	deps := &Deps{AIProviders: []provider.Provider{e.ai}, Now: func() time.Time { return e.clock }}
	service := NewAssistantService(deps, keys, nil)
	service.store, service.poll, e.service = e.store, time.Millisecond, service

	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewAssistantServiceHandler(service, connect.WithInterceptors(ValidateInterceptor(),
		connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				return next(context.WithValue(ctx, sessionKey{}, e.session), req)
			}
		}))))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	e.client = dentalv1connect.NewAssistantServiceClient(server.Client(), server.URL)
	return e
}

// startRequest is a turn with every tool of the catalogue.
func startRequest(turn byte, text string) *dentalv1.StartTurnRequest {
	return &dentalv1.StartTurnRequest{
		TurnId: bytes.Repeat([]byte{turn}, 16), ConversationId: bytes.Repeat([]byte{99}, 16), Text: text, ToolCatalogVersion: 1,
		AllowedTools: []string{"search_patients", "choose_patient", "list_doctors", "check_time", "create_appointment"},
		Role:         &dentalv1.AssistantRoleSnapshot{RoleId: "staff", RoleName: "ROLE-NAME"},
		ClientContext: &dentalv1.AssistantClientContext{LocalDateTime: "2026-12-23T13:30", UtcOffsetMinutes: 210, TimeZone: "Asia/Tehran",
			IsoWeekday: 3, Calendar: dentalv1.AssistantCalendar_ASSISTANT_CALENDAR_PERSIAN, CalendarDate: "1405-10-02", Language: "fa"},
	}
}

func (e *assistantEnv) start(req *dentalv1.StartTurnRequest) *dentalv1.AssistantTurn {
	e.t.Helper()
	res, err := e.client.StartTurn(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.GetTurn()
}

// results answers the calls of a turn: every one succeeded with result.
func results(turn *dentalv1.AssistantTurn, result string) *dentalv1.SubmitToolResultsRequest {
	req := &dentalv1.SubmitToolResultsRequest{TurnId: turn.GetTurnId(), Step: turn.GetStep()}
	for _, call := range turn.GetToolCalls() {
		req.Results = append(req.Results, &dentalv1.AssistantToolResult{CallId: call.GetCallId(),
			Status: dentalv1.AssistantToolResultStatus_ASSISTANT_TOOL_RESULT_STATUS_SUCCEEDED, ResultJson: result})
	}
	return req
}

func (e *assistantEnv) submit(req *dentalv1.SubmitToolResultsRequest) *dentalv1.AssistantTurn {
	e.t.Helper()
	res, err := e.client.SubmitToolResults(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.GetTurn()
}

func calls(list ...provider.ToolCall) provider.ChatReply {
	return provider.ChatReply{RequestID: "req", ToolCalls: list, Usage: &provider.Usage{Input: 1000, Output: 100, Total: 1100}}
}

func says(text string) provider.ChatReply {
	return provider.ChatReply{RequestID: "req", Text: text, Usage: &provider.Usage{Input: 1000, Output: 100, Total: 1100}}
}

// searchThenAnswer is the usual turn: one tool call, then the answer.
func searchThenAnswer(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
	if n%2 == 0 {
		return calls(provider.ToolCall{ID: "model-made-id", Name: "search_patients", Arguments: `{"name":"Ali Rezaei"}`}), nil
	}
	return says("I found p_x7q2mk9a4b."), nil
}

const oneMatch = `{"matches":1,"candidates":[{"handle":"p_x7q2mk9a4b","match":"exact"}],"tooMany":false}`

const (
	toolsRequired = dentalv1.AssistantTurnStatus_ASSISTANT_TURN_STATUS_TOOL_CALLS_REQUIRED
	completed     = dentalv1.AssistantTurnStatus_ASSISTANT_TURN_STATUS_COMPLETED
	failedTurn    = dentalv1.AssistantTurnStatus_ASSISTANT_TURN_STATUS_FAILED
	cancelledTurn = dentalv1.AssistantTurnStatus_ASSISTANT_TURN_STATUS_CANCELLED
)

func TestTurnWithOneToolCall(t *testing.T) {
	e := newAssistantEnv(t, searchThenAnswer)
	req := startRequest(1, "Find Ali Rezaei")
	req.Context = []*dentalv1.AssistantContextMessage{
		{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_USER, Text: "Hello"},
		{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_ASSISTANT, Text: "Hello, how can I help?"}}

	first := e.start(req)
	if first.GetStatus() != toolsRequired || first.GetStep() != 1 || len(first.GetToolCalls()) != 1 || !bytes.Equal(first.GetTurnId(), req.GetTurnId()) {
		t.Fatalf("first reply: %v", first)
	}
	call := first.GetToolCalls()[0]
	if call.GetCallId() != "s1c1" || call.GetName() != "search_patients" || call.GetArgumentsJson() != `{"name":"Ali Rezaei"}` {
		t.Errorf("call: %v", call)
	}
	if got := first.GetExpiresAt().AsTime(); !got.Equal(e.clock.Add(30 * time.Minute)) {
		t.Errorf("expires at %v", got)
	}

	second := e.submit(results(first, oneMatch))
	if second.GetStatus() != completed || second.GetStep() != 2 || second.GetAssistantMessage() != "I found p_x7q2mk9a4b." || len(second.GetToolCalls()) != 0 {
		t.Fatalf("second reply: %v", second)
	}
	if got := second.GetExpiresAt().AsTime(); !got.Equal(e.clock.Add(10 * time.Minute)) {
		t.Errorf("a finished turn expires at %v", got)
	}

	// What the model got.
	sent := e.ai.Requests()
	if len(sent) != 2 {
		t.Fatalf("%d requests to the AI", len(sent))
	}
	system := sent[0].Messages[0]
	for _, part := range []string{"2026-12-23 13:30, Wednesday (UTC+03:30, Asia/Tehran)", "Solar Hijri; today is 1405-10-02", "language: fa"} {
		if system.Role != "system" || !strings.Contains(system.Content, part) {
			t.Errorf("the system prompt lacks %q", part)
		}
	}
	all, _ := json.Marshal(sent)
	if bytes.Contains(all, []byte("ROLE-NAME")) || bytes.Contains(all, []byte("model-made-id")) || bytes.Contains(all, []byte("staff\"")) {
		t.Error("the role or the model's own call id was sent")
	}
	if sent[0].Model != assistantModel || sent[0].MaxTokens != 2048 || sent[0].ParallelTools || sent[0].NoToolCalls || len(sent[0].Tools) != 5 {
		t.Errorf("first request: %+v", sent[0])
	}
	if id := sent[0].RequestID; len(id) != 36 || id[14] != '4' || id == sent[1].RequestID {
		t.Errorf("request ids %q and %q", id, sent[1].RequestID)
	}
	want := []provider.Message{{Role: "user", Content: "Hello"}, {Role: "assistant", Content: "Hello, how can I help?"}, {Role: "user", Content: "Find Ali Rezaei"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "s1c1", Name: "search_patients", Arguments: `{"name":"Ali Rezaei"}`}}},
		{Role: "tool", ToolCallID: "s1c1", Content: `{"status":"succeeded","result":{"candidates":[{"handle":"p_x7q2mk9a4b","match":"exact"}],"matches":1,"tooMany":false}}`}}
	if !reflect.DeepEqual(sent[1].Messages[1:], want) {
		t.Errorf("second request: %+v", sent[1].Messages[1:])
	}

	// What was recorded: 1,000 tokens in and 100 out at 0.15 and 0.6 USD, 1,000,000 rials per USD, 20% markup.
	if len(e.store.results) != 2 {
		t.Fatalf("%d usage records", len(e.store.results))
	}
	r := e.store.results[0]
	if r.status != "succeeded" || r.requestID != "req" || r.costUSD.FloatString(12) != "0.000210000000" || r.costRials.FloatString(6) != "210.000000" || r.chargeRials.FloatString(6) != "252.000000" {
		t.Errorf("usage record: %+v", r)
	}
	// The counters keep the worst case, which is more.
	if reserved := new(big.Rat).Add(e.store.calls[0].reservedCost, e.store.calls[1].reservedCost); e.store.day.Cmp(reserved) != 0 || reserved.Cmp(rat("2000")) < 0 {
		t.Errorf("counted against the day: %s", e.store.day.FloatString(6))
	}

	// Only the reply is kept, and only sealed.
	kept := e.store.turns[0]
	if kept.holds != statesFinal || bytes.Contains(kept.sealed, []byte("Rezaei")) || len(kept.sealed) > 200 {
		t.Errorf("kept after the end: %s, %d bytes", kept.holds, len(kept.sealed))
	}
}

// A repeat gets the stored reply and costs nothing.
func TestRepeats(t *testing.T) {
	e := newAssistantEnv(t, searchThenAnswer)
	req := startRequest(1, "Find Ali Rezaei")
	first := e.start(req)
	if again := e.start(req); !reflect.DeepEqual(again.GetToolCalls()[0].GetArgumentsJson(), first.GetToolCalls()[0].GetArgumentsJson()) || again.GetStep() != 1 {
		t.Errorf("repeated start: %v", again)
	}
	answer := results(first, oneMatch)
	e.submit(answer)
	if again := e.submit(answer); again.GetStep() != 2 || again.GetAssistantMessage() == "" {
		t.Errorf("repeated results: %v", again)
	}
	if again := e.start(req); again.GetStatus() != completed {
		t.Errorf("start repeated after the end: %v", again)
	}
	if n := len(e.ai.Requests()); n != 2 {
		t.Errorf("%d paid calls, want 2", n)
	}

	for _, change := range []func(*dentalv1.StartTurnRequest){
		func(r *dentalv1.StartTurnRequest) { r.Text = "Find someone else" },
		func(r *dentalv1.StartTurnRequest) { r.AllowedTools = r.AllowedTools[1:] },
		func(r *dentalv1.StartTurnRequest) {
			r.AllowedTools, r.UnavailableTools = r.AllowedTools[1:], r.AllowedTools[:1]
		},
		func(r *dentalv1.StartTurnRequest) { r.ConversationId = bytes.Repeat([]byte{98}, 16) },
		func(r *dentalv1.StartTurnRequest) { r.ClientContext.LocalDateTime = "2026-12-23T13:31" },
	} {
		other := startRequest(1, "Find Ali Rezaei")
		change(other)
		_, err := e.client.StartTurn(context.Background(), other)
		wantReason(t, "the same id for another request", err, reasonAiTurnIDConflict)
	}
	// The order of the tools is no difference.
	slices.Reverse(req.AllowedTools)
	e.start(req)

	// Someone else, or the same person on another computer.
	owner := e.session
	for _, other := range []Session{{UserID: aiTestID(50), InstallationID: owner.InstallationID}, {UserID: owner.UserID, InstallationID: aiTestID(51)}} {
		e.session = other
		_, err := e.client.SubmitToolResults(context.Background(), answer)
		wantReason(t, "results from another session", err, reasonAiTurnNotFound)
		_, err = e.client.CancelTurn(context.Background(), &dentalv1.CancelTurnRequest{TurnId: req.GetTurnId()})
		wantReason(t, "cancel from another session", err, reasonAiTurnNotFound)
	}
	e.session = owner

	e.clock = e.clock.Add(10 * time.Minute)
	_, err := e.client.StartTurn(context.Background(), req)
	wantReason(t, "start repeated after 10 minutes", err, reasonAiTurnExpired)
	_, err = e.client.SubmitToolResults(context.Background(), answer)
	wantReason(t, "results repeated after 10 minutes", err, reasonAiTurnExpired)
}

// The desktop gave up waiting and asks again while the first request is still at work.
func TestRepeatWhileRunning(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		close(asked)
		<-release
		return says("Done"), nil
	})
	req := startRequest(1, "Hello")
	ctx, hangUp := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		_, _ = e.client.StartTurn(ctx, req)
		close(gone)
	}()
	<-asked
	hangUp()
	<-gone
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	if turn := e.start(req); turn.GetAssistantMessage() != "Done" || len(e.ai.Requests()) != 1 {
		t.Errorf("reply %v after %d paid calls", turn, len(e.ai.Requests()))
	}
}

func TestRefusedStarts(t *testing.T) {
	e := newAssistantEnv(t, searchThenAnswer)
	long := strings.Repeat("ا", 4000)
	message := &dentalv1.AssistantContextMessage{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_USER, Text: long}
	for _, test := range []struct {
		name, reason string
		code         connect.Code
		change       func(*dentalv1.StartTurnRequest)
	}{
		{"no text", reasonInvalidArgument, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.Text = "" }},
		{"text too long", reasonInvalidArgument, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.Text = long + "ا" }},
		{"unknown language", reasonInvalidArgument, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.ClientContext.Language = "xx" }},
		{"impossible date", reasonInvalidArgument, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.ClientContext.LocalDateTime = "2026-13-40T99:99" }},
		{"a photo, and no text covers photos", reasonAiTooManyAttachments, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) {
			r.Attachments = photoRequest(1, "", jpegOf(t, 10, 10, "")).Attachments
		}},
		{"context too large", reasonAiContextTooLarge, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) {
			r.Context = []*dentalv1.AssistantContextMessage{message, message, {Role: message.Role, Text: "x"}}
		}},
		{"unknown tool", reasonAiUnknownTool, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.AllowedTools = []string{"delete_patient"} }},
		{"unknown catalogue", reasonAiToolCatalogOutdated, connect.CodeFailedPrecondition, func(r *dentalv1.StartTurnRequest) { r.ToolCatalogVersion = 99 }},
		{"unknown unavailable tool", reasonAiUnknownTool, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.UnavailableTools = []string{"record_payment"} }},
		{"offered and unavailable", reasonAiUnknownTool, connect.CodeInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.UnavailableTools = r.AllowedTools[:1] }},
	} {
		req := startRequest(1, "Hello")
		test.change(req)
		_, err := e.client.StartTurn(context.Background(), req)
		wantReason(t, test.name, err, test.reason)
		if connect.CodeOf(err) != test.code {
			t.Errorf("%s: code %v", test.name, connect.CodeOf(err))
		}
	}
	if len(e.ai.Requests()) != 0 || len(e.store.turns) != 0 {
		t.Error("a refused start left something behind")
	}
}

func TestStandingRefusals(t *testing.T) {
	for _, test := range []struct {
		reason string
		change func(*aiStanding)
	}{
		{reasonAiDisabled, func(s *aiStanding) { s.aiEnabled = false }},
		{reasonAiDisabled, func(s *aiStanding) { s.ownerEnabled = false }},
		{reasonAiDisabled, func(s *aiStanding) { s.limits.BalanceFloorRials = nil }},
		{reasonAiDisabled, func(s *aiStanding) { s.rateID.Valid = false }},
		{reasonAiDisabled, func(s *aiStanding) { s.pricingID.Valid = false }},
		{reasonAiClinicNotEnabled, func(s *aiStanding) { s.clinicOptIn = false }},
		{reasonAiNoSubscription, func(s *aiStanding) { s.subscriptionID.Valid = false }},
		{reasonAiBalanceEmpty, func(s *aiStanding) { s.sharedBalance = "0" }},
		{reasonAiBalanceEmpty, func(s *aiStanding) { s.clinicBalance, s.sharedBalance = "-1", "0" }},
		{"", func(s *aiStanding) { s.clinicBalance, s.sharedBalance = "0.000001", "0" }},
		{"", func(s *aiStanding) { s.clinicBalance, s.sharedBalance = "5", "-7" }},
		{"", func(s *aiStanding) { s.limits.DailyCostCapRials, s.dayUsed = nil, "1000000.000000" }}, // no cap
		{reasonAiDailyCapReached, func(s *aiStanding) { s.dayUsed = "1000000.000000" }},
		{"", func(s *aiStanding) { s.dayUsed = "999999.999999" }},
	} {
		e := newAssistantEnv(t, searchThenAnswer)
		test.change(e.store.standing)
		if got := e.store.standing.refusal(); got != test.reason {
			t.Errorf("refusal = %q, want %q", got, test.reason)
		}
	}
	e := newAssistantEnv(t, searchThenAnswer)
	e.store.standing.sharedBalance = "0"
	_, err := e.client.StartTurn(context.Background(), startRequest(1, "Hello"))
	wantReason(t, "start", err, reasonAiBalanceEmpty)
}

// Everything is checked again before each paid call, and nothing is sent when a check fails.
func TestStopsBetweenCalls(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		change       func(*memoryTurns)
	}{
		{"kill switch", reasonAiDisabled, func(m *memoryTurns) { m.standing.aiEnabled = false }},
		{"clinic", reasonAiClinicNotEnabled, func(m *memoryTurns) { m.standing.clinicOptIn = false }},
		{"subscription over", reasonAiNoSubscription, func(m *memoryTurns) { m.standing.subscriptionID = pgtype.UUID{} }},
		{"no room for the worst case", reasonAiDailyCapReached, func(m *memoryTurns) { m.day = rat("999999") }},
		{"the balance does not cover the worst case", reasonAiBalanceEmpty, func(m *memoryTurns) { m.month = rat("999999") }},
		{"model disabled", reasonAiNoModel, func(m *memoryTurns) { m.models = nil }},
		{"no model on automatic", reasonAiNoModel, func(m *memoryTurns) { m.models, m.route = nil, aiRoute{} }},
		{"calls used up", reasonAiTurnLimit, func(m *memoryTurns) { m.standing.limits.TurnMaxProviderCalls = 1 }},
		{"unknown pricing", reasonAiDisabled, func(m *memoryTurns) { m.standing.pricing.mode = "" }},
		{"free model", reasonAiDisabled, func(m *memoryTurns) { m.models[0].Price = provider.Price{InputPer1M: "0", OutputPer1M: "0"} }},
	} {
		e := newAssistantEnv(t, searchThenAnswer)
		first := e.start(startRequest(1, "Find Ali Rezaei"))
		test.change(e.store)
		turn := e.submit(results(first, oneMatch))
		if turn.GetStatus() != failedTurn || turn.GetFailureReason() != test.reason || turn.GetStep() != 2 {
			t.Errorf("%s: %v", test.name, turn)
		}
		if n := len(e.ai.Requests()); n != 1 {
			t.Errorf("%s: %d paid calls", test.name, n)
		}
		// A repeat gets the same failure, and no content is left.
		if again := e.submit(results(first, oneMatch)); again.GetFailureReason() != test.reason {
			t.Errorf("%s repeated: %v", test.name, again)
		}
		if e.store.turns[0].sealed != nil || e.store.turns[0].holds != statesFailed {
			t.Errorf("%s: content kept after a failure", test.name)
		}
	}
}

// The model is kept to the app, and its answer to anything else is a fixed sentence in the
// language of the app (D-137). The rule about the role comes after it.
func TestModelIsKeptToTheApp(t *testing.T) {
	for language, sentence := range map[string]string{
		"fa": "من در مورد این موضوعات اطلاعی ندارم.",
		"en": "I have no information about these topics.",
		"de": "Zu diesen Themen habe ich keine Informationen.",
	} {
		prompt := offered(catalog.All[1], nil).systemPrompt(&turnClient{Language: language, ISOWeekday: 1})
		topic := strings.Index(prompt, topicRule+sentence+"\n")
		if topic < 0 || strings.Index(prompt, refusalRule) < topic {
			t.Errorf("%s: %s", language, prompt)
		}
	}
	all, err := languages.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range all {
		if offTopicTexts[l.Code] == "" {
			t.Errorf("%s: no fixed sentence", l.Code)
		}
	}
}

// The model is told what the role does not allow, so that it can say so instead of failing or
// blaming a fault. The tools themselves are still not offered.
func TestModelIsToldWhatTheRoleDoesNotAllow(t *testing.T) {
	const denied = "The user's role does not allow these actions through this assistant: "
	every := []string{}
	for _, tool := range catalog.All[1].Tools {
		every = append(every, tool.Name)
	}
	for name, test := range map[string]struct {
		allowed []string
		want    string
	}{
		"some":       {[]string{"search_patients", "choose_patient", "get_patient_details", "create_appointment"}, "list_doctors, list_patient_appointments, list_day_appointments, check_time, update_appointment, cancel_appointment"},
		"nothing":    {nil, strings.Join(every, ", ")},
		"everything": {every, ""},
	} {
		e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("Hi"), nil })
		req := startRequest(1, "Hello")
		req.AllowedTools = test.allowed
		e.start(req)
		sent := e.ai.Requests()[0]
		if len(sent.Tools) != len(test.allowed) {
			t.Errorf("%s: %d tools offered", name, len(sent.Tools))
		}
		system := sent.Messages[0].Content
		if test.want == "" {
			if strings.Contains(system, denied) {
				t.Errorf("%s: %s", name, system)
			}
		} else if !strings.Contains(system, denied+test.want+".\n"+refusalRule) {
			t.Errorf("%s: %s", name, system)
		}
	}
}

// Whatever the model answers, the desktop only gets calls that passed every check. An invalid answer
// is asked for once more.
func TestInvalidModelOutput(t *testing.T) {
	search := provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Ali"}`}
	create := provider.ToolCall{Name: "create_appointment", Arguments: `{"patient":"p_x7q2mk9a4b","date":{"relativeDays":1},"time":"16:30"}`}
	for name, reply := range map[string]provider.ChatReply{
		"nothing":          says(""),
		"unknown tool":     calls(provider.ToolCall{Name: "delete_patient", Arguments: "{}"}),
		"tool not offered": calls(provider.ToolCall{Name: "cancel_appointment", Arguments: `{"appointment":"a_x7q2mk9a4b"}`}),
		"bad arguments":    calls(provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Ali","x":1}`}),
		"cut off":          calls(provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Al`}),
		"two changes":      calls(create, create),
		"six calls":        calls(search, search, search, search, search, search),
		"one bad call":     calls(search, provider.ToolCall{Name: "search_patients", Arguments: `{}x`}),
	} {
		e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return reply, nil })
		turn := e.start(startRequest(1, "Hello"))
		if turn.GetStatus() != failedTurn || turn.GetFailureReason() != reasonAiInvalidModelOutput || len(turn.GetToolCalls()) != 0 {
			t.Errorf("%s: %v", name, turn)
		}
		if len(e.ai.Requests()) != maxAttempts || len(e.store.results) != maxAttempts || e.store.results[0].chargeRials.Sign() <= 0 {
			t.Errorf("%s: %d calls, records %+v", name, len(e.ai.Requests()), e.store.results)
		}
	}
}

func TestProviderFailures(t *testing.T) {
	worst := func(e *assistantEnv) *big.Rat { return e.store.calls[0].reservedCost }
	for _, test := range []struct {
		name, reason, status, category string
		reply                          provider.ChatReply
		err                            error
		paid                           bool // the worst case counts as its cost
	}{
		{"timeout", reasonAiUnavailable, "unknown_outcome", "", provider.ChatReply{}, &provider.Error{Category: provider.Timeout}, true},
		{"no connection", reasonAiUnavailable, "failed", "unavailable", provider.ChatReply{}, &provider.Error{Category: provider.Unavailable, Stage: "connect"}, false},
		{"rate limit", reasonAiUnavailable, "failed", "rate_limited", provider.ChatReply{}, &provider.Error{Category: provider.RateLimited, Status: 429}, false},
		{"refused request", reasonAiUnavailable, "failed", "bad_request", provider.ChatReply{RequestID: "r"}, &provider.Error{Category: provider.BadRequest, Status: 400}, false},
		{"bad gateway", reasonAiUnavailable, "failed", "unavailable", provider.ChatReply{RequestID: "r"}, &provider.Error{Category: provider.Unavailable, Status: 502}, true},
		{"gateway timeout", reasonAiUnavailable, "failed", "timeout", provider.ChatReply{RequestID: "r"}, &provider.Error{Category: provider.Timeout, Status: 504}, true},
		{"request timeout", reasonAiUnavailable, "failed", "timeout", provider.ChatReply{}, &provider.Error{Category: provider.Timeout, Status: 408}, true},
		{"unreadable", reasonAiUnavailable, "failed", "invalid_response", provider.ChatReply{RequestID: "r"}, &provider.Error{Category: provider.InvalidResponse, Status: 200}, true},
		{"switched off", reasonAiDisabled, "failed", "unknown", provider.ChatReply{}, provider.ErrDisabled, false},
		{"refused", reasonAiContentRejected, "succeeded", "", provider.ChatReply{Refused: true, Usage: &provider.Usage{}}, nil, false},
	} {
		e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return test.reply, test.err })
		turn := e.start(startRequest(1, "Hello"))
		if turn.GetStatus() != failedTurn || turn.GetFailureReason() != test.reason {
			t.Errorf("%s: %v", test.name, turn)
		}
		attempts := 1
		if test.reason == reasonAiUnavailable {
			attempts = maxAttempts
		}
		r := e.store.results[0]
		if len(e.ai.Requests()) != attempts || r.status != test.status || r.errorCategory != test.category || r.requestID != test.reply.RequestID || r.chargeRials.Sign() != 0 {
			t.Errorf("%s: %d calls, record %+v", test.name, len(e.ai.Requests()), r)
		}
		want := new(big.Rat)
		if test.paid {
			want = worst(e)
		}
		if roundUp(r.costRials).Cmp(want) != 0 {
			t.Errorf("%s: cost %s, want %s", test.name, r.costRials.FloatString(6), want.FloatString(6))
		}
		// What a call reserved stays counted here: only the database replaces it (billCall).
		if e.store.day.Cmp(new(big.Rat).Mul(worst(e), big.NewRat(int64(attempts), 1))) != 0 {
			t.Errorf("%s: counted %s", test.name, e.store.day.FloatString(6))
		}
	}
}

// A model that does not answer, or writes something unusable, is replaced by another one within the same step.
func TestAnotherModelTakesOver(t *testing.T) {
	yes := true
	other := func(n byte, key, price string) *aiModel {
		return aiTestModel(n, key, func(m *aiModel) {
			m.FunctionCalling, m.Price = &yes, provider.Price{InputPer1M: price, OutputPer1M: price}
		})
	}
	cheap, dear := other(2, "gpt-cheap", "0.1"), other(3, "gpt-dear", "5")
	for name, test := range map[string]struct {
		others   []*aiModel
		fallback *aiModel
		want     string
	}{
		"the cheapest other one":                  {[]*aiModel{cheap, dear}, nil, "gpt-cheap"},
		"the one an administrator chose":          {[]*aiModel{cheap, dear}, dear, "gpt-dear"},
		"the same one again if there is no other": {nil, nil, assistantModel},
	} {
		for failure, first := range map[string]func() (provider.ChatReply, error){
			"timeout": func() (provider.ChatReply, error) {
				return provider.ChatReply{}, &provider.Error{Category: provider.Timeout}
			},
			"nothing": func() (provider.ChatReply, error) { return says(""), nil },
		} {
			e := newAssistantEnv(t, func(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
				if n == 0 {
					return first()
				}
				return says("Hello."), nil
			})
			e.store.models = append(slices.Clone(test.others), e.store.models...)
			if test.fallback != nil {
				e.store.route.fallback = test.fallback.id
			}
			turn := e.start(startRequest(1, "Hello"))
			sent := e.ai.Requests()
			if turn.GetStatus() != completed || turn.GetStep() != 1 || len(sent) != 2 || sent[0].Model != assistantModel || sent[1].Model != test.want {
				t.Errorf("%s after %s: %v, %d requests", name, failure, turn, len(sent))
			}
			if made := e.store.calls; made[0].timeLimit != firstAnswerLimit || made[1].timeLimit <= firstAnswerLimit {
				t.Errorf("%s after %s: limits %v and %v", name, failure, made[0].timeLimit, made[1].timeLimit)
			}
		}
	}
}

func TestToolResults(t *testing.T) {
	const (
		denied    = dentalv1.AssistantToolResultStatus_ASSISTANT_TOOL_RESULT_STATUS_DENIED
		confirm   = dentalv1.AssistantToolResultStatus_ASSISTANT_TOOL_RESULT_STATUS_CONFIRMATION_REQUIRED
		cancelled = dentalv1.AssistantToolResultStatus_ASSISTANT_TOOL_RESULT_STATUS_CANCELLED
		failed    = dentalv1.AssistantToolResultStatus_ASSISTANT_TOOL_RESULT_STATUS_FAILED
	)
	for name, test := range map[string]struct {
		status       dentalv1.AssistantToolResultStatus
		code, answer string
		wordsOnly    bool
	}{
		"denied":       {denied, "ai.appointments.autoCreate.x", `{"status":"denied","reason":"It failed."}`, false},
		"known code":   {failed, "slot_taken", `{"status":"failed","reason":"The time is already taken."}`, false},
		"unknown code": {failed, "Ali.Rezaei", `{"status":"failed","reason":"It failed."}`, false},
		"declined":     {cancelled, "", `{"status":"cancelled"}`, false},
		"must ask":     {confirm, "", `{"status":"confirmation_required"}`, true},
	} {
		e := newAssistantEnv(t, searchThenAnswer)
		req := results(e.start(startRequest(1, "Find Ali Rezaei")), "")
		req.Results[0].Status, req.Results[0].ErrorCode = test.status, test.code
		e.submit(req)
		sent := e.ai.Requests()[1]
		if got := sent.Messages[len(sent.Messages)-1].Content; got != test.answer || sent.NoToolCalls != test.wordsOnly {
			t.Errorf("%s: %s, words only %v", name, got, sent.NoToolCalls)
		}
	}

	// Refused results leave no trace: the right ones are still accepted afterwards.
	e := newAssistantEnv(t, searchThenAnswer)
	first := e.start(startRequest(1, "Find Ali Rezaei"))
	other := results(first, oneMatch)
	other.Results[0].CallId = "s1c2"
	twice := results(first, oneMatch)
	twice.Results = append(twice.Results, twice.Results[0])
	wrongStep := results(first, oneMatch)
	wrongStep.Step = 2
	for name, test := range map[string]struct {
		req    *dentalv1.SubmitToolResultsRequest
		reason string
	}{
		"a patient's field": {results(first, `{"matches":0,"candidates":[],"tooMany":false,"national_code":"0012345678"}`), reasonAiInvalidToolResult},
		"no result":         {results(first, ""), reasonAiInvalidToolResult},
		"another call":      {other, reasonAiToolResultsMismatch},
		"two results":       {twice, reasonAiToolResultsMismatch},
		"another step":      {wrongStep, reasonAiStepMismatch},
	} {
		_, err := e.client.SubmitToolResults(context.Background(), test.req)
		wantReason(t, name, err, test.reason)
	}
	if turn := e.submit(results(first, oneMatch)); turn.GetStatus() != completed || len(e.ai.Requests()) != 2 {
		t.Errorf("after refused results: %v", turn)
	}
}

// The last call that is allowed must give an answer in words, and the tool calls are counted.
func TestTurnLimits(t *testing.T) {
	search := provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Ali"}`}
	e := newAssistantEnv(t, func(_ int, req provider.ChatRequest) (provider.ChatReply, error) {
		if req.NoToolCalls {
			return says("Enough."), nil
		}
		return calls(search), nil
	})
	turn := e.start(startRequest(1, "Hello"))
	for turn.GetStatus() == toolsRequired {
		turn = e.submit(results(turn, oneMatch))
	}
	if turn.GetStatus() != completed || turn.GetStep() != 4 || len(e.ai.Requests()) != 4 {
		t.Errorf("%v after %d calls", turn, len(e.ai.Requests()))
	}

	e = newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return calls(search, search), nil })
	e.store.standing.limits.TurnMaxToolCalls = 3
	turn = e.submit(results(e.start(startRequest(1, "Hello")), oneMatch))
	if turn.GetFailureReason() != reasonAiTurnLimit {
		t.Errorf("after 4 of 3 tool calls: %v", turn)
	}
}

func TestCancel(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	e := newAssistantEnv(t, func(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
		if n == 0 {
			return calls(provider.ToolCall{Name: "search_patients", Arguments: `{"name":"Ali"}`}), nil
		}
		close(asked)
		<-release
		return says("Too late"), nil
	})
	req := startRequest(1, "Hello")
	cancel := &dentalv1.CancelTurnRequest{TurnId: req.GetTurnId()}
	_, err := e.client.CancelTurn(context.Background(), cancel)
	wantReason(t, "unknown turn", err, reasonAiTurnNotFound)

	first := e.start(req)
	done := make(chan *dentalv1.AssistantTurn)
	go func() {
		res, _ := e.client.SubmitToolResults(context.Background(), results(first, oneMatch))
		done <- res.GetTurn()
	}()
	<-asked
	for range 2 { // the second changes nothing
		res, err := e.client.CancelTurn(context.Background(), cancel)
		if err != nil || res.GetTurn().GetStatus() != cancelledTurn {
			t.Errorf("cancelled: %v, %v", res, err)
		}
	}
	close(release)
	if turn := <-done; turn.GetStatus() != cancelledTurn || turn.GetAssistantMessage() != "" {
		t.Errorf("reply that came after the cancel: %v", turn)
	}
	if kept := e.store.turns[0]; kept.sealed != nil || kept.requestMAC != nil {
		t.Error("content kept after a cancel")
	}
	_, err = e.client.StartTurn(context.Background(), req)
	wantReason(t, "start after a cancel", err, reasonAiTurnExpired)
}

// What people type and what the AI answers is in no log line, in the good case and in the bad ones.
func TestContentIsNotLogged(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)

	const marker = "MARKER-7319"
	for _, reply := range []provider.ChatReply{says(marker), calls(provider.ToolCall{Name: marker, Arguments: marker}), {}} {
		e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
			if reply.RequestID == "" {
				return reply, &provider.Error{Category: provider.Timeout}
			}
			return reply, nil
		})
		e.start(startRequest(1, marker))
	}
	e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return calls(provider.ToolCall{Name: "search_patients", Arguments: `{"name":"` + "MARKER" + `"}`}), nil
	})
	first := e.start(startRequest(1, marker))
	_, err := e.client.SubmitToolResults(context.Background(), results(first, `{"name":"`+marker+`"}`))
	if err == nil || strings.Contains(err.Error(), "MARKER") {
		t.Errorf("error %v", err)
	}
	if log.Len() == 0 || strings.Contains(log.String(), "MARKER") {
		t.Errorf("log: %s", log.String())
	}
}

// A problem of the store ends the turn and is never shown.
func TestStoreProblem(t *testing.T) {
	e := newAssistantEnv(t, searchThenAnswer)
	service := NewAssistantService(&Deps{AIProviders: []provider.Provider{e.ai}, Now: time.Now}, mustTurnKeys(t), nil)
	service.store = brokenReserve{e.store}
	res, err := service.StartTurn(context.WithValue(context.Background(), sessionKey{}, e.session), startRequest(1, "Hello"))
	if err != nil || res.GetTurn().GetFailureReason() != reasonAiUnavailable || len(e.ai.Requests()) != 0 {
		t.Errorf("%v, %v after %d paid calls", res, err, len(e.ai.Requests()))
	}
}

type brokenReserve struct{ *memoryTurns }

func (brokenReserve) reserve(context.Context, *storedTurn, *aiRequest, pgtype.UUID, time.Time) (*aiCall, error) {
	return nil, errors.New("database is down")
}

func mustTurnKeys(t *testing.T) *secure.TurnKeys {
	t.Helper()
	keys, err := secure.NewTurnKeys(secure.RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}
