package service

import (
	"context"
	"encoding/csv"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/provider"
	"dental-server/internal/database"
	"dental-server/internal/languages"
)

// Whatever the amounts are, the lines add up to the total and none is more than a rial away
// from its exact amount.
func TestWholeLinesAddUp(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	amount := func() *big.Rat { return big.NewRat(random.Int64N(4_000_000)-1_000_000, 1000) }
	for range 5000 {
		var lines []aiLine
		charges := new(big.Rat)
		for range 1 + random.IntN(5) {
			l := aiLine{kind: "clinic", groupID: randomUUID(), amount: new(big.Rat).Abs(amount())}
			charges.Add(charges, l.amount)
			lines = append(lines, l)
		}
		whole, sum := wholeRials(charges), int64(0)
		shown := wholeLines(lines, "clinic", whole)
		exact := new(big.Rat).Set(charges)
		for i := range random.IntN(4) {
			l := aiLine{kind: "adjustment", key: "late_correction", amount: amount(), from: pgtype.Timestamptz{Time: time.Unix(int64(i), 0), Valid: true}}
			if i == 3 {
				l.key, l.amount = "admin_credit", big.NewRat(-random.Int64N(3000), 1)
			}
			exact.Add(exact, l.amount)
			lines = append(lines, l)
		}
		due := wholeRials(exact)
		for _, l := range shown {
			sum += l.rials
		}
		if sum != whole {
			t.Fatalf("groups add up to %d, want %d", sum, whole)
		}
		adjustments := wholeAdjustments(lines, whole, due)
		for _, l := range adjustments {
			sum += l.rials
		}
		if len(adjustments) > 0 && sum != due {
			t.Fatalf("all lines add up to %d, want %d", sum, due)
		}
		for _, l := range append(shown, adjustments...) {
			if off := new(big.Rat).Sub(l.amount, big.NewRat(l.rials, 1)); off.Abs(off).Cmp(big.NewRat(2, 1)) >= 0 {
				t.Fatalf("line of %s shown as %d", l.amount.FloatString(3), l.rials)
			}
		}
	}
	// Equal remainders: always the same line gets the rial.
	third := func(id byte) aiLine {
		return aiLine{kind: "user", groupID: aiTestID(id), amount: big.NewRat(10, 3)}
	}
	for range 3 {
		got := wholeLines([]aiLine{third(3), third(1), third(2)}, "user", 10)
		if got[0].groupID != aiTestID(1) || got[0].rials != 4 || got[1].rials != 3 || got[2].rials != 3 {
			t.Errorf("equal lines: %v", got)
		}
	}
}

// The clinic opens this file itself: every word is a text of the Persian language file (AC-97).
func TestClinicCopyCSV(t *testing.T) {
	texts, err := languages.Texts("fa", "aiStatement")
	if err != nil {
		t.Fatal(err)
	}
	file, err := clinicCopyCSV(&dentalv1.AiStatementClinicCopy{
		Summary: &dentalv1.AiClinicCopySummary{Number: "7", OwnerName: "=1+1", Month: &dentalv1.AiMonth{Year: 1405, Month: 9}, TotalDueRials: 90,
			Status: dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_PAID, PaidAt: timestamppb.New(time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC))},
		ByTask:   []*dentalv1.AiClinicCopyGroup{{Label: "text_voice", ChargeRials: 60}, {Label: "photos", ChargeRials: 40}},
		ByClinic: []*dentalv1.AiClinicCopyGroup{{Label: "x;=HYPERLINK(1)", ChargeRials: 100}}, ChargesRials: 100,
		Adjustments: []*dentalv1.AiClinicCopyAdjustment{{Kind: dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CARRY_OVER, AmountRials: -10, FromMonth: &dentalv1.AiMonth{Year: 1405, Month: 8}}},
	})
	if err != nil || !strings.HasPrefix(string(file), csvBOM) {
		t.Fatalf("no byte order mark, or %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(file), csvBOM))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	// Each cell in {} is a text's key.
	want := [][]string{
		{"{columns.section}", "{columns.name}", "{columns.month}", "{columns.value}"},
		{"{sections.statement}", "{fields.owner}", "", "'=1+1"},
		{"{sections.statement}", "{fields.number}", "", "7"},
		{"{sections.statement}", "{fields.month}", "", "1405-09"},
		{"{sections.statement}", "{fields.status}", "", "{statuses.paid}"},
		{"{sections.statement}", "{fields.paidAt}", "", "1405-10-02 00:30"},
		{"{sections.byTask}", "{tasks.text_voice}", "", "60"},
		{"{sections.byTask}", "{tasks.photos}", "", "40"},
		{"{sections.byClinic}", "x =HYPERLINK(1)", "", "100"},
		{"{sections.totals}", "{fields.charges}", "", "100"},
		{"{sections.adjustments}", "{adjustments.carry_over}", "1405-08", "-10"},
		{"{sections.totals}", "{fields.totalDue}", "", "90"},
	}
	for _, row := range want {
		for i, cell := range row {
			if key, ok := strings.CutPrefix(cell, "{"); ok {
				row[i] = texts[strings.TrimSuffix(key, "}")]
			}
		}
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("clinic copy:\n%q\nwant:\n%q", rows, want)
	}
}

// A new status, kind of adjustment or text that is missing in the language file stops here, not
// at a clinic.
func TestClinicCopyHasEveryText(t *testing.T) {
	stamp := timestamppb.New(time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC))
	for value := range dentalv1.AiStatementStatus_name {
		status := dentalv1.AiStatementStatus(value)
		c := &dentalv1.AiStatementClinicCopy{Summary: &dentalv1.AiClinicCopySummary{Status: status, FinalizedAt: stamp, PaidAt: stamp}, CarriedToNextRials: 1,
			ByUser: []*dentalv1.AiClinicCopyGroup{{Label: "Ali"}}}
		for kind := range dentalv1.AiAdjustmentKind_name {
			if kind != 0 {
				c.Adjustments = append(c.Adjustments, &dentalv1.AiClinicCopyAdjustment{Kind: dentalv1.AiAdjustmentKind(kind)})
			}
		}
		// Without a status there is no text for it, and no file with a gap either.
		if file, err := clinicCopyCSV(c); (err != nil) != (value == 0) || (len(file) == 0) != (value == 0) {
			t.Errorf("%s: %v\n%s", status, err, file)
		}
	}
}

