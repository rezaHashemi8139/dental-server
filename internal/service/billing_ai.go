package service

import (
	"cmp"
	"context"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
)

// What an owner may see of the AI charges, and the clinic copy of a statement.
//
// Nothing here may tell an owner what a call cost or how the price is made (AC-128). So this
// file reads amounts only from the views ai_owner_*, which do not have those figures; a test
// checks it.

const reasonAiStatementNotFound = "ai_statement_not_found"

func aiMonthOf(at time.Time) *dentalv1.AiMonth {
	year, month, _ := persianMonth(at)
	return &dentalv1.AiMonth{Year: uint32(year), Month: uint32(month)}
}

// idBytes is an id that may be missing: then nothing, where uuidBytes gives 16 zeros.
func idBytes(id pgtype.UUID) []byte {
	if !id.Valid {
		return nil
	}
	return uuidBytes(id)
}

func optionalAiMonth(at pgtype.Timestamptz) *dentalv1.AiMonth {
	if !at.Valid {
		return nil
	}
	return aiMonthOf(at.Time)
}

// aiStatementStatuses are the values of ai_statements.status.
var aiStatementStatuses = map[string]dentalv1.AiStatementStatus{
	"draft":        dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_DRAFT,
	"provisional":  dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_PROVISIONAL,
	"finalized":    dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_FINALIZED,
	"paid":         dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_PAID,
	"void":         dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_VOID,
	"carried_over": dentalv1.AiStatementStatus_AI_STATEMENT_STATUS_CARRIED_OVER,
}

// aiStatementOpen: the totals are not stored, they follow the ledger.
func aiStatementOpen(status string) bool { return status == "draft" || status == "provisional" }

// aiTrialCreditLine is the key of the line with what a statement uses of the trial credit.
// The other adjustment lines have the entry type of the ledger as their key.
const aiTrialCreditLine = "trial_credit"

// aiAdjustmentKinds are the kinds of adjustment lines, in the order in which they are shown.
var aiAdjustmentKinds = []struct {
	key  string
	kind dentalv1.AiAdjustmentKind
}{
	{"carry_over", dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CARRY_OVER},
	{"late_correction", dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_LATE_CORRECTION},
	{"admin_debit", dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_DEBIT},
	{"admin_credit", dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_CREDIT},
	{"top_up", dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TOP_UP},
	{aiTrialCreditLine, dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TRIAL_CREDIT},
}

func aiAdjustmentKind(key string) dentalv1.AiAdjustmentKind {
	for _, k := range aiAdjustmentKinds {
		if k.key == key {
			return k.kind
		}
	}
	return dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_UNSPECIFIED
}

// ---- totals of open statements ----

// openAiTotal is what finalizing an open statement now would give, before the minimum amount.
type openAiTotal struct {
	ownerID pgtype.UUID
	due     int64 // charges and adjustments, rounded once; below 0: credits are left over
	credit  int64 // used of the trial credit
}

func (t openAiTotal) total() int64 { return max(t.due, 0) - t.credit }

// openAiTotals returns the totals of all open statements of these owners. Of one owner the
// oldest comes first: it uses the trial credit before the others do.
func openAiTotals(ctx context.Context, q querier, owners []pgtype.UUID) (map[pgtype.UUID]openAiTotal, error) {
	rows, err := q.Query(ctx, `
		SELECT s.id, s.owner_user_id,
			round(coalesce((SELECT sum(c.charge_rials) FROM ai_owner_month_charges c WHERE c.owner_user_id = s.owner_user_id AND c.period_start = s.period_start), 0)
				+ coalesce((SELECT sum(a.amount_rials) FROM ai_owner_month_adjustments a WHERE a.owner_user_id = s.owner_user_id AND a.period_start = s.period_start), 0))::bigint,
			coalesce((SELECT t.remaining_rials FROM ai_owner_trial_credits t WHERE t.owner_user_id = s.owner_user_id), 0)
		FROM ai_owner_statements s WHERE s.owner_user_id = ANY ($1::uuid[]) AND s.status IN ('draft', 'provisional')
		ORDER BY s.owner_user_id, s.period_start`, owners)
	if err != nil {
		return nil, err
	}
	totals, used := map[pgtype.UUID]openAiTotal{}, map[pgtype.UUID]int64{}
	var id pgtype.UUID
	var t openAiTotal
	var trial int64
	_, err = pgx.ForEachRow(rows, []any{&id, &t.ownerID, &t.due, &trial}, func() error {
		t.credit = min(max(t.due, 0), trial-used[t.ownerID])
		used[t.ownerID] += t.credit
		totals[id] = t
		return nil
	})
	return totals, err
}

