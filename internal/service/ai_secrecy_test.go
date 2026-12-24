package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

// The clinic copy has exactly the fields of the owner's view, so nothing else can be on it (AC-97).
func TestClinicCopyHasOwnersFields(t *testing.T) {
	var compare func(owner, copied protoreflect.MessageDescriptor)
	compare = func(owner, copied protoreflect.MessageDescriptor) {
		if owner.Fields().Len() != copied.Fields().Len() {
			t.Errorf("%s has %d fields, %s has %d", owner.Name(), owner.Fields().Len(), copied.Name(), copied.Fields().Len())
			return
		}
		for i := range owner.Fields().Len() {
			a, b := owner.Fields().Get(i), copied.Fields().Get(i)
			if a.Name() != b.Name() || a.Number() != b.Number() || a.Kind() != b.Kind() || a.Cardinality() != b.Cardinality() {
				t.Errorf("%s and %s differ", a.FullName(), b.FullName())
				continue
			}
			if inner := a.Message(); inner != nil && inner.FullName() != b.Message().FullName() {
				compare(inner, b.Message())
			}
		}
	}
	compare((&dentalv1.AiOwnerStatement{}).ProtoReflect().Descriptor(), (&dentalv1.AiStatementClinicCopy{}).ProtoReflect().Descriptor())
}

// A new procedure of BillingService is open to billing-only sessions at once. This list makes
// its author think of what it may show.
func TestBillingProceduresAreKnown(t *testing.T) {
	known := []string{"ListPlans", "GetBillingStatus", "QuotePayment", "CreatePayment", "CreateAiTopUp", "ListMyPayments", "CancelPayment",
		"GetMyAiUsage", "ListMyAiStatements", "GetMyAiStatement"}
	methods := methodsOf(t, dentalv1.File_dental_v1_billing_proto, "BillingService")
	for i := range methods.Len() {
		if name := string(methods.Get(i).Name()); !slices.Contains(known, name) {
			t.Errorf("BillingService.%s is new: may an owner without a subscription call it, and does it show final amounts only?", name)
		}
	}
}

// aiMarkers are invented figures that only administrators may see (AC-129, part 2): 37.1357 %
// markup, 123,457 rials per USD of ours and 123,461 of AvalAI, prices of 7.654321 and 9.876543
// USD, a call of 0.00876 USD, 1,081.51836 rials, and custom rates of 234,567 and 765,433 rials.
var aiMarkers = []string{"37.1357", "371357", "1.371357", "123457", "12345.7", "123461", "12346.1", "7.654321", "7654321", "9.876543", "9876543",
	"0.00876", "1081", "1082", "1081.51836", "108.151836", "0.0086419753", "234567", "0.234567", "765433", "0.765433", "markermodel"}

var (
	numberText = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)
	toLatin    = strings.NewReplacer("۰", "0", "۱", "1", "۲", "2", "۳", "3", "۴", "4", "۵", "5", "۶", "6", "۷", "7", "۸", "8", "۹", "9",
		"٠", "0", "١", "1", "٢", "2", "٣", "3", "٤", "4", "٥", "5", "٦", "6", "٧", "7", "٨", "8", "٩", "9", "٫", ".")
	separated = regexp.MustCompile(`([0-9])[,٬، _'\x{00a0}\x{202f}]([0-9]{3})`)
	keepsZero = regexp.MustCompile(`\.?0+$`)
)

// markersIn returns the markers in a text, in Latin or Persian digits, with or without
// separators and zeros at the end.
func markersIn(text string) (found []string) {
	text = toLatin.Replace(text)
	for range 3 { // neighbouring groups share a digit
		text = separated.ReplaceAllString(text, "$1$2")
	}
	numbers := numberText.FindAllString(text, -1)
	for _, marker := range aiMarkers {
		same := func(number string) bool {
			return number == marker || (strings.Contains(number, ".") && keepsZero.ReplaceAllString(number, "") == marker)
		}
		if slices.ContainsFunc(numbers, same) || (marker == "markermodel" && strings.Contains(text, marker)) {
			found = append(found, marker)
		}
	}
	return found
}

