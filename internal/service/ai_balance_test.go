package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

const topUp = dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TOP_UP

// balancesAddUp checks the counters against the ledger that they stand beside.
func (e *assistantDB) balancesAddUp(what string) {
	e.t.Helper()
	if n := e.count(`(SELECT sum(credited_rials - charged_rials) AS balance, sum(reserved_rials) AS reserved FROM ai_balances) b,
		(SELECT coalesce(sum(charge_rials), 0) AS owed FROM ai_ledger WHERE entry_type <> 'carry_over') l WHERE b.balance = -l.owed AND b.reserved = 0`); n != 1 {
		e.t.Errorf("%s: the balances are not what the ledger says", what)
	}
}

// A clinic uses its own balance first, then the one that the owner's clinics share, and stops without either.
func TestAiBalances(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin, owner := e.usageAdmin(), e.userID("owner")
	e.exec(`UPDATE ai_settings SET user_turns_per_minute = 60, daily_cost_cap_rials = NULL`)
	e.exec(`UPDATE ai_balances SET credited_rials = 0`)
	turn := byte(0)
	next := func() (*dentalv1.AssistantTurn, error) {
		turn++
		res, err := e.assistant.StartTurn(ctx, startRequest(turn, "Hello"))
		return res.GetTurn(), err
	}
	give := func(kind dentalv1.AiAdjustmentKind, clinicID []byte, amount int64) (*dentalv1.AiAdjustment, error) {
		res, err := admin.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: owner, Kind: kind, AmountRials: amount,
			Reason: "card to card 1234", RequestId: uuidBytes(randomUUID()), ClinicId: clinicID})
		return res.GetAdjustment(), err
	}
	clinic := uuidBytes(e.clinicID)

	// Nobody allowed this owner or clinic: only the balance is missing.
	_, err := next()
	wantReason(t, "no balance", err, reasonAiBalanceEmpty)

	// A rial is a balance, but no call is made that it does not cover.
	if a, err := give(topUp, clinic, 1); err != nil || a.GetAmountRials() != -1 || string(a.GetClinicId()) != string(clinic) || a.GetClinicName() == "" {
		t.Fatalf("top-up = %v, %v", a, err)
	}
	if got, err := next(); err != nil || got.GetStatus() != failedTurn || got.GetFailureReason() != reasonAiBalanceEmpty || len(e.ai.Requests()) != 0 {
		t.Errorf("a balance of 1 rial: %v, %v", got, err)
	}

	paidBy := func(what, where string) {
		t.Helper()
		before := e.count(`ai_provider_calls WHERE status = 'succeeded' AND ` + where)
		if got, err := next(); err != nil || got.GetStatus() != completed {
			t.Fatalf("%s: %v, %v", what, got, err)
		}
		if after := e.count(`ai_provider_calls WHERE status = 'succeeded' AND ` + where); after != before+1 {
			t.Errorf("%s: paid from the other balance", what)
		}
		e.balancesAddUp(what)
	}
	if _, err := give(topUp, nil, 1_000_000); err != nil {
		t.Fatal(err)
	}
	paidBy("the clinic's own does not cover it", `balance_clinic_id IS NULL`)
	if _, err := give(topUp, clinic, 2_000_000); err != nil {
		t.Fatal(err)
	}
	paidBy("both cover it", `balance_clinic_id = clinic_id`)

	// The owner sees both, the administrator too, staff none.
	access, err := e.assistant.GetAssistantAccess(ctx, &dentalv1.GetAssistantAccessRequest{})
	shared := access.GetSharedBalanceRials()
	if err != nil || shared <= 0 || shared >= 1_000_000 || access.GetBalanceRials() <= 2_000_000 || access.GetBalanceRials() >= 3_000_001 {
		t.Errorf("the owner's access = %v, %v", access, err)
	}
	account, err := admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: owner})
	if b := account.GetOwner().GetBalances(); err != nil || !account.GetOwner().GetAiEnabled() || b.GetSharedRials() != shared || len(b.GetClinics()) != 1 ||
		b.GetSharedRials()+b.GetClinics()[0].GetBalanceRials() != account.GetOwner().GetBalanceRials() {
		t.Errorf("the owner's account = %v, %v", account, err)
	}
	e.signUp("nurse")
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id) VALUES ($1, $2)`, e.clinicID, optionalUUID(e.userID("nurse")))
	if a, err := e.session("nurse", e.clinicID, false).GetAssistantAccess(ctx, &dentalv1.GetAssistantAccessRequest{}); err != nil || !a.GetAvailable() ||
		a.GetBalanceRials() != 0 || a.GetSharedBalanceRials() != 0 {
		t.Errorf("staff's access = %v, %v", a, err)
	}

	// A debit takes it back. The trial credit is never one clinic's, and the clinic must be the owner's.
	debit := dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_DEBIT
	for _, clinicID := range [][]byte{clinic, nil} {
		if _, err := give(debit, clinicID, 3_000_000); err != nil {
			t.Fatal(err)
		}
	}
	e.balancesAddUp("after the debits")
	_, err = next()
	wantReason(t, "after the debits", err, reasonAiBalanceEmpty)
	_, err = give(dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TRIAL_CREDIT, clinic, 5)
	wantReason(t, "trial credit for a clinic", err, reasonInvalidArgument)
	_, err = give(topUp, uuidBytes(randomUUID()), 5)
	wantReason(t, "someone else's clinic", err, reasonClinicNotFound)
}

// An owner reports a transfer; the money counts once an administrator approves it, and only once.
func TestAiTopUpPayment(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.usageAdmin()
	e.exec(`UPDATE ai_balances SET credited_rials = 0`)
	e.session("owner", e.clinicID, true)
	owner := e.billing(fmt.Sprint("owner", e.clinicID, true))
	account, err := admin.CreatePaymentAccount(ctx, &dentalv1.CreatePaymentAccountRequest{BankName: "Bank", HolderName: "Dental Ltd", CardNumber: "6037991234567890"})
	if err != nil {
		t.Fatal(err)
	}
	pay := func(clinicID []byte, amount int64, last4 string) (*dentalv1.Payment, error) {
		res, err := owner.CreateAiTopUp(ctx, &dentalv1.CreateAiTopUpRequest{ClinicId: clinicID, AmountRials: amount, Method: dentalv1.PaymentMethod_PAYMENT_METHOD_CARD_TO_CARD,
			Transfer: &dentalv1.ManualTransfer{PaymentAccountId: account.GetAccount().GetId(), Reference: "123456", PaidAt: timestamppb.New(time.Now().Add(-time.Hour)), PayerCardLast4: last4}})
		return res.GetPayment(), err
	}
	balances := func() *dentalv1.AiBalances {
		t.Helper()
		res, err := owner.GetMyAiUsage(ctx, &dentalv1.GetMyAiUsageRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetBalances()
	}

	_, err = pay(nil, 500_000, "")
	wantReason(t, "no card digits", err, reasonInvalidArgument)
	_, err = pay(uuidBytes(randomUUID()), 500_000, "1234")
	wantReason(t, "not his clinic", err, reasonClinicNotFound)
	shared, err := pay(nil, 500_000, "1234")
	if err != nil || shared.GetStatus() != dentalv1.PaymentStatus_PAYMENT_STATUS_PENDING || shared.GetAiTopUp() == nil || len(shared.GetAiTopUp().GetClinicId()) != 0 ||
		len(shared.GetPlanId()) != 0 || shared.GetAmountRials() != 500_000 {
		t.Fatalf("payment = %v, %v", shared, err)
	}
	_, err = pay(nil, 1, "1234")
	wantReason(t, "a second one", err, reasonPaymentPending)
	status, err := owner.GetBillingStatus(ctx, &dentalv1.GetBillingStatusRequest{})
	if err != nil || status.GetPendingPayment() != nil || string(status.GetPendingAiTopUp().GetId()) != string(shared.GetId()) {
		t.Errorf("status = %v, %v", status, err)
	}
	if b := balances(); b.GetSharedRials() != 0 {
		t.Errorf("counted before the approval: %v", b)
	}

	queue, err := admin.ListPayments(ctx, &dentalv1.ListPaymentsRequest{Status: dentalv1.PaymentStatus_PAYMENT_STATUS_PENDING})
	if err != nil || len(queue.GetPayments()) != 1 || queue.GetPayments()[0].GetPayment().GetAiTopUp() == nil || queue.GetPayments()[0].GetAccount() == nil {
		t.Errorf("queue = %v, %v", queue, err)
	}
	approve := func(p *dentalv1.Payment) error {
		res, err := admin.ApprovePayment(ctx, &dentalv1.ApprovePaymentRequest{Id: p.GetId()})
		if err == nil && (res.GetSubscription() != nil || res.GetPayment().GetStatus() != dentalv1.PaymentStatus_PAYMENT_STATUS_APPROVED) {
			t.Errorf("approved = %v", res)
		}
		return err
	}
	if err := approve(shared); err != nil {
		t.Fatal(err)
	}
	wantReason(t, "approve it twice", approve(shared), reasonPaymentNotPending)
	forClinic, err := pay(uuidBytes(e.clinicID), 700_000, "1234")
	if err != nil || forClinic.GetAiTopUp().GetClinicName() == "" {
		t.Fatalf("payment for a clinic = %v, %v", forClinic, err)
	}
	if err := approve(forClinic); err != nil {
		t.Fatal(err)
	}
	rejected, err := pay(nil, 900_000, "1234")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RejectPayment(ctx, &dentalv1.RejectPaymentRequest{Id: rejected.GetId(), Reason: "not received"}); err != nil {
		t.Fatal(err)
	}
	if b := balances(); b.GetSharedRials() != 500_000 || len(b.GetClinics()) != 1 || b.GetClinics()[0].GetBalanceRials() != 700_000 {
		t.Errorf("balances = %v", b)
	}
	e.balancesAddUp("after the approvals")
	if n := e.count(`ai_audit WHERE object_type = 'adjustment' AND reason = 'card_to_card 123456' AND actor_type = 'admin'`); n != 2 {
		t.Errorf("%d audit rows, want 2", n)
	}
	if list, err := owner.ListMyPayments(ctx, &dentalv1.ListMyPaymentsRequest{}); err != nil || len(list.GetPayments()) != 3 {
		t.Errorf("payments = %v, %v", list, err)
	}
	if got := e.start(startRequest(1, "Hello")); got.GetStatus() != completed {
		t.Errorf("a turn after the top-ups: %v", got)
	}
}

// Two calls at the same moment never use the same money.
func TestReserveAiBalanceTogether(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	owner := optionalUUID(e.userID("owner"))
	e.exec(`UPDATE ai_balances SET credited_rials = 100`)
	results := make(chan error, 5)
	for range cap(results) {
		go func() {
			tx, err := e.deps.DB.Begin(ctx)
			if err != nil {
				results <- err
				return
			}
			defer tx.Rollback(ctx)
			var paidBy pgtype.UUID
			if paidBy, err = reserveAiBalance(ctx, tx, owner, e.clinicID, "40", time.Now()); err == nil && !paidBy.Valid {
				err = tx.Commit(ctx)
			}
			results <- err
		}()
	}
	taken := 0
	for range cap(results) {
		if err := <-results; err == nil {
			taken++
		} else {
			wantReason(t, "no money left", err, reasonAiBalanceEmpty)
		}
	}
	if taken != 2 || e.count(`ai_balances WHERE reserved_rials = 80`) != 1 {
		t.Errorf("%d of 5 calls were covered by 100 rials at 40 each, want 2", taken)
	}
}