// ---- lines ----

// aiLine is a line of a statement: a group of charges (kinds request_group, clinic and user) or an
// adjustment. amount is exact.
type aiLine struct {
	kind    string
	groupID pgtype.UUID
	key     string // text_voice or photos; the kind of an adjustment
	label   string
	from    pgtype.Timestamptz // the month an adjustment comes from
	amount  *big.Rat
	rials   int64 // amount in whole rials, as it is shown
}

// wholeLines returns the lines of a kind in the order in which they are shown, in whole rials
// that add up to total: each is rounded down, and the largest remainders get the rials that
// are missing. Equal ones keep that order, so the result is always the same.
func wholeLines(lines []aiLine, kind string, total int64) []aiLine {
	var found []aiLine
	for _, l := range lines {
		if l.kind == kind {
			found = append(found, l)
		}
	}
	slices.SortStableFunc(found, func(a, b aiLine) int {
		return cmp.Or(b.amount.Cmp(a.amount), slices.Compare(a.groupID.Bytes[:], b.groupID.Bytes[:]), cmp.Compare(a.key, b.key), a.from.Time.Compare(b.from.Time))
	})
	shareRials(found, total)
	return found
}

func shareRials(lines []aiLine, total int64) {
	if len(lines) == 0 {
		return
	}
	order := make([]int, len(lines)) // the largest remainder first
	rest := make([]*big.Rat, len(lines))
	for i, l := range lines {
		down := new(big.Int).Div(l.amount.Num(), l.amount.Denom()) // rounds down below 0 too: a denominator is positive
		lines[i].rials = down.Int64()
		total -= lines[i].rials
		order[i], rest[i] = i, new(big.Rat).Sub(l.amount, new(big.Rat).SetInt(down))
	}
	slices.SortStableFunc(order, func(a, b int) int { return rest[b].Cmp(rest[a]) })
	for i := 0; total > 0; i, total = i+1, total-1 {
		lines[order[i%len(order)]].rials++
	}
	for i := len(order) - 1; total < 0; i, total = i-1, total+1 {
		lines[order[(i%len(order)+len(order))%len(order)]].rials--
	}
}

// wholeAdjustments returns the adjustment lines in whole rials. Only late corrections have
// fractions: they make up what the total before the floor is more than the other lines.
func wholeAdjustments(lines []aiLine, charges, due int64) []aiLine {
	var res, late []aiLine
	rest := due - charges
	for _, l := range lines {
		switch {
		case l.kind != "adjustment":
		case l.key == "late_correction":
			late = append(late, l)
		default:
			l.rials = wholeRials(l.amount)
			if l.key != aiTrialCreditLine { // it is taken from the total, not part of it
				rest -= l.rials
			}
			res = append(res, l)
		}
	}
	shareRials(late, rest)
	res = append(res, late...)
	place := func(l aiLine) int {
		for i, k := range aiAdjustmentKinds {
			if k.key == l.key {
				return i
			}
		}
		return len(aiAdjustmentKinds)
	}
	slices.SortStableFunc(res, func(a, b aiLine) int { return cmp.Or(place(a)-place(b), a.from.Time.Compare(b.from.Time)) })
	return res
}

// sumLines adds up the exact amounts of a kind.
func sumLines(lines []aiLine, kind string) *big.Rat {
	sum := new(big.Rat)
	for _, l := range lines {
		if l.kind == kind {
			sum.Add(sum, l.amount)
		}
	}
	return sum
}