func TestPersianDateTime(t *testing.T) {
	for in, want := range map[string]string{
		"2026-03-20T20:29:00Z": "1404-12-29 23:59", "2026-03-20T20:30:00Z": "1405-01-01 00:00",
		"2026-09-22T09:00:00Z": "1405-06-31 12:30", "2026-12-23T00:00:00Z": "1405-10-02 03:30",
	} {
		at, err := time.Parse(time.RFC3339, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := persianDateTime(at); got != want {
			t.Errorf("%s = %s, want %s", in, got, want)
		}
	}
}

// statementEnv has an owner with an account and an administrator, at a time that the test sets.
type statementEnv struct {
	*assistantDB
	admin   dentalv1connect.AdminServiceClient
	billing *BillingService
	owner   pgtype.UUID
	now     time.Time
}

func newStatementEnv(t *testing.T) *statementEnv {
	t.Helper()
	e := &statementEnv{assistantDB: newAssistantDB(t, answerDone)}
	e.admin, e.billing, e.owner = e.usageAdmin(), NewBillingService(e.deps), optionalUUID(e.userID("owner"))
	e.now = time.Now()
	e.deps.Now = func() time.Time { return e.now }
	return e
}

// as is the context of a request of this user, who owns the clinic or not.
func (e *statementEnv) as(user pgtype.UUID, owner bool) context.Context {
	return context.WithValue(context.Background(), sessionKey{}, Session{UserID: user, ClinicID: e.clinicID, IsOwner: owner})
}

// charge seeds a call of the owner in a month of 1405, and bills it.
func (e *statementEnv) charge(month int, cost, charge string) pgtype.UUID {
	e.t.Helper()
	start, _ := persianMonthBounds(1405, month)
	id := e.seedAiCall(aiSeed{owner: 100, account: e.owner, ownerName: "Ali", at: start.Add(time.Hour), cost: cost, charge: charge})
	e.bill()
	return id
}

// over moves the time to just after the month, so that its statement can be finalized.
func (e *statementEnv) over(month int) {
	e.t.Helper()
	_, end := persianMonthBounds(1405, month)
	e.now = end.Add(10 * time.Minute)
	e.bill()
}

// statement is the owner's statement of a month that is not void.
func (e *statementEnv) statement(month int) []byte {
	e.t.Helper()
	start, _ := persianMonthBounds(1405, month)
	var id pgtype.UUID
	if err := e.deps.DB.QueryRow(context.Background(), `SELECT id FROM ai_statements WHERE owner_user_id = $1 AND period_start = $2 AND status <> 'void'`, e.owner, start).Scan(&id); err != nil {
		e.t.Fatalf("statement of month %d: %v", month, err)
	}
	return uuidBytes(id)
}

func (e *statementEnv) page(id []byte) *dentalv1.AiStatement {
	e.t.Helper()
	res, err := e.admin.GetAiStatement(context.Background(), &dentalv1.GetAiStatementRequest{Id: id})
	if err != nil {
		e.t.Fatal(err)
	}
	if !res.GetDatabaseRoleActive() {
		e.t.Error("the database role is reported as not active")
	}
	return res.GetStatement()
}

func (e *statementEnv) finalize(month int) *dentalv1.AiStatement {
	e.t.Helper()
	res, err := e.admin.FinalizeAiStatement(context.Background(), &dentalv1.FinalizeAiStatementRequest{Id: e.statement(month), Reason: "month closed"})
	if err != nil {
		e.t.Fatalf("finalize month %d: %v", month, err)
	}
	return res.GetStatement().GetStatement()
}

func (e *statementEnv) adjust(kind dentalv1.AiAdjustmentKind, amount int64) (*dentalv1.AiAdjustment, error) {
	return e.adjustAs(randomUUID(), kind, amount)
}

func (e *statementEnv) adjustAs(request pgtype.UUID, kind dentalv1.AiAdjustmentKind, amount int64) (*dentalv1.AiAdjustment, error) {
	e.now = e.now.Add(time.Second)
	res, err := e.admin.CreateAiAdjustment(context.Background(), &dentalv1.CreateAiAdjustmentRequest{
		OwnerId: uuidBytes(e.owner), Kind: kind, AmountRials: amount, Reason: " only for admins ", RequestId: uuidBytes(request)})
	return res.GetAdjustment(), err
}

// wantDue checks a statement: status, total due, carried on, unused credit; and that the lines
// that the owner sees add up to it.
func (e *statementEnv) wantDue(what string, m *dentalv1.AiStatement, status string, due, carried, unused int64) {
	e.t.Helper()
	s := m.GetSummary()
	if aiStatusText(s.GetStatus()) != status || s.GetTotalDueRials() != due || m.GetCarriedToNextRials() != carried || m.GetUnusedCreditRials() != unused {
		e.t.Errorf("%s: %s, due %d, carried %d, unused %d; want %s, %d, %d, %d", what, aiStatusText(s.GetStatus()), s.GetTotalDueRials(),
			m.GetCarriedToNextRials(), m.GetUnusedCreditRials(), status, due, carried, unused)
	}
	res, err := e.admin.GetAiStatementClinicCopy(context.Background(), &dentalv1.GetAiStatementClinicCopyRequest{Id: s.GetId()})
	if err != nil {
		e.t.Fatal(err)
	}
	c := res.GetCopy()
	sum := c.GetChargesRials()
	for i, a := range c.GetAdjustments() {
		sum += a.GetAmountRials()
		if i < len(m.GetAdjustments()) && len(c.GetAdjustments()) == len(m.GetAdjustments()) && a.GetKind() == m.GetAdjustments()[i].GetKind() && a.GetAmountRials() != m.GetAdjustments()[i].GetAmountRials() {
			e.t.Errorf("%s: adjustment of %d on the clinic copy, %d on the page", what, a.GetAmountRials(), m.GetAdjustments()[i].GetAmountRials())
		}
	}
	if sum != due+carried-unused || c.GetSummary().GetTotalDueRials() != due {
		e.t.Errorf("%s: the lines add up to %d, want %d (%v)", what, sum, due+carried-unused, c)
	}
	for name, groups := range map[string][]*dentalv1.AiClinicCopyGroup{"task": c.GetByTask(), "clinic": c.GetByClinic(), "user": c.GetByUser()} {
		sum := int64(0)
		for _, g := range groups {
			sum += g.GetChargeRials()
		}
		if sum != c.GetChargesRials() {
			e.t.Errorf("%s: the groups by %s add up to %d of %d", what, name, sum, c.GetChargesRials())
		}
	}
}

const (
	credit      = dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CREDIT
	debit       = dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_DEBIT
	trialCredit = dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TRIAL_CREDIT
)

// A month from the first call to the payment, with a cost that arrives too late.
func TestStatementLife(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	start, _ := persianMonthBounds(1405, 9)
	e.now = start.Add(5 * time.Hour)
	seed := func(owner byte, at time.Time, cost, charge, status, task string) pgtype.UUID {
		return e.seedAiCall(aiSeed{owner: owner, account: e.owner, ownerName: "Ali", at: at, cost: cost, charge: charge, costStatus: status, task: task})
	}
	seed(100, start, "150", "180.4", "estimated", "")
	seed(110, start.Add(time.Hour), "200", "240.3", "estimated", "vision")
	pending := seed(100, start.Add(2*time.Hour), "150", "180", "pending", "")
	e.bill()
	id := e.statement(9)

	draft := e.page(id)
	e.wantDue("draft", draft, "draft", 601, 0, 0)
	finalize := func(estimates bool) error {
		_, err := e.admin.FinalizeAiStatement(ctx, &dentalv1.FinalizeAiStatementRequest{Id: id, WithEstimates: estimates, Reason: "month closed"})
		return err
	}
	wantReason(t, "finalize a draft", finalize(true), reasonAiStatementNotProvisional)
	if draft.GetChargesRialsDec() != "600.7" || draft.GetProviderCostRialsDec() != "500" || draft.GetMarginRialsDec() != "100.7" || draft.GetEstimatedLines() != 2 || draft.GetPendingLines() != 1 ||
		len(draft.GetByModelTask()) != 2 || draft.GetByModelTask()[0].GetLabel() != "m" || draft.GetByModelTask()[0].GetTask() != dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT ||
		draft.GetByModelTask()[0].GetCalls() != 2 || len(draft.GetByClinic()) != 2 || draft.GetByClinic()[0].GetLabel() != "Clinic of Ali" || draft.GetByInstallation()[0].GetLabel() != "PC" ||
		len(draft.GetPricingVersions()) != 1 || len(draft.GetSubscriptionIds()) != 2 {
		t.Errorf("draft = %v", draft)
	}

	e.over(9)
	wantReason(t, "finalize with a pending cost", finalize(false), reasonAiStatementOpenCosts)
	before := e.page(id)
	if err := finalize(true); err != nil {
		t.Fatal(err)
	}
	final := e.page(id)
	e.wantDue("finalized", final, "finalized", 601, 0, 0)
	if final.GetSummary().GetNumber() == "" || final.GetSummary().GetOwnerName() != "Dr. owner" || !final.GetFinalizedWithEstimates() || final.GetSummary().GetFinalizedAt() == nil {
		t.Errorf("finalized = %v", final)
	}
	// Finalizing changes nothing but the state.
	before.Summary, before.FinalizedWithEstimates = final.GetSummary(), true
	if !proto.Equal(before, final) {
		t.Errorf("finalizing changed the page:\n%v\n%v", before, final)
	}
	wantReason(t, "finalize twice", finalize(true), reasonAiStatementNotProvisional)
	if n := e.count(`ai_audit WHERE object_type = 'statement' AND action = 'finalize' AND reason = 'month closed' AND old_value ->> 'status' = 'provisional'
		AND new_value ->> 'status' = 'finalized' AND new_value ->> 'total_due_rials' = '601' AND new_value ->> 'month' = '1405-09'`); n != 1 {
		t.Errorf("%d audit rows of the finalization, want 1", n)
	}

	// The exact cost comes now: 200 instead of 150, so 240 instead of 180. It goes to the next month.
	requestID := e.queueCost(pending, e.now)
	e.ai.Costs = func([]string) ([]provider.ExactCost, error) {
		return []provider.ExactCost{{RequestID: requestID, Unit: "0.0002000005", PaidIRT: "0", PaidGrantIRT: "0", Currency: "UNIT", Source: "credit"}}, nil
	}
	e.bill()
	if after := e.page(id); !proto.Equal(after, final) {
		t.Errorf("a late cost changed the statement: %v", after)
	}
	next := e.page(e.statement(10))
	e.wantDue("next month", next, "draft", 60, 0, 0)
	if a := next.GetAdjustments(); len(a) != 1 || a[0].GetKind() != dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_LATE_CORRECTION || a[0].GetFromMonth().GetMonth() != 9 || len(a[0].GetId()) != 0 {
		t.Errorf("late correction = %v", a)
	}
	if next.GetChargesRialsDec() != "0" || next.GetProviderCostRialsDec() != "50.0005" || next.GetMarginRialsDec() != "10.0001" {
		t.Errorf("next month: charges %s, cost %s, margin %s", next.GetChargesRialsDec(), next.GetProviderCostRialsDec(), next.GetMarginRialsDec())
	}

	pay := func(amount int64, at time.Time) (*dentalv1.AiStatement, error) {
		res, err := e.admin.MarkAiStatementPaid(ctx, &dentalv1.MarkAiStatementPaidRequest{Id: id, AmountRials: amount, PaidAt: timestamppb.New(at), Reference: " TX-1 ", Reason: "bank"})
		return res.GetStatement().GetStatement(), err
	}
	_, err := pay(600, e.now)
	wantReason(t, "part of the amount", err, reasonAiAmountMismatch)
	_, err = pay(601, e.now.Add(time.Hour))
	wantReason(t, "paid in the future", err, reasonInvalidArgument)
	paid, err := pay(601, e.now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	e.wantDue("paid", paid, "paid", 601, 0, 0)
	if paid.GetPaymentReference() != "TX-1" || paid.GetSummary().GetPaidAt().AsTime().Unix() != e.now.Add(-time.Minute).Unix() {
		t.Errorf("paid = %v", paid)
	}
	_, err = pay(601, e.now)
	wantReason(t, "paid twice", err, reasonAiStatementPaid)
	_, err = e.admin.VoidAiStatement(ctx, &dentalv1.VoidAiStatementRequest{Id: id, Reason: "x"})
	wantReason(t, "void a paid one", err, reasonAiStatementPaid)

	list := func(req *dentalv1.ListAiStatementsRequest) string {
		t.Helper()
		res, err := e.admin.ListAiStatements(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, s := range res.GetItems() {
			fmt.Fprintf(&b, "%d:%d ", s.GetMonth().GetMonth(), s.GetTotalDueRials())
		}
		return b.String() + fmt.Sprint(res.GetTotalCount())
	}
	for name, test := range map[string]struct {
		req  *dentalv1.ListAiStatementsRequest
		want string
	}{
		"all":          {&dentalv1.ListAiStatementsRequest{}, "10:60 9:601 2"},
		"second page":  {&dentalv1.ListAiStatementsRequest{Page: 2, PageSize: 1}, "9:601 2"},
		"month":        {&dentalv1.ListAiStatementsRequest{Month: aiMonthOf(start)}, "9:601 1"},
		"status":       {&dentalv1.ListAiStatementsRequest{Status: dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_DRAFT}, "10:60 1"},
		"owner":        {&dentalv1.ListAiStatementsRequest{OwnerId: uuidBytes(e.owner)}, "10:60 9:601 2"},
		"another":      {&dentalv1.ListAiStatementsRequest{OwnerId: uuidBytes(aiTestID(9))}, "0"},
		"name":         {&dentalv1.ListAiStatementsRequest{Query: "dr. OWN"}, "10:60 9:601 2"},
		"unknown name": {&dentalv1.ListAiStatementsRequest{Query: "nobody"}, "0"},
	} {
		if got := list(test.req); got != test.want {
			t.Errorf("list, %s: %q, want %q", name, got, test.want)
		}
	}
	// The number may be in the owner's phone number too.
	if got := list(&dentalv1.ListAiStatementsRequest{Query: final.GetSummary().GetNumber()}); !strings.Contains(got, "9:601") {
		t.Errorf("list, number: %q", got)
	}
	_, err = e.admin.GetAiStatement(ctx, &dentalv1.GetAiStatementRequest{Id: uuidBytes(randomUUID())})
	wantReason(t, "no such statement", err, reasonAiStatementNotFound)
}

// AC-93: a credit of three times a month's charges is used up over the next statements, to the
// last rial. With fractions each month is rounded once, so the sum is the same within a rial.
func TestCreditIsUsedUp(t *testing.T) {
	for _, test := range []struct {
		charge string
		credit int64
		want   [4][2]int64 // due, unused
	}{
		{"1000", 3000, [4][2]int64{{0, 2000}, {0, 1000}, {0, 0}, {1000, 0}}},
		{"1000", 3400, [4][2]int64{{0, 2400}, {0, 1400}, {0, 400}, {600, 0}}},
		{"1000.25", 3001, [4][2]int64{{0, 2001}, {0, 1001}, {0, 1}, {999, 0}}},
	} {
		e := newStatementEnv(t)
		start, _ := persianMonthBounds(1405, 9)
		e.now = start.Add(2 * time.Hour)
		if _, err := e.adjust(credit, test.credit); err != nil {
			t.Fatal(err)
		}
		for i, want := range test.want {
			month := 9 + i
			e.charge(month, "800", test.charge)
			e.over(month)
			e.wantDue(fmt.Sprintf("%s, month %d before", test.charge, month), e.page(e.statement(month)), "provisional", want[0], 0, want[1])
			e.wantDue(fmt.Sprintf("%s, month %d", test.charge, month), e.finalize(month), "finalized", want[0], 0, want[1])
		}
	}
}

// AC-127: a small amount waits for the next statement. It can be neither paid nor voided.
func TestSmallStatementIsCarriedOver(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	e.exec(`UPDATE ai_settings SET min_statement_rials = 1000`)
	e.charge(9, "300", "400.4")
	e.over(9)
	small := e.finalize(9)
	e.wantDue("small", small, "carried_over", 0, 400, 0)
	id := small.GetSummary().GetId()
	_, err := e.admin.MarkAiStatementPaid(ctx, &dentalv1.MarkAiStatementPaidRequest{Id: id, AmountRials: 400, PaidAt: timestamppb.New(e.now), Reference: "x", Reason: "x"})
	wantReason(t, "pay it", err, reasonAiStatementNotFinalized)
	_, err = e.admin.VoidAiStatement(ctx, &dentalv1.VoidAiStatementRequest{Id: id, Reason: "x"})
	wantReason(t, "void it", err, reasonAiStatementNotFinalized)

	e.charge(10, "500", "600")
	e.over(10)
	e.wantDue("next", e.finalize(10), "finalized", 1000, 0, 0) // 1000 is not below the minimum
	list, err := e.admin.ListAiAdjustments(ctx, &dentalv1.ListAiAdjustmentsRequest{OwnerId: uuidBytes(e.owner)})
	if a := list.GetItems(); err != nil || len(a) != 1 || a[0].GetAmountRials() != 400 || a[0].GetKind() != dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CARRY_OVER ||
		a[0].GetFromMonth().GetMonth() != 9 || string(a[0].GetStatementId()) != string(e.statement(10)) {
		t.Errorf("adjustments = %v, %v", list, err)
	}
}

// AC-96: given once, used after the ordinary credits, never below 0, and back after a void.
func TestTrialCredit(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	start, _ := persianMonthBounds(1405, 9)
	e.now = start.Add(2 * time.Hour)
	grant, err := e.adjust(trialCredit, 500)
	if err != nil || grant.GetAmountRials() != -500 || len(grant.GetId()) != 0 || len(grant.GetStatementId()) != 0 || grant.GetReason() != "only for admins" {
		t.Fatalf("grant = %v, %v", grant, err)
	}
	_, err = e.adjust(trialCredit, 1)
	wantReason(t, "second grant", err, reasonAiTrialCreditGranted)
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("second grant: %v", err)
	}
	e.charge(9, "300", "400")
	if _, err := e.adjust(credit, 100); err != nil {
		t.Fatal(err)
	}
	_, end := persianMonthBounds(1405, 9)
	e.now = end.Add(2 * time.Hour)
	e.charge(10, "300", "400")
	remaining := func(what string, want int64) {
		t.Helper()
		res, err := e.admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: uuidBytes(e.owner)})
		if err != nil || res.GetOwner().GetTrialCreditRemainingRials() != want || res.GetOwner().GetTrialCreditGrantedRials() != 500 {
			t.Errorf("%s: %v (%v), want %d left", what, res, err, want)
		}
	}
	// Two open statements: the older one takes its part first.
	e.wantDue("older", e.page(e.statement(9)), "provisional", 0, 0, 0)
	e.wantDue("newer", e.page(e.statement(10)), "draft", 200, 0, 0)
	remaining("nothing final yet", 500)
	first := e.finalize(9)
	e.wantDue("first", first, "finalized", 0, 0, 0)
	if a := first.GetAdjustments(); len(a) != 2 || a[0].GetAmountRials() != -100 || a[0].GetReason() != "only for admins" || a[1].GetAmountRials() != -300 || a[1].GetKind() != trialCredit {
		t.Errorf("adjustments = %v", a)
	}
	remaining("after the first", 200)
	e.wantDue("newer unchanged", e.page(e.statement(10)), "draft", 200, 0, 0)

	void, err := e.admin.VoidAiStatement(ctx, &dentalv1.VoidAiStatementRequest{Id: first.GetSummary().GetId(), Reason: " wrong owner "})
	if err != nil || void.GetStatement().GetStatement().GetVoidReason() != "wrong owner" {
		t.Fatalf("void = %v, %v", void, err)
	}
	e.wantDue("void", e.page(first.GetSummary().GetId()), "void", 0, 0, 0)
	remaining("after the void", 500)
	replace := func(id []byte) (*dentalv1.AiStatement, error) {
		res, err := e.admin.ReplaceAiStatement(ctx, &dentalv1.ReplaceAiStatementRequest{VoidedId: id, Reason: "again"})
		return res.GetStatement().GetStatement(), err
	}
	_, err = replace(e.statement(10))
	wantReason(t, "replace a draft", err, reasonAiStatementNotVoided)
	replacement, err := replace(first.GetSummary().GetId())
	if err != nil || string(replacement.GetReplacesId()) != string(first.GetSummary().GetId()) {
		t.Fatalf("replacement = %v, %v", replacement, err)
	}
	e.wantDue("replacement", replacement, "provisional", 0, 0, 0)
	_, err = replace(first.GetSummary().GetId())
	wantReason(t, "replaced twice", err, reasonAiStatementReplaced)
	// What the replacement gets later is not on the void statement.
	if a, err := e.adjust(debit, 50); err != nil || string(a.GetStatementId()) != string(replacement.GetSummary().GetId()) {
		t.Errorf("debit = %v, %v", a, err)
	}
	if old := e.page(first.GetSummary().GetId()); len(old.GetAdjustments()) != 2 || string(old.GetReplacedById()) != string(replacement.GetSummary().GetId()) {
		t.Errorf("void statement after its replacement: %v", old)
	}
	e.wantDue("final replacement", e.finalize(9), "finalized", 0, 0, 0)
	remaining("after the replacement", 150)
	list, err := e.admin.ListAiAdjustments(ctx, &dentalv1.ListAiAdjustmentsRequest{OwnerId: uuidBytes(e.owner), PageSize: 2})
	if a := list.GetItems(); err != nil || list.GetTotalCount() != 3 || len(a) != 2 || a[0].GetAmountRials() != 50 || a[1].GetAmountRials() != -100 {
		t.Errorf("adjustments = %v, %v", list, err)
	}
}