func TestMarkersIn(t *testing.T) {
	for text, want := range map[string]int{
		`"37.1357"`: 1, `۳۷٫۱۳۵۷ درصد`: 1, `۱۲۳٬۴۵۷ ریال`: 1, "123,457": 1, "7,654,321": 1, "37.135700": 1, "x1082,": 1, "9876543.0": 1, "markermodel-1": 1,
		"10823": 0, "123456": 0, "1.0823": 0, "": 0,
	} {
		if got := markersIn(text); len(got) != want {
			t.Errorf("%s: found %v, want %d", text, got, want)
		}
	}
}

func TestOwnersNeverSeeMarkers(t *testing.T) {
	e := newAssistantDB(t, func(n int, _ provider.ChatRequest) (provider.ChatReply, error) {
		return searchThenAnswer(n, provider.ChatRequest{})
	})
	ctx := context.Background()
	admin := e.usageAdmin()
	owner := optionalUUID(e.userID("owner"))
	for _, sql := range []string{
		`INSERT INTO ai_models (provider_key, model_key, mode, supports_function_calling, enabled) VALUES ('avalai', 'markermodel', 'chat', true, true)`,
		`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, output_per_1m) SELECT id, now() - interval '1 minute', 7.654321, 9.876543 FROM ai_models`,
		`UPDATE ai_routing_policies SET fixed_model_id = (SELECT id FROM ai_models WHERE model_key = 'markermodel') WHERE mode = 'fixed'`,
		`INSERT INTO ai_exchange_rates (valid_from, rials_per_usd, created_by, created_by_name) VALUES (now() - interval '1 minute', 123457, uuidv7(), 'test')`,
		`INSERT INTO ai_pricing_versions (valid_from, mode, markup_percent, reason, created_by, created_by_name) VALUES (now(), 'markup', 37.1357, 'test', uuidv7(), 'test')`,
		`UPDATE ai_settings SET user_turns_per_minute = 60, installation_open_turns = 10`,
	} {
		e.exec(sql)
	}
	// Every call turns out to cost the same.
	e.ai.Costs = func(ids []string) (costs []provider.ExactCost, err error) {
		for _, id := range ids {
			costs = append(costs, provider.ExactCost{RequestID: id, Unit: "0.00876", PaidIRT: "108.151836", PaidGrantIRT: "0", Currency: "UNIT", Source: "balance"})
		}
		return costs, nil
	}

	// A server with every service that a desktop can reach about AI, and its real session check.
	assistant := NewAssistantService(e.deps, mustTurnKeys(t), nil)
	assistant.poll = 10 * time.Millisecond
	interceptors := connect.WithInterceptors(ValidateInterceptor(), SessionInterceptor(e.deps))
	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewAssistantServiceHandler(assistant, interceptors))
	mux.Handle(dentalv1connect.NewBillingServiceHandler(NewBillingService(e.deps), interceptors))
	server := httptest.NewServer(mux)
	defer server.Close()

	staff := optionalUUID(e.signUp("nurse").GetId())
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id) VALUES ($1, $2)`, e.clinicID, staff)
	for token, session := range map[string]struct {
		user    pgtype.UUID
		billing bool
	}{"owner": {owner, false}, "staff": {staff, false}, "billing-only": {owner, true}} {
		e.exec(`INSERT INTO sessions (token_hash, user_id, installation_id, expires_at, billing_only) SELECT $1, $2, id, now() + interval '60 days', $3 FROM installations`,
			secure.HashToken(token), session.user, session.billing)
	}
	asked := map[string]bool{} // procedure and session with a successful answer
	call := func(what, token, procedure string, req proto.Message) []byte {
		t.Helper()
		body, err := protojson.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := http.NewRequestWithContext(ctx, "POST", server.URL+procedure, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		text, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		for _, values := range res.Header {
			text = append(text, strings.Join(values, " ")...)
		}
		if found := markersIn(string(text)); len(found) > 0 {
			t.Errorf("%s, %s of %s: shows %v\n%s", what, procedure, token, found, text)
		}
		if res.StatusCode == http.StatusOK {
			asked[procedure+" "+token] = true
		}
		return text
	}

	lastMonth := billingMonth(billingMonth(time.Now()).Add(-time.Hour))
	seeded := e.seedAiCall(aiSeed{owner: 100, account: owner, ownerName: "Ali", at: lastMonth.Add(time.Hour), cost: "1081.51836", charge: "1484"})
	var statementID pgtype.UUID
	var statement []byte
	turn := byte(0)
	everything := func(what string) {
		t.Helper()
		for _, token := range []string{"owner", "staff", "billing-only"} {
			turn++
			start := startRequest(turn, "Find Ali Rezaei")
			start.ConversationId = uuidBytes(randomUUID())
			res := &dentalv1.StartTurnResponse{}
			_ = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(jsonOnly(call(what, token, dentalv1connect.AssistantServiceStartTurnProcedure, start)), res)
			tools := results(res.GetTurn(), oneMatch)
			tools.TurnId = start.TurnId
			call(what, token, dentalv1connect.AssistantServiceSubmitToolResultsProcedure, tools)
			call(what, token, dentalv1connect.AssistantServiceSubmitToolResultsProcedure, &dentalv1.SubmitToolResultsRequest{TurnId: start.TurnId, Step: 9})
			call(what, token, dentalv1connect.AssistantServiceCancelTurnProcedure, &dentalv1.CancelTurnRequest{TurnId: start.TurnId})
			call(what, token, dentalv1connect.AssistantServiceGetAssistantAccessProcedure, &dentalv1.GetAssistantAccessRequest{Language: "fa"})
			call(what, token, dentalv1connect.AssistantServiceSetClinicAiEnabledProcedure, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: 1})
			call(what, token, dentalv1connect.BillingServiceListPlansProcedure, &dentalv1.BillingServiceListPlansRequest{})
			call(what, token, dentalv1connect.BillingServiceGetBillingStatusProcedure, &dentalv1.GetBillingStatusRequest{})
			call(what, token, dentalv1connect.BillingServiceQuotePaymentProcedure, &dentalv1.QuotePaymentRequest{PlanId: uuidBytes(randomUUID()), Mode: dentalv1.PurchaseMode_PURCHASE_MODE_EXTEND})
			call(what, token, dentalv1connect.BillingServiceCreatePaymentProcedure, &dentalv1.CreatePaymentRequest{PlanId: uuidBytes(randomUUID()), Mode: dentalv1.PurchaseMode_PURCHASE_MODE_EXTEND, Method: dentalv1.PaymentMethod_PAYMENT_METHOD_FREE})
			call(what, token, dentalv1connect.BillingServiceCreateAiTopUpProcedure, &dentalv1.CreateAiTopUpRequest{AmountRials: 1000, Method: dentalv1.PaymentMethod_PAYMENT_METHOD_BANK_TRANSFER,
				Transfer: &dentalv1.ManualTransfer{PaymentAccountId: uuidBytes(randomUUID()), Reference: "TEST-1", PaidAt: timestamppb.New(time.Now().Add(-time.Hour))}})
			call(what, token, dentalv1connect.BillingServiceListMyPaymentsProcedure, &dentalv1.ListMyPaymentsRequest{})
			call(what, token, dentalv1connect.BillingServiceCancelPaymentProcedure, &dentalv1.CancelPaymentRequest{Id: uuidBytes(randomUUID())})
			for _, month := range []*dentalv1.AiMonth{nil, aiMonthOf(lastMonth)} {
				call(what, token, dentalv1connect.BillingServiceGetMyAiUsageProcedure, &dentalv1.GetMyAiUsageRequest{Month: month})
			}
			call(what, token, dentalv1connect.BillingServiceListMyAiStatementsProcedure, &dentalv1.ListMyAiStatementsRequest{})
			for _, id := range [][]byte{statement, uuidBytes(randomUUID())} {
				call(what, token, dentalv1connect.BillingServiceGetMyAiStatementProcedure, &dentalv1.GetMyAiStatementRequest{Id: id})
			}
		}
		if statement == nil {
			return
		}
		copied, err := admin.GetAiStatementClinicCopy(ctx, &dentalv1.GetAiStatementClinicCopyRequest{Id: statement})
		if err != nil {
			t.Fatal(err)
		}
		if text, err := protojson.Marshal(copied.GetCopy()); err != nil || len(markersIn(string(text)+copied.GetCsvFileName()+string(copied.GetCsv()))) > 0 {
			t.Errorf("%s: the clinic copy shows %v (%v)\n%s", what, markersIn(string(text)+string(copied.GetCsv())), err, copied.GetCsv())
		}
	}

	everything("before the exact costs")
	e.bill()
	e.exec(`UPDATE ai_cost_queue SET next_attempt_at = now() - interval '1 minute'`)
	e.bill()
	if n := e.count(`ai_provider_calls WHERE cost_status = 'exact' AND rate_source = 'provider' AND rials_per_usd = 123461 AND round(cost_rials, 2) = 1081.52`); n == 0 {
		t.Fatal("no call has AvalAI's rate: the test looks for markers that do not exist")
	}
	if err := e.deps.DB.QueryRow(ctx, `SELECT s.id FROM ai_statements s JOIN ai_provider_calls c ON c.owner_user_id = s.owner_user_id
		WHERE c.id = $1 AND s.period_start = $2`, seeded, lastMonth).Scan(&statementID); err != nil {
		t.Fatal(err)
	}
	statement = uuidBytes(statementID)
	everything("with a provisional statement")
	page, err := admin.GetAiStatement(ctx, &dentalv1.GetAiStatementRequest{Id: statement})
	if err != nil {
		t.Fatal(err)
	}
	// The same search finds them where they belong.
	usage, err := admin.ListAiUsage(ctx, &dentalv1.ListAiUsageRequest{Filter: &dentalv1.AiUsageFilter{Month: aiMonthOf(time.Now())}})
	if err != nil {
		t.Fatal(err)
	}
	seen, _ := protojson.Marshal(usage)
	pageText, _ := protojson.Marshal(page)
	if !slices.Contains(markersIn(string(seen)), "123461") || !slices.Contains(markersIn(string(seen)), "markermodel") || !slices.Contains(markersIn(string(pageText)), "1081.51836") {
		t.Errorf("the administrator's pages show only %v and %v", markersIn(string(seen)), markersIn(string(pageText)))
	}
	if _, err := admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(owner), Kind: debit, AmountRials: 5000, Reason: "37.1357 % of 1081.51836", RequestId: uuidBytes(randomUUID())}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.FinalizeAiStatement(ctx, &dentalv1.FinalizeAiStatementRequest{Id: statement, WithEstimates: true, Reason: "rate 123457"}); err != nil {
		t.Fatal(err)
	}
	everything("with a final statement")
	// 16 days later it is overdue, and the balance is used up: every turn is refused for it (N-11).
	clock := e.deps.Now
	e.deps.Now = func() time.Time { return clock().Add(16 * 24 * time.Hour) }
	e.exec(`UPDATE ai_balances SET credited_rials = credited_rials - 40000000`)
	late := startRequest(200, "Hello")
	late.ConversationId = uuidBytes(randomUUID())
	if text := call("overdue", "owner", dentalv1connect.AssistantServiceStartTurnProcedure, late); !strings.Contains(string(text), reasonAiBalanceEmpty) {
		t.Errorf("a turn without a balance: %s", text)
	}
	everything("with an overdue statement")
	e.exec(`UPDATE ai_balances SET credited_rials = credited_rials + 40000000`)
	e.deps.Now = clock
	if _, err := admin.MarkAiStatementPaid(ctx, &dentalv1.MarkAiStatementPaidRequest{Id: statement, AmountRials: 6484, PaidAt: timestamppb.Now(), Reference: "123461", Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	everything("with a paid statement")
	// Custom rates in place of the markup (N-11).
	e.exec(`INSERT INTO ai_pricing_versions (valid_from, mode, rate_input_per_1m_rials, rate_cached_input_per_1m_rials, rate_output_per_1m_rials,
		rate_audio_per_minute_rials, rate_per_image_rials, reason, created_by, created_by_name) VALUES (now(), 'custom_rates', 234567, 234567, 765433, 765433, 765433, 'test', uuidv7(), 'test')`)
	everything("with custom rates")
	if n := e.count(`ai_provider_calls c JOIN ai_pricing_versions v ON v.id = c.pricing_version_id WHERE v.mode = 'custom_rates' AND c.status = 'succeeded' AND c.charge_rials > 0`); n == 0 {
		t.Error("no call was charged with the custom rates")
	}
	for _, refusal := range []struct{ change, back string }{
		{`UPDATE ai_settings SET daily_cost_cap_rials = 1082`, `UPDATE ai_settings SET daily_cost_cap_rials = 100000000`},
		{`UPDATE ai_balances SET credited_rials = credited_rials - 40000000`, `UPDATE ai_balances SET credited_rials = credited_rials + 40000000`},
		{`UPDATE ai_models SET enabled = false`, `UPDATE ai_models SET enabled = true`},
		{`UPDATE ai_settings SET user_turns_per_minute = 1`, `UPDATE ai_settings SET user_turns_per_minute = 60`},
		{`UPDATE ai_settings SET ai_enabled = false`, `UPDATE ai_settings SET ai_enabled = true`},
		{`UPDATE ai_clinic_settings SET ai_enabled = false`, `UPDATE ai_clinic_settings SET ai_enabled = true`},
		{`UPDATE subscriptions SET starts_at = starts_at + interval '9 days', ends_at = ends_at + interval '9 days'`,
			`UPDATE subscriptions SET starts_at = starts_at - interval '9 days', ends_at = ends_at - interval '9 days'`},
	} {
		e.exec(refusal.change)
		everything(refusal.change)
		e.exec(refusal.back)
	}
	for _, procedure := range []string{dentalv1connect.AssistantServiceStartTurnProcedure, dentalv1connect.AssistantServiceSubmitToolResultsProcedure,
		dentalv1connect.AssistantServiceCancelTurnProcedure, dentalv1connect.AssistantServiceGetAssistantAccessProcedure, dentalv1connect.BillingServiceGetMyAiUsageProcedure,
		dentalv1connect.BillingServiceListMyAiStatementsProcedure, dentalv1connect.BillingServiceGetMyAiStatementProcedure} {
		if !asked[procedure+" owner"] {
			t.Errorf("%s was never answered to the owner", procedure)
		}
		staffMay, billingMay := strings.Contains(procedure, "Assistant"), strings.Contains(procedure, "Billing")
		if asked[procedure+" staff"] != staffMay || asked[procedure+" billing-only"] != billingMay {
			t.Errorf("%s answered to staff: %v, to a billing-only session: %v", procedure, asked[procedure+" staff"], asked[procedure+" billing-only"])
		}
	}

	// Every text that a client can show for a reason.
	files, err := filepath.Glob("../languages/files/*.json")
	if err != nil || len(files) < 3 {
		t.Fatalf("language files: %v, %v", files, err)
	}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if found := markersIn(string(text)); len(found) > 0 {
			t.Errorf("%s shows %v", file, found)
		}
	}
}

// jsonOnly cuts off the headers that call puts behind the body.
func jsonOnly(text []byte) []byte {
	if end := strings.LastIndexByte(string(text), '}'); end >= 0 {
		return text[:end+1]
	}
	return text
}