// ownerMonthLines are the charges of an owner's month as they are now.
func ownerMonthLines(ctx context.Context, q querier, ownerID pgtype.UUID, month time.Time) ([]aiLine, error) {
	rows, err := q.Query(ctx, `
		WITH c AS (SELECT * FROM ai_owner_month_charges WHERE owner_user_id = $1 AND period_start = $2)
		SELECT 'clinic', clinic_id, '', coalesce(max(clinic_name), ''), sum(charge_rials)::text FROM c GROUP BY clinic_id
		UNION ALL SELECT 'user', user_id, '', coalesce(max(user_name), ''), sum(charge_rials)::text FROM c GROUP BY user_id
		UNION ALL SELECT 'request_group', NULL, request_group, '', sum(charge_rials)::text FROM c GROUP BY request_group`, ownerID, month)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (l aiLine, err error) {
		var amount string
		err = row.Scan(&l.kind, &l.groupID, &l.key, &l.label, &amount)
		l.amount = rat(amount)
		return l, err
	})
}

// ---- the owner's view of a statement ----

const ownerStatementFields = `id, owner_user_id, coalesce(number, 0), owner_full_name, period_start, status, coalesce(charges_rials, 0), coalesce(trial_credit_rials, 0),
	coalesce(total_due_rials, 0), coalesce(carried_to_next_rials, 0), finalized_at, paid_at`

type ownerStatement struct {
	id, ownerID         pgtype.UUID
	number              int64
	ownerName           string
	month               time.Time
	status              string
	charges, credit     int64
	total, carried      int64
	finalizedAt, paidAt pgtype.Timestamptz
}

func (s *ownerStatement) fields() []any {
	return []any{&s.id, &s.ownerID, &s.number, &s.ownerName, &s.month, &s.status, &s.charges, &s.credit, &s.total, &s.carried, &s.finalizedAt, &s.paidAt}
}

func (s *ownerStatement) summary() *dentalv1.AiOwnerStatementSummary {
	return &dentalv1.AiOwnerStatementSummary{Id: uuidBytes(s.id), Number: aiStatementNumber(s.number), OwnerName: s.ownerName, Month: aiMonthOf(s.month),
		Status: aiStatementStatuses[s.status], TotalDueRials: s.total, FinalizedAt: optionalTimestamp(s.finalizedAt), PaidAt: optionalTimestamp(s.paidAt)}
}

// aiStatementNumber is "" before a statement is finalized.
func aiStatementNumber(number int64) string {
	if number == 0 {
		return ""
	}
	return strconv.FormatInt(number, 10)
}