// An answer that was lost: the panel sends the same request again (SEC-044, N-3).
func TestRepeatedAdjustment(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	start, _ := persianMonthBounds(1405, 9)
	e.now = start.Add(2 * time.Hour)
	e.charge(9, "300", "400")
	wantBooked := func(what string, ledger, trial, audit int) {
		t.Helper()
		if l, c, a := e.count(`ai_ledger WHERE created_by IS NOT NULL`), e.count(`ai_trial_credits`), e.count(`ai_audit WHERE object_type = 'adjustment'`); l != ledger || c != trial || a != audit {
			t.Errorf("%s: %d entries, %d trial credits, %d audit rows; want %d, %d, %d", what, l, c, a, ledger, trial, audit)
		}
	}
	// repeat sends a request again and wants the same answer, on the statement given.
	repeat := func(what string, request pgtype.UUID, first *dentalv1.AiAdjustment, amount int64, statement []byte) {
		t.Helper()
		again, err := e.adjustAs(request, first.GetKind(), amount)
		want := proto.CloneOf(first)
		want.StatementId = statement
		if err != nil || !proto.Equal(again, want) {
			t.Errorf("%s: %v, %v; want %v", what, again, err, want)
		}
	}

	creditID, trialID := randomUUID(), randomUUID()
	first, err := e.adjustAs(creditID, credit, 100)
	if err != nil {
		t.Fatal(err)
	}
	statement := first.GetStatementId()
	repeat("credit", creditID, first, 100, statement)
	grant, err := e.adjustAs(trialID, trialCredit, 500)
	if err != nil {
		t.Fatal(err)
	}
	repeat("trial credit", trialID, grant, 500, nil)
	_, err = e.adjust(trialCredit, 500)
	wantReason(t, "another trial credit", err, reasonAiTrialCreditGranted)
	wantBooked("after the repeats", 1, 1, 2)

	// The id of another request is refused, whichever value differs.
	for what, send := range map[string]func() error{
		"amount": func() error { _, err := e.adjustAs(creditID, credit, 101); return err },
		"kind":   func() error { _, err := e.adjustAs(creditID, debit, 100); return err },
		"trial":  func() error { _, err := e.adjustAs(creditID, trialCredit, 100); return err },
		"ledger": func() error { _, err := e.adjustAs(trialID, credit, 500); return err },
		"owner": func() error {
			_, err := e.admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(aiTestID(9)), Kind: credit, AmountRials: 100, Reason: "only for admins", RequestId: uuidBytes(creditID)})
			return err
		},
		"reason": func() error {
			_, err := e.admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(e.owner), Kind: credit, AmountRials: 100, Reason: "another", RequestId: uuidBytes(creditID)})
			return err
		},
	} {
		err := send()
		wantReason(t, what, err, reasonAiAdjustmentRequestReused)
		if connect.CodeOf(err) != connect.CodeAlreadyExists {
			t.Errorf("%s: %v", what, err)
		}
	}
	wantBooked("after the refusals", 1, 1, 2)

	// Months later the repeat still finds its entry, and opens no statement.
	e.over(9)
	e.finalize(9)
	statements := e.count("ai_statements")
	repeat("finalized", creditID, first, 100, statement)
	if _, err := e.admin.VoidAiStatement(ctx, &dentalv1.VoidAiStatementRequest{Id: statement, Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	repeat("void", creditID, first, 100, statement)
	if n := e.count("ai_statements"); n != statements {
		t.Errorf("%d statements, want %d", n, statements)
	}
	replaced, err := e.admin.ReplaceAiStatement(ctx, &dentalv1.ReplaceAiStatementRequest{VoidedId: statement, Reason: "x"})
	if err != nil {
		t.Fatal(err)
	}
	repeat("replaced", creditID, first, 100, replaced.GetStatement().GetStatement().GetSummary().GetId())
	wantBooked("at the end", 1, 1, 2)
}

// The same request several times at once is booked once.
func TestAdjustmentsAtOnce(t *testing.T) {
	e := newStatementEnv(t)
	req := &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(e.owner), Kind: debit, AmountRials: 5, Reason: "x", RequestId: uuidBytes(randomUUID())}
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			res, err := e.admin.CreateAiAdjustment(context.Background(), req)
			if err != nil {
				t.Error(err)
			}
			ids[i] = string(res.GetAdjustment().GetId())
		})
	}
	wg.Wait()
	slices.Sort(ids)
	if len(slices.Compact(ids)) != 1 || e.count(`ai_ledger WHERE created_by IS NOT NULL`) != 1 || e.count(`ai_audit WHERE object_type = 'adjustment'`) != 1 {
		t.Error("booked more than once")
	}
}

