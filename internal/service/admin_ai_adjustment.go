package service

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
)

// Top-ups that an administrator records, credits, debits and the trial credit that he gives, and
// the end of an overdue stop. Every one is a new row with a reason; none is ever changed or taken back.

const (
	reasonAiTrialCreditGranted      = "ai_trial_credit_already_granted"
	reasonAiAdjustmentRequestReused = "ai_adjustment_request_reused"
)

// maxAiAdjustmentRials is far above any real amount and far below what a sum could overflow.
const maxAiAdjustmentRials = 1_000_000_000_000

// aiAdjustmentItem is one line of ListAiAdjustments and of a statement's adjustments. The
// amount of a late correction is still 0: it depends on the other lines of its statement.
type aiAdjustmentItem struct {
	message *dentalv1.AiAdjustment
	month   time.Time // of the statement; not set for the grant of the trial credit
	from    pgtype.Timestamptz
}

// aiAdjustmentItems selects from the owners' adjustments, where the late corrections of a
// statement and source month are one row.
func aiAdjustmentItems(ctx context.Context, q querier, rest string, args ...any) ([]aiAdjustmentItem, error) {
	rows, err := q.Query(ctx, `
		SELECT id, owner_user_id, kind, amount, reason, created_at, period_start, from_period_start, balance_clinic_id,
			coalesce((SELECT c.name FROM clinics c WHERE c.id = a.balance_clinic_id), '') FROM (
			SELECT id, owner_user_id, entry_type AS kind, charge_rials::bigint AS amount, reason, created_at, period_start, from_period_start, balance_clinic_id
			FROM ai_ledger WHERE entry_type IN ('admin_credit', 'admin_debit', 'carry_over', 'top_up')
			UNION ALL
			SELECT NULL, owner_user_id, 'late_correction', 0, '', max(created_at), period_start, from_period_start, NULL
			FROM ai_ledger WHERE entry_type = 'late_correction' GROUP BY owner_user_id, period_start, from_period_start
			UNION ALL
			SELECT NULL, owner_user_id, 'trial_credit', -amount_rials, reason, granted_at, NULL, NULL, NULL FROM ai_trial_credits) a `+rest, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (aiAdjustmentItem, error) {
		item := aiAdjustmentItem{message: &dentalv1.AiAdjustment{}}
		m := item.message
		var id, owner, clinic pgtype.UUID
		var kind string
		var created, month pgtype.Timestamptz
		err := row.Scan(&id, &owner, &kind, &m.AmountRials, &m.Reason, &created, &month, &item.from, &clinic, &m.ClinicName)
		m.ClinicId = idBytes(clinic)
		m.Id, m.OwnerId, m.Kind, m.CreatedAt, m.FromMonth = idBytes(id), uuidBytes(owner), aiAdjustmentKind(kind), optionalTimestamp(created), optionalAiMonth(item.from)
		item.month = month.Time
		return item, err
	})
}

