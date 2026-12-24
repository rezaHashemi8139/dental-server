package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
)

// Reviewing payments reported in the desktop app, and the accounts owners pay to.

func (s *AdminService) ListPayments(ctx context.Context, req *dentalv1.ListPaymentsRequest) (*dentalv1.ListPaymentsResponse, error) {
	status := paymentStatusNames[req.GetStatus()] // "" for all
	query := searchText(req.GetQuery())
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())

	from := `
		FROM payments p
		LEFT JOIN plans pl ON pl.id = p.plan_id
		JOIN users u ON u.id = p.user_id
		WHERE ($1 = '' OR p.status = $1)
		  AND ($2 = '' OR ` + ownerMatchesSQL("$2") + ` OR strpos(lower(p.reference), $2) > 0)`

	res := &dentalv1.ListPaymentsResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, status, query).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)

	accounts, err := s.paymentAccounts(ctx)
	if err != nil {
		return nil, err
	}

	// Pending payments are a queue: oldest first. Otherwise newest first.
	rows, err := s.d.DB.Query(ctx, `SELECT`+paymentFields+`,
		coalesce(u.username, ''), u.full_name, coalesce(u.identity, ''), u.phone`+from+`
		ORDER BY CASE WHEN $1 = 'pending' THEN p.created_at END,
		         CASE WHEN $1 = 'pending' THEN p.id END,
		         p.created_at DESC, p.id DESC
		LIMIT $3 OFFSET $4`, status, query, limit, offset)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	for rows.Next() {
		r := &dentalv1.PaymentReview{User: &dentalv1.User{}, Identity: &dentalv1.PersonIdentity{}}
		payment, err := scanPayment(rows, &r.User.Username, &r.User.FullName, &r.Identity.Number, &r.Phone)
		if err != nil {
			return nil, internal(err)
		}
		r.Payment, r.User.Id = payment, payment.GetUserId()
		if t := payment.GetTransfer(); t != nil {
			id, _ := toUUID(t.GetPaymentAccountId())
			r.Account = accounts[id]
		}
		res.Payments = append(res.Payments, r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// paymentAccounts returns every payment account by ID (there are only a few).
func (s *AdminService) paymentAccounts(ctx context.Context) (map[pgtype.UUID]*dentalv1.PaymentAccount, error) {
	rows, err := s.d.DB.Query(ctx, `SELECT `+paymentAccountFields+` FROM payment_accounts`)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	accounts := map[pgtype.UUID]*dentalv1.PaymentAccount{}
	for rows.Next() {
		a, err := scanPaymentAccount(rows)
		if err != nil {
			return nil, internal(err)
		}
		id, _ := toUUID(a.GetId())
		accounts[id] = a
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return accounts, nil
}

func (s *AdminService) ApprovePayment(ctx context.Context, req *dentalv1.ApprovePaymentRequest) (*dentalv1.ApprovePaymentResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	now := s.d.Now()
	adminID := adminSessionFrom(ctx).AdminID

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// The payment, then its owner, locked so the period cannot change meanwhile (as in SellSubscription).
	var userID, clinicID pgtype.UUID
	var mode, status, kind, method, reference string
	var p purchase
	err = tx.QueryRow(ctx, `
		SELECT user_id, plan_id, max_clinics, max_devices_per_clinic, duration_days, price_rials, mode, status,
			kind, ai_clinic_id, method, reference
		FROM payments WHERE id = $1 FOR UPDATE`, id,
	).Scan(&userID, &p.PlanID, &p.MaxClinics, &p.MaxDevicesPerClinic, &p.DurationDays, &p.PriceRials, &mode, &status,
		&kind, &clinicID, &method, &reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonPaymentNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	if status != paymentStatusNames[dentalv1.PaymentStatus_PAYMENT_STATUS_PENDING] {
		return nil, fail(connect.CodeFailedPrecondition, reasonPaymentNotPending)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		return nil, internal(err)
	}

	if kind == paymentAiTopUp {
		payment, err := s.approveAiTopUp(ctx, tx, id, ledgerCredit{ownerID: userID, clinicID: clinicID, kind: "top_up", amount: -p.PriceRials,
			reason: method + " " + reference, admin: adminID, requestID: id}, now)
		if err != nil {
			return nil, clientError(err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, internal(err)
		}
		return &dentalv1.ApprovePaymentResponse{Payment: payment}, nil
	}

	// The limits and price were fixed when reported; the period starts now or when the paid time ends.
	if err := p.schedule(ctx, tx, userID, purchaseModeFromName(mode), now, true); err != nil {
		return nil, err
	}
	sub, err := insertSubscription(ctx, tx, userID, p, req.GetNote(), adminID, now)
	if err != nil {
		return nil, err
	}
	subscriptionID, _ := toUUID(sub.GetId())
	if _, err := tx.Exec(ctx, `
		UPDATE payments SET status = 'approved', subscription_id = $2, reviewed_by = $3, reviewed_at = $4
		WHERE id = $1`, id, subscriptionID, adminID, now); err != nil {
		return nil, internal(err)
	}
	payment, err := scanPayment(tx.QueryRow(ctx, `SELECT`+paymentColumns+` WHERE p.id = $1`, id))
	if err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ApprovePaymentResponse{Payment: payment, Subscription: sub}, nil
}

// approveAiTopUp adds the amount of a payment to the AI balance that it tops up. The payment's id is
// the request id of the entry, so that it is booked once.
func (s *AdminService) approveAiTopUp(ctx context.Context, tx pgx.Tx, id pgtype.UUID, c ledgerCredit, now time.Time) (*dentalv1.Payment, error) {
	row := aiAdjustmentAudit{OwnerID: c.ownerID.String(), Kind: c.kind, AmountRials: c.amount}
	if err := tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1`, c.ownerID).Scan(&row.OwnerName); err != nil {
		return nil, err
	}
	if c.clinicID.Valid {
		var err error
		if row.Clinic, err = clinicOfOwner(ctx, tx, c.ownerID, c.clinicID); err != nil {
			return nil, err
		}
	}
	entry, _, month, err := c.book(ctx, tx, now)
	if err != nil {
		return nil, err
	}
	row.Month = aiMonthText(aiMonthOf(month))
	if err := s.auditAI(ctx, tx, now, aiAudit{action: "create", objectType: "adjustment", objectID: entry.String(), new: row, reason: c.reason}); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payments SET status = 'approved', reviewed_by = $2, reviewed_at = $3 WHERE id = $1`, id, c.admin, now); err != nil {
		return nil, err
	}
	return scanPayment(tx.QueryRow(ctx, `SELECT`+paymentColumns+` WHERE p.id = $1`, id))
}

func (s *AdminService) RejectPayment(ctx context.Context, req *dentalv1.RejectPaymentRequest) (*dentalv1.RejectPaymentResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	tag, err := s.d.DB.Exec(ctx, `
		UPDATE payments SET status = 'rejected', rejection_reason = $2, reviewed_by = $3, reviewed_at = $4
		WHERE id = $1 AND status = 'pending'`, id, req.GetReason(), adminSessionFrom(ctx).AdminID, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	payment, err := scanPayment(s.d.DB.QueryRow(ctx, `SELECT`+paymentColumns+` WHERE p.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonPaymentNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeFailedPrecondition, reasonPaymentNotPending)
	}
	return &dentalv1.RejectPaymentResponse{Payment: payment}, nil
}

func (s *AdminService) ListPaymentAccounts(ctx context.Context, _ *dentalv1.ListPaymentAccountsRequest) (*dentalv1.ListPaymentAccountsResponse, error) {
	rows, err := s.d.DB.Query(ctx, `SELECT `+paymentAccountFields+` FROM payment_accounts ORDER BY active DESC, position, created_at, id`)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	res := &dentalv1.ListPaymentAccountsResponse{}
	for rows.Next() {
		a, err := scanPaymentAccount(rows)
		if err != nil {
			return nil, internal(err)
		}
		res.Accounts = append(res.Accounts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) CreatePaymentAccount(ctx context.Context, req *dentalv1.CreatePaymentAccountRequest) (*dentalv1.CreatePaymentAccountResponse, error) {
	a, err := scanPaymentAccount(s.d.DB.QueryRow(ctx, `
		INSERT INTO payment_accounts (bank_name, holder_name, card_number, iban, position)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+paymentAccountFields,
		req.GetBankName(), req.GetHolderName(), req.GetCardNumber(), req.GetIban(), req.GetPosition()))
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.CreatePaymentAccountResponse{Account: a}, nil
}

func (s *AdminService) UpdatePaymentAccount(ctx context.Context, req *dentalv1.UpdatePaymentAccountRequest) (*dentalv1.UpdatePaymentAccountResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	a, err := scanPaymentAccount(s.d.DB.QueryRow(ctx, `
		UPDATE payment_accounts SET bank_name = $2, holder_name = $3, card_number = $4, iban = $5,
		                            position = $6, active = $7, updated_at = now()
		WHERE id = $1
		RETURNING `+paymentAccountFields,
		id, req.GetBankName(), req.GetHolderName(), req.GetCardNumber(), req.GetIban(), req.GetPosition(), req.GetActive()))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonPaymentAccountNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.UpdatePaymentAccountResponse{Account: a}, nil
}