func TestStatementRefusals(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	e.charge(9, "300", "400")
	e.over(9)
	id := e.statement(9)
	finalize := func() error {
		_, err := e.admin.FinalizeAiStatement(ctx, &dentalv1.FinalizeAiStatementRequest{Id: id, WithEstimates: true, Reason: "x"})
		return err
	}
	// The login that owns the tables could change the ledger.
	app := e.deps.DB
	owner, err := database.Open(ctx, testDatabaseURL(t, "TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	e.deps.DB = owner
	wantReason(t, "owner's login", finalize(), reasonAiDatabaseRoleRequired)
	if res, err := e.admin.GetAiStatement(ctx, &dentalv1.GetAiStatementRequest{Id: id}); err != nil || res.GetDatabaseRoleActive() {
		t.Errorf("the page does not tell that the role is missing: %v", err)
	}
	e.deps.DB = app
	e.deps.SystemTime = func() time.Time { return time.Now().Add(2 * time.Minute) }
	wantReason(t, "clocks differ", finalize(), reasonAiClockDifference)
	e.deps.SystemTime = nil

	_, err = e.adjust(credit, 0)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("credit of 0: %v", err)
	}
	_, err = e.adjust(credit, maxAiAdjustmentRials+1)
	wantReason(t, "too large", err, reasonAiValueOutOfRange)
	_, err = e.admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(aiTestID(9)), Kind: credit, AmountRials: 5, Reason: "x", RequestId: uuidBytes(randomUUID())})
	wantReason(t, "unknown owner", err, reasonUserNotFound)
	_, err = e.admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(e.owner), Kind: credit, AmountRials: 5, Reason: "x"})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("credit without a request id: %v", err)
	}

	// A credit that is left over has moved on: this statement can no longer be voided.
	if _, err := e.adjust(credit, 1000); err != nil {
		t.Fatal(err)
	}
	e.wantDue("left over", e.finalize(9), "finalized", 0, 0, 600)
	_, err = e.admin.VoidAiStatement(ctx, &dentalv1.VoidAiStatementRequest{Id: id, Reason: "x"})
	wantReason(t, "void", err, reasonAiStatementCreditCarried)
	if n := e.count(`ai_audit WHERE object_type = 'statement'`); n != 1 {
		t.Errorf("%d audit rows, want only the finalization", n)
	}
}