// ownerStatementView is the owner's view of the statement that where selects from
// ai_owner_statements. The one source of GetMyAiStatement and of the clinic copy.
func ownerStatementView(ctx context.Context, q querier, where string, args ...any) (*dentalv1.AiOwnerStatement, error) {
	s := new(ownerStatement)
	err := q.QueryRow(ctx, `SELECT `+ownerStatementFields+` FROM ai_owner_statements WHERE `+where, args...).Scan(s.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonAiStatementNotFound)
	}
	if err != nil {
		return nil, err
	}
	var lines []aiLine
	var due int64
	if aiStatementOpen(s.status) {
		if lines, err = ownerMonthLines(ctx, q, s.ownerID, s.month); err != nil {
			return nil, err
		}
		adjustments, err := aiLines(ctx, q, `
			SELECT 'adjustment', NULL::uuid, kind, '', from_period_start, amount_rials::text FROM ai_owner_month_adjustments
			WHERE owner_user_id = $1 AND period_start = $2`, s.ownerID, s.month)
		if err != nil {
			return nil, err
		}
		totals, err := openAiTotals(ctx, q, []pgtype.UUID{s.ownerID})
		if err != nil {
			return nil, err
		}
		t := totals[s.id]
		due, s.credit, s.total = t.due, t.credit, t.total()
		lines = append(lines, adjustments...)
		if t.credit > 0 {
			lines = append(lines, aiLine{kind: "adjustment", key: aiTrialCreditLine, amount: new(big.Rat).SetInt64(-t.credit)})
		}
		s.charges = wholeRials(sumLines(lines, "clinic"))
	} else {
		if lines, err = aiLines(ctx, q, `
			SELECT kind, group_id, group_key, label, from_period_start, charge_rials::text FROM ai_owner_statement_lines
			WHERE statement_id = $1 ORDER BY line_no`, s.id); err != nil {
			return nil, err
		}
		// Below 0 when credits were left over: they are on the next statement.
		due = wholeRials(new(big.Rat).Add(sumLines(lines, "clinic"), new(big.Rat).Add(sumLines(lines, "adjustment"), new(big.Rat).SetInt64(s.credit))))
	}
	res := &dentalv1.AiOwnerStatement{Summary: s.summary(), ChargesRials: s.charges, CarriedToNextRials: s.carried}
	for _, part := range []struct {
		kind   string
		groups *[]*dentalv1.AiOwnerStatementGroup
	}{{"request_group", &res.ByTask}, {"clinic", &res.ByClinic}, {"user", &res.ByUser}} {
		for _, l := range wholeLines(lines, part.kind, s.charges) {
			*part.groups = append(*part.groups, &dentalv1.AiOwnerStatementGroup{Id: idBytes(l.groupID), Label: cmp.Or(l.label, l.key), ChargeRials: l.rials})
		}
	}
	for _, l := range wholeAdjustments(lines, s.charges, due) {
		res.Adjustments = append(res.Adjustments, &dentalv1.AiOwnerAdjustment{Kind: aiAdjustmentKind(l.key), AmountRials: l.rials, FromMonth: optionalAiMonth(l.from)})
	}
	return res, nil
}

// aiLines reads lines: kind, group id, key, label, source month and amount.
func aiLines(ctx context.Context, q querier, sql string, args ...any) ([]aiLine, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (l aiLine, err error) {
		var amount string
		err = row.Scan(&l.kind, &l.groupID, &l.key, &l.label, &l.from, &amount)
		l.amount = rat(amount)
		return l, err
	})
}

// readAtOnce runs queries that all see the database at one moment: a call that ends between
// them would make the lines of a statement differ from its total.
func (d *Deps) readAtOnce(ctx context.Context, read func(tx pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, d.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, read)
}

// ---- owner RPCs: every query has the session's own user id in it ----

// GetMyAiUsage shows what the owner is charged for a month so far, and the balances now.
func (s *BillingService) GetMyAiUsage(ctx context.Context, req *dentalv1.GetMyAiUsageRequest) (*dentalv1.GetMyAiUsageResponse, error) {
	ownerID, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	start := billingMonth(s.d.Now())
	if m := req.GetMonth(); m != nil {
		start, _ = persianMonthBounds(int(m.GetYear()), int(m.GetMonth()))
	}
	lines, err := ownerMonthLines(ctx, s.d.DB, ownerID, start)
	if err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.GetMyAiUsageResponse{Month: aiMonthOf(start)}
	if res.ChargeRials, res.BudgetRials, res.BudgetUsedPercent, err = ownerBudgetUse(ctx, s.d.DB, ownerID, lines); err != nil {
		return nil, internal(err)
	}
	if res.Balances, res.BalanceRials, err = ownerBalances(ctx, s.d.DB, ownerID); err != nil {
		return nil, internal(err)
	}
	if err := s.d.DB.QueryRow(ctx, `
		SELECT NOT EXISTS (SELECT 1 FROM ai_owner_statements WHERE owner_user_id = $1 AND period_start = $2 AND status IN ('finalized', 'paid', 'carried_over'))`,
		ownerID, start).Scan(&res.Provisional); err != nil {
		return nil, internal(err)
	}
	for kind, groups := range map[string]*[]*dentalv1.AiOwnerUsageGroup{"clinic": &res.ByClinic, "user": &res.ByUser} {
		for _, l := range wholeLines(lines, kind, res.ChargeRials) {
			*groups = append(*groups, &dentalv1.AiOwnerUsageGroup{Id: uuidBytes(l.groupID), Label: l.label, ChargeRials: l.rials})
		}
	}
	return res, nil
}