// ListAiAdjustments shows an owner's adjustments of all months, the newest first.
func (s *AdminService) ListAiAdjustments(ctx context.Context, req *dentalv1.ListAiAdjustmentsRequest) (*dentalv1.ListAiAdjustmentsResponse, error) {
	ownerID, ok := toUUID(req.GetOwnerId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.ListAiAdjustmentsResponse{}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	err := s.d.readAtOnce(ctx, func(tx pgx.Tx) error {
		var total int64
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM ai_ledger WHERE owner_user_id = $1 AND entry_type IN ('admin_credit', 'admin_debit', 'carry_over', 'top_up'))
				+ (SELECT count(DISTINCT (period_start, from_period_start)) FROM ai_ledger WHERE owner_user_id = $1 AND entry_type = 'late_correction')
				+ (SELECT count(*) FROM ai_trial_credits WHERE owner_user_id = $1)`, ownerID).Scan(&total); err != nil {
			return err
		}
		res.TotalCount = uint32(total)
		items, err := aiAdjustmentItems(ctx, tx, `WHERE owner_user_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`, ownerID, limit, offset)
		if err != nil {
			return err
		}
		statements, late := map[time.Time][]byte{}, map[[2]time.Time]int64{}
		for _, item := range items {
			res.Items = append(res.Items, item.message)
			if item.month.IsZero() {
				continue
			}
			if statements[item.month] == nil {
				if statements[item.month], err = aiMonthLateLines(ctx, tx, ownerID, item.month, late); err != nil {
					return err
				}
			}
			item.message.StatementId = statements[item.month]
			if item.message.GetKind() == dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_LATE_CORRECTION {
				item.message.AmountRials = late[[2]time.Time{item.month, item.from.Time}]
			}
		}
		return nil
	})
	if err != nil {
		return nil, clientError(err)
	}
	return res, nil
}

// aiMonthLateLines returns the statement of an owner's month, a void one only if there is no
// other, and adds the whole rials of its late corrections to late.
func aiMonthLateLines(ctx context.Context, q querier, ownerID pgtype.UUID, month time.Time, late map[[2]time.Time]int64) ([]byte, error) {
	var id pgtype.UUID
	if err := q.QueryRow(ctx, `
		SELECT id FROM ai_statements WHERE owner_user_id = $1 AND period_start = $2 ORDER BY status = 'void', id DESC LIMIT 1`, ownerID, month).Scan(&id); err != nil {
		return nil, err
	}
	lines, err := liveAiLines(ctx, q, ownerID, month)
	if err != nil {
		return nil, err
	}
	plain := plainLines(lines)
	charges := sumLines(plain, "clinic")
	due := wholeRials(new(big.Rat).Add(charges, sumLines(plain, "adjustment")))
	for _, l := range wholeAdjustments(plain, wholeRials(charges), due) {
		if l.key == "late_correction" {
			late[[2]time.Time{month, l.from.Time}] = l.rials
		}
	}
	return uuidBytes(id), nil
}

// aiAdjustmentAudit is an adjustment as in the audit.
type aiAdjustmentAudit struct {
	OwnerID     string `json:"owner_id"`
	OwnerName   string `json:"owner_name"`
	Kind        string `json:"kind"`
	AmountRials int64  `json:"amount_rials"`          // above 0: the owner owes more
	Clinic      string `json:"clinic_name,omitempty"` // none: the shared balance
	Month       string `json:"month,omitempty"`
}

// bookedAdjustment is what a request booked.
type bookedAdjustment struct {
	ownerID  pgtype.UUID
	clinicID pgtype.UUID
	kind     string
	amount   int64 // above 0: the owner owes more
	reason   string
}

// aiAdjustmentOf returns what a request booked, nil if nothing yet: the id of its ledger entry
// (none for a trial credit), and its month's statement now, because the first one may have been
// replaced since. The same request sent twice waits here until the first one is over.
func aiAdjustmentOf(ctx context.Context, tx pgx.Tx, requestID pgtype.UUID) (first *bookedAdjustment, id, statement pgtype.UUID, err error) {
	// A statement of its own: only the next one sees what the other transaction committed.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai_adjustment:' || $1::uuid::text, 0))`, requestID); err != nil {
		return nil, id, statement, err
	}
	first = &bookedAdjustment{}
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id, balance_clinic_id, entry_type, charge_rials::bigint, reason, id, (SELECT s.id FROM ai_statements s
			WHERE s.owner_user_id = l.owner_user_id AND s.period_start = l.period_start ORDER BY s.status = 'void', s.id DESC LIMIT 1)
		FROM ai_ledger l WHERE request_id = $1
		UNION ALL
		SELECT owner_user_id, NULL, 'trial_credit', -amount_rials, reason, NULL, NULL FROM ai_trial_credits WHERE request_id = $1`, requestID).
		Scan(&first.ownerID, &first.clinicID, &first.kind, &first.amount, &first.reason, &id, &statement)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, id, statement, nil
	}
	return first, id, statement, err
}

// CreateAiAdjustment changes one of the owner's balances, and puts the top-up, credit or debit on
// the oldest statement that is still open. The trial credit is used by every statement by itself.
func (s *AdminService) CreateAiAdjustment(ctx context.Context, req *dentalv1.CreateAiAdjustmentRequest) (*dentalv1.CreateAiAdjustmentResponse, error) {
	ownerID, ok := toUUID(req.GetOwnerId())
	requestID, idOK := toUUID(req.GetRequestId())
	if !ok || !idOK {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	amount := req.GetAmountRials()
	if amount < 1 || amount > maxAiAdjustmentRials {
		return nil, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
	}
	kind := map[dentalv1.AiAdjustmentKind]string{
		dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CREDIT:       "admin_credit",
		dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_DEBIT:        "admin_debit",
		dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TRIAL_CREDIT: aiTrialCreditLine,
		dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TOP_UP:       "top_up",
	}[req.GetKind()]
	clinicID := optionalUUID(req.GetClinicId())
	if kind == "" || (clinicID.Valid && kind == aiTrialCreditLine) {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	if kind != "admin_debit" {
		amount = -amount
	}
	res := &dentalv1.CreateAiAdjustmentResponse{}
	reason := strings.TrimSpace(req.GetReason())
	err := s.changeAI(ctx, reason, func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		// Before anything else is looked at: a repeat is answered the same whatever happened since.
		first, id, statement, err := aiAdjustmentOf(ctx, tx, requestID)
		if err != nil {
			return aiAudit{}, err
		}
		answer := func() error {
			where, args := `WHERE id = $1`, []any{id}
			if kind == aiTrialCreditLine {
				where, args = `WHERE owner_user_id = $1 AND kind = 'trial_credit'`, []any{ownerID}
			}
			items, err := aiAdjustmentItems(ctx, tx, where, args...)
			if err != nil {
				return err
			}
			res.Adjustment = items[0].message
			res.Adjustment.StatementId = idBytes(statement)
			return nil
		}
		if first != nil {
			if *first != (bookedAdjustment{ownerID, clinicID, kind, amount, reason}) {
				return aiAudit{}, fail(connect.CodeAlreadyExists, reasonAiAdjustmentRequestReused)
			}
			return aiAudit{unchanged: true}, answer()
		}
		row := aiAdjustmentAudit{OwnerID: ownerID.String(), Kind: kind, AmountRials: amount}
		err = tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1`, ownerID).Scan(&row.OwnerName)
		if errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, fail(connect.CodeNotFound, reasonUserNotFound)
		}
		if err != nil {
			return aiAudit{}, err
		}
		if clinicID.Valid {
			if row.Clinic, err = clinicOfOwner(ctx, tx, ownerID, clinicID); err != nil {
				return aiAudit{}, err
			}
		}
		record := aiAudit{action: "create", objectType: "adjustment", objectID: ownerID.String()}
		admin := adminSessionFrom(ctx).AdminID
		if kind == aiTrialCreditLine {
			tag, err := tx.Exec(ctx, `
				INSERT INTO ai_trial_credits (owner_user_id, amount_rials, reason, granted_by, granted_at, request_id) VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (owner_user_id) DO NOTHING`, ownerID, -amount, reason, admin, now, requestID)
			if err != nil {
				return aiAudit{}, err
			}
			if tag.RowsAffected() == 0 {
				return aiAudit{}, fail(connect.CodeAlreadyExists, reasonAiTrialCreditGranted)
			}
			if err := creditAiBalance(ctx, tx, ownerID, pgtype.UUID{}, -amount, now); err != nil {
				return aiAudit{}, err
			}
		} else {
			var month time.Time
			entry := ledgerCredit{ownerID: ownerID, clinicID: clinicID, kind: kind, amount: amount, reason: reason, admin: admin, requestID: requestID}
			if id, statement, month, err = entry.book(ctx, tx, now); err != nil {
				return aiAudit{}, err
			}
			row.Month, record.objectID = aiMonthText(aiMonthOf(month)), id.String()
		}
		record.new = row
		return record, answer()
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// clinicOfOwner returns the name of a clinic of this owner.
func clinicOfOwner(ctx context.Context, q querier, ownerID, clinicID pgtype.UUID) (name string, err error) {
	err = q.QueryRow(ctx, `SELECT name FROM clinics WHERE id = $1 AND owner_id = $2`, clinicID, ownerID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fail(connect.CodeNotFound, reasonClinicNotFound)
	}
	return name, err
}