// A call of the month that still runs keeps its statement open, whatever is ticked (F-8).
func TestFinalizeWaitsForRunningCall(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	e := newAssistantDB(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		close(asked)
		<-release
		return says("Done"), nil
	})
	s := &statementEnv{assistantDB: e, admin: e.usageAdmin(), owner: optionalUUID(e.userID("owner"))}
	_, _, start := persianMonth(time.Now())
	year, month, _ := persianMonth(start)
	s.seedAiCall(aiSeed{owner: 100, account: s.owner, ownerName: "Ali", at: start, cost: "150", charge: "180"})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = e.assistant.StartTurn(context.Background(), startRequest(1, "Hello"))
	}()
	select {
	case <-asked:
	case <-ended:
		t.Fatal("no call was made")
	}
	_, end := persianMonthBounds(year, month)
	e.deps.Now = func() time.Time { return end.Add(10 * time.Minute) }
	e.bill()
	var id pgtype.UUID
	if err := e.deps.DB.QueryRow(context.Background(), `SELECT id FROM ai_statements WHERE status = 'provisional'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	finalize := func() error {
		_, err := s.admin.FinalizeAiStatement(context.Background(), &dentalv1.FinalizeAiStatementRequest{Id: uuidBytes(id), WithEstimates: true, Reason: "x"})
		return err
	}
	wantReason(t, "running call", finalize(), reasonAiStatementOpenCosts)
	close(release)
	<-ended
	if err := finalize(); err != nil {
		t.Error(err)
	}
}

// A statement that is unpaid for too long is shown to the administrator until it is lifted. AI stops
// for it only through the balance.
func TestLiftAiPaymentBlock(t *testing.T) {
	e := newStatementEnv(t)
	ctx := context.Background()
	lift := func() *dentalv1.AiOwner {
		t.Helper()
		res, err := e.admin.LiftAiPaymentBlock(ctx, &dentalv1.LiftAiPaymentBlockRequest{OwnerId: uuidBytes(e.owner), Reason: "promised"})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetOwner()
	}
	for _, month := range []int{9, 10} {
		e.charge(month, "300", "400")
		e.over(month)
		e.finalize(month)
	}
	overdue := func(what string, want bool) {
		t.Helper()
		res, err := e.admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: uuidBytes(e.owner)})
		if err != nil || res.GetOwner().GetPaymentBlocked() != want {
			t.Errorf("%s: overdue %v, %v", what, res.GetOwner().GetPaymentBlocked(), err)
		}
		standing, err := loadAiStanding(ctx, e.deps, e.deps.DB, e.clinicID, e.now)
		if err != nil || standing.refusal() == reasonAiBalanceEmpty {
			t.Errorf("%s: refused for the balance %s, %v", what, standing.sharedBalance, err)
		}
	}
	overdue("month 9 since a month", true)
	if o := lift(); o.GetPaymentBlocked() || !o.GetPaymentBlockLifted() {
		t.Errorf("after the lift: %v", o)
	}
	overdue("lifted", false)
	lift() // again: nothing left to lift
	e.now = e.now.Add(40 * 24 * time.Hour)
	overdue("month 10 later", true)
	if n := e.count(`ai_audit WHERE object_type = 'payment_block' AND action = 'lift' AND jsonb_array_length(coalesce(nullif(new_value -> 'statement_numbers', 'null'), '[]')) = 1`); n != 1 {
		t.Errorf("%d audit rows with a statement, want 1", n)
	}
	_, err := e.admin.LiftAiPaymentBlock(ctx, &dentalv1.LiftAiPaymentBlockRequest{OwnerId: uuidBytes(aiTestID(9)), Reason: "x"})
	wantReason(t, "unknown owner", err, reasonUserNotFound)
}

// AC-98 to 100: the owner sees his own months, and nobody else sees them.
func TestOwnerAiReads(t *testing.T) {
	e := newStatementEnv(t)
	other := optionalUUID(e.signUp("other").GetId())
	e.charge(9, "300", "400.6")
	start, _ := persianMonthBounds(1405, 9)
	e.seedAiCall(aiSeed{owner: 110, account: e.owner, ownerName: "Ali", at: start.Add(time.Hour), cost: "1", charge: "0.7", task: "vision"})
	e.seedAiCall(aiSeed{owner: 120, account: other, ownerName: "Sara", at: start.Add(time.Hour), cost: "5000", charge: "7000"})
	e.over(9)
	if _, err := e.adjust(credit, 100); err != nil {
		t.Fatal(err)
	}
	month, mine := aiMonthOf(start), e.as(e.owner, true)
	id := e.statement(9)
	usage, err := e.billing.GetMyAiUsage(mine, &dentalv1.GetMyAiUsageRequest{Month: month})
	if err != nil || usage.GetChargeRials() != 401 || usage.GetBudgetRials() != 40_000_000 || usage.GetBudgetUsedPercent() != 0 || !usage.GetProvisional() ||
		len(usage.GetByClinic()) != 2 || usage.GetByClinic()[0].GetChargeRials() != 400 || usage.GetByClinic()[1].GetChargeRials() != 1 || usage.GetByUser()[0].GetLabel() != "User of Ali" {
		t.Errorf("usage = %v, %v", usage, err)
	}
	if now, err := e.billing.GetMyAiUsage(mine, &dentalv1.GetMyAiUsageRequest{}); err != nil || now.GetChargeRials() != 0 || now.GetMonth().GetMonth() != 10 || !now.GetProvisional() {
		t.Errorf("this month = %v, %v", now, err)
	}
	e.finalize(9)
	if usage, err = e.billing.GetMyAiUsage(mine, &dentalv1.GetMyAiUsageRequest{Month: month}); err != nil || usage.GetProvisional() || usage.GetChargeRials() != 401 {
		t.Errorf("usage of a final month = %v, %v", usage, err)
	}
	list, err := e.billing.ListMyAiStatements(mine, &dentalv1.ListMyAiStatementsRequest{})
	if err != nil || list.GetTotalCount() != 1 || len(list.GetItems()) != 1 || list.GetItems()[0].GetTotalDueRials() != 301 || list.GetItems()[0].GetNumber() == "" {
		t.Errorf("statements = %v, %v", list, err)
	}
	res, err := e.billing.GetMyAiStatement(mine, &dentalv1.GetMyAiStatementRequest{Id: id})
	s := res.GetStatement()
	if err != nil || s.GetChargesRials() != 401 || len(s.GetByTask()) != 2 || s.GetByTask()[0].GetLabel() != "text_voice" || s.GetByTask()[1].GetLabel() != "photos" ||
		len(s.GetByTask()[0].GetId()) != 0 || len(s.GetAdjustments()) != 1 || s.GetAdjustments()[0].GetAmountRials() != -100 {
		t.Errorf("statement = %v, %v", s, err)
	}
	copied, err := e.admin.GetAiStatementClinicCopy(context.Background(), &dentalv1.GetAiStatementClinicCopyRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := proto.MarshalOptions{Deterministic: true}.Marshal(s)
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(copied.GetCopy())
	if string(a) != string(b) || copied.GetCsvFileName() != "ai-statement-1405-09-"+s.GetSummary().GetNumber()+".csv" {
		t.Errorf("the clinic copy %q differs from what the owner sees: %v", copied.GetCsvFileName(), copied.GetCopy())
	}

	// Another owner.
	theirs := e.as(other, true)
	_, err = e.billing.GetMyAiStatement(theirs, &dentalv1.GetMyAiStatementRequest{Id: id})
	wantReason(t, "another owner's statement", err, reasonAiStatementNotFound)
	if usage, err := e.billing.GetMyAiUsage(theirs, &dentalv1.GetMyAiUsageRequest{Month: month}); err != nil || usage.GetChargeRials() != 7000 || len(usage.GetByClinic()) != 1 {
		t.Errorf("another owner's usage = %v, %v", usage, err)
	}
	if list, err := e.billing.ListMyAiStatements(theirs, &dentalv1.ListMyAiStatementsRequest{}); err != nil || list.GetTotalCount() != 1 || list.GetItems()[0].GetTotalDueRials() != 7000 {
		t.Errorf("another owner's statements = %v, %v", list, err)
	}
	// Staff.
	staff := e.as(other, false)
	for name, call := range map[string]func() error{
		"usage": func() error { _, err := e.billing.GetMyAiUsage(staff, &dentalv1.GetMyAiUsageRequest{}); return err },
		"statements": func() error {
			_, err := e.billing.ListMyAiStatements(staff, &dentalv1.ListMyAiStatementsRequest{})
			return err
		},
		"statement": func() error {
			_, err := e.billing.GetMyAiStatement(staff, &dentalv1.GetMyAiStatementRequest{Id: id})
			return err
		},
	} {
		wantReason(t, "staff: "+name, call(), reasonNotClinicOwner)
	}
	assistant := NewAssistantService(e.deps, mustTurnKeys(t), nil)
	if own, err := assistant.GetAssistantAccess(mine, &dentalv1.GetAssistantAccessRequest{}); err != nil || own.GetMonthlyBudgetRials() != 40_000_000 {
		t.Errorf("owner's access = %v, %v", own, err)
	}
	if theirs, err := assistant.GetAssistantAccess(staff, &dentalv1.GetAssistantAccessRequest{}); err != nil || theirs.GetMonthlyBudgetRials() != 0 || theirs.GetMonthChargeRials() != 0 {
		t.Errorf("staff's access = %v, %v", theirs, err)
	}
}

// The owner's views are the only AI tables that the code of the owner's reads names, apart from
// the switch and settings of the assistant (AC-128).
func TestOwnerCodeReadsOnlyViews(t *testing.T) {
	source, err := os.ReadFile("billing_ai.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range strings.FieldsFunc(string(source), func(r rune) bool { return r != '_' && (r < 'a' || r > 'z') }) {
		if strings.HasPrefix(word, "ai_") && !strings.HasPrefix(word, "ai_owner_") && word != reasonAiStatementNotFound && word != "ai_statements" {
			t.Errorf("billing_ai.go names %s", word)
		}
	}
	if strings.Contains(string(source), "FROM ai_statements") || strings.Contains(string(source), "JOIN ai_statements") {
		t.Error("billing_ai.go reads ai_statements itself")
	}
}