// ownerBalances is what an owner can still use: the shared balance and that of every clinic, and
// their sum.
func ownerBalances(ctx context.Context, q querier, ownerID pgtype.UUID) (balances *dentalv1.AiBalances, sum int64, err error) {
	balances = &dentalv1.AiBalances{}
	rows, err := q.Query(ctx, `
		SELECT c.id, c.name, coalesce((SELECT b.balance_rials FROM ai_owner_balances b WHERE b.owner_user_id = c.owner_id AND b.clinic_id = c.id), 0)::text
		FROM clinics c WHERE c.owner_id = $1 ORDER BY c.created_at, c.id`, ownerID)
	if err != nil {
		return nil, 0, err
	}
	if balances.Clinics, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiClinicBalance, error) {
		c := &dentalv1.AiClinicBalance{}
		var id pgtype.UUID
		var balance string
		err := row.Scan(&id, &c.ClinicName, &balance)
		c.ClinicId, c.BalanceRials = uuidBytes(id), floorRials(rat(balance))
		sum += c.BalanceRials
		return c, err
	}); err != nil {
		return nil, 0, err
	}
	var shared string
	if err := q.QueryRow(ctx, `SELECT coalesce((SELECT balance_rials FROM ai_owner_balances WHERE owner_user_id = $1 AND clinic_id IS NULL), 0)::text`, ownerID).Scan(&shared); err != nil {
		return nil, 0, err
	}
	balances.SharedRials = floorRials(rat(shared))
	return balances, sum + balances.SharedRials, nil
}

// ownerBudgetUse compares the charges of a month with the owner's budget; 0 when none is set.
func ownerBudgetUse(ctx context.Context, q querier, ownerID pgtype.UUID, month []aiLine) (charged, budget int64, percent uint32, err error) {
	charges := sumLines(month, "clinic")
	err = q.QueryRow(ctx, `SELECT coalesce((SELECT budget_rials FROM ai_owner_budgets WHERE owner_user_id = $1), 0)`, ownerID).Scan(&budget)
	return wholeRials(charges), budget, aiPercentOf(charges.FloatString(6), budget), err
}

func (s *BillingService) ListMyAiStatements(ctx context.Context, req *dentalv1.ListMyAiStatementsRequest) (*dentalv1.ListMyAiStatementsResponse, error) {
	ownerID, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	res := &dentalv1.ListMyAiStatementsResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM ai_owner_statements WHERE owner_user_id = $1`, ownerID).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)
	totals, err := openAiTotals(ctx, s.d.DB, []pgtype.UUID{ownerID})
	if err != nil {
		return nil, internal(err)
	}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	rows, err := s.d.DB.Query(ctx, `SELECT `+ownerStatementFields+` FROM ai_owner_statements WHERE owner_user_id = $1
		ORDER BY period_start DESC, id DESC LIMIT $2 OFFSET $3`, ownerID, limit, offset)
	if err != nil {
		return nil, internal(err)
	}
	if res.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiOwnerStatementSummary, error) {
		statement := new(ownerStatement)
		err := row.Scan(statement.fields()...)
		if aiStatementOpen(statement.status) {
			statement.total = totals[statement.id].total()
		}
		return statement.summary(), err
	}); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// GetMyAiStatement says "not found" for another owner's statement too.
func (s *BillingService) GetMyAiStatement(ctx context.Context, req *dentalv1.GetMyAiStatementRequest) (*dentalv1.GetMyAiStatementResponse, error) {
	ownerID, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.GetMyAiStatementResponse{}
	if err := s.d.readAtOnce(ctx, func(tx pgx.Tx) (err error) {
		res.Statement, err = ownerStatementView(ctx, tx, `id = $1 AND owner_user_id = $2`, id, ownerID)
		return err
	}); err != nil {
		return nil, clientError(err)
	}
	return res, nil
}