// aiPaymentLiftAudit names the unpaid statements that no longer stop AI.
type aiPaymentLiftAudit struct {
	OwnerName  string  `json:"owner_name"`
	Statements []int64 `json:"statement_numbers"`
}

// LiftAiPaymentBlock marks the statements that are overdue now as let pass. No statement stops AI any
// more, the balance does; older panels still have the button.
func (s *AdminService) LiftAiPaymentBlock(ctx context.Context, req *dentalv1.LiftAiPaymentBlockRequest) (*dentalv1.LiftAiPaymentBlockResponse, error) {
	ownerID, ok := toUUID(req.GetOwnerId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.LiftAiPaymentBlockResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		var row aiPaymentLiftAudit
		err := tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1`, ownerID).Scan(&row.OwnerName)
		if errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, fail(connect.CodeNotFound, reasonUserNotFound)
		}
		if err != nil {
			return aiAudit{}, err
		}
		// None: it was paid, voided or lifted a moment ago. The audit then shows an empty list.
		rows, err := tx.Query(ctx, `
			WITH lifted AS (
				INSERT INTO ai_payment_block_lifts (statement_id, owner_user_id, reason, lifted_by, lifted_at)
				SELECT id, owner_user_id, $3, $4, $2 FROM ai_statements
				WHERE owner_user_id = $1 AND status = 'finalized' AND total_due_rials > 0
					AND finalized_at < $2::timestamptz - make_interval(days => (SELECT overdue_days::integer FROM ai_settings))
				ON CONFLICT (statement_id) DO NOTHING RETURNING statement_id)
			SELECT s.number FROM ai_statements s JOIN lifted l ON l.statement_id = s.id ORDER BY s.number`,
			ownerID, now, strings.TrimSpace(req.GetReason()), adminSessionFrom(ctx).AdminID)
		if err != nil {
			return aiAudit{}, err
		}
		if row.Statements, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return aiAudit{}, err
		}
		res.Owner, err = s.d.aiOwnerMessage(ctx, tx, ownerID, now)
		return aiAudit{action: "lift", objectType: "payment_block", objectID: ownerID.String(), new: row}, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
