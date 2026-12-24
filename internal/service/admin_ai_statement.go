package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/database"
	"dental-server/internal/languages"
)

// The monthly statements for administrators: list, page, clinic copy, and their life from
// provisional to paid or void. A statement that is final never changes; what comes later is
// an adjustment on the next one.

const (
	reasonAiStatementNotProvisional = "ai_statement_not_provisional"
	reasonAiStatementOpenCosts      = "ai_statement_has_open_costs"
	reasonAiStatementNotFinalized   = "ai_statement_not_finalized"
	reasonAiStatementPaid           = "ai_statement_paid"
	reasonAiStatementNotVoided      = "ai_statement_not_voided"
	reasonAiStatementReplaced       = "ai_statement_replaced"
	reasonAiStatementCreditCarried  = "ai_statement_credit_carried"
	reasonAiAmountMismatch          = "ai_amount_mismatch"
	reasonAiDatabaseRoleRequired    = "ai_database_role_required"
	reasonAiClockDifference         = "ai_clock_difference"
)

// ---- list ----

const aiStatementSummaryFields = `s.id, coalesce(s.number, 0), s.owner_user_id, s.owner_full_name, s.period_start, s.status, coalesce(s.total_due_rials, 0), s.finalized_at, s.paid_at`

type aiStatementSummary struct {
	id, ownerID         pgtype.UUID
	number, total       int64
	ownerName, status   string
	month               time.Time
	finalizedAt, paidAt pgtype.Timestamptz
}

func (s *aiStatementSummary) fields() []any {
	return []any{&s.id, &s.number, &s.ownerID, &s.ownerName, &s.month, &s.status, &s.total, &s.finalizedAt, &s.paidAt}
}

func (s *aiStatementSummary) message() *dentalv1.AiStatementSummary {
	return &dentalv1.AiStatementSummary{Id: uuidBytes(s.id), Number: aiStatementNumber(s.number), OwnerId: uuidBytes(s.ownerID), OwnerName: s.ownerName,
		Month: aiMonthOf(s.month), Status: aiStatementStatuses[s.status], TotalDueRials: s.total,
		FinalizedAt: optionalTimestamp(s.finalizedAt), PaidAt: optionalTimestamp(s.paidAt)}
}

func (s *AdminService) ListAiStatements(ctx context.Context, req *dentalv1.ListAiStatementsRequest) (*dentalv1.ListAiStatementsResponse, error) {
	// u is the account as it is now; the statement keeps the name of an owner who was deleted.
	from := ` FROM ai_statements s LEFT JOIN users u ON u.id = s.owner_user_id
		WHERE ($1 = '' OR ` + ownerMatchesSQL("$1") + ` OR strpos(lower(s.owner_full_name), $1) > 0 OR strpos(lower(s.owner_username), $1) > 0
			OR s.number::text = $1)`
	args := []any{searchText(req.GetQuery())}
	add := func(condition string, value any) {
		args = append(args, value)
		from += fmt.Sprintf(" AND "+condition, len(args))
	}
	if m := req.GetMonth(); m != nil {
		start, _ := persianMonthBounds(int(m.GetYear()), int(m.GetMonth()))
		add("s.period_start = $%d", start)
	}
	for name, status := range aiStatementStatuses {
		if status == req.GetStatus() {
			add("s.status = $%d", name)
		}
	}
	if len(req.GetOwnerId()) > 0 {
		add("s.owner_user_id = $%d", optionalUUID(req.GetOwnerId()))
	}
	res := &dentalv1.ListAiStatementsResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	rows, err := s.d.DB.Query(ctx, `SELECT `+aiStatementSummaryFields+from+
		fmt.Sprintf(` ORDER BY s.period_start DESC, s.owner_full_name, s.id DESC LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2), append(args, limit, offset)...)
	if err != nil {
		return nil, internal(err)
	}
	var owners []pgtype.UUID
	if res.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiStatementSummary, error) {
		item := new(aiStatementSummary)
		err := row.Scan(item.fields()...)
		if aiStatementOpen(item.status) {
			owners = append(owners, item.ownerID)
		}
		return item.message(), err
	}); err != nil {
		return nil, internal(err)
	}
	totals, err := openAiTotals(ctx, s.d.DB, owners)
	if err != nil {
		return nil, internal(err)
	}
	for _, item := range res.Items {
		if t, open := totals[optionalUUID(item.GetId())]; open {
			item.TotalDueRials = t.total()
		}
	}
	return res, nil
}

// ---- page ----

// aiStatementLine is a line with the figures that only administrators see.
type aiStatementLine struct {
	aiLine
	calls int64
	cost  string
}

func scanAiStatementLine(row pgx.CollectableRow) (l aiStatementLine, err error) {
	var amount string
	err = row.Scan(&l.kind, &l.groupID, &l.key, &l.label, &l.from, &l.calls, &l.cost, &amount)
	l.amount = rat(amount)
	return l, err
}

// liveAiLines builds the lines of an open statement from the ledger: what is frozen into
// ai_statement_items when it is finalized. Names are those of the latest turn, so what was
// deleted since still has one (AC-76).
func liveAiLines(ctx context.Context, q querier, ownerID pgtype.UUID, month time.Time) ([]aiStatementLine, error) {
	name := func(column, id string) string { // column of ai_turns, for the group's id
		return `left(coalesce((SELECT t.` + column + ` FROM ai_provider_calls c JOIN ai_turns t ON t.id = c.turn_id
			WHERE c.` + id + ` = b.` + id + ` AND c.owner_user_id = $1 ORDER BY c.created_at DESC LIMIT 1), ''), 255)`
	}
	const sums = `, count(*) FILTER (WHERE b.entry_type = 'charge'), sum(b.provider_cost_rials)::text, sum(b.charge_rials)::text FROM b`
	rows, err := q.Query(ctx, `
		WITH e AS (SELECT * FROM ai_ledger WHERE owner_user_id = $1 AND period_start = $2),
			b AS (SELECT * FROM e WHERE entry_type IN ('charge', 'cost_correction'))
		SELECT 'request_group', NULL::uuid, CASE WHEN task_type = 'vision' THEN 'photos' ELSE 'text_voice' END, '', NULL::timestamptz`+sums+` GROUP BY 3
		UNION ALL SELECT 'clinic', clinic_id, '', `+name("clinic_name", "clinic_id")+`, NULL`+sums+` GROUP BY clinic_id
		UNION ALL SELECT 'user', user_id, '', `+name("user_name", "user_id")+`, NULL`+sums+` GROUP BY user_id
		UNION ALL SELECT 'installation', installation_id, '', `+name("installation_name", "installation_id")+`, NULL`+sums+` GROUP BY installation_id
		UNION ALL SELECT 'model_task', model_id, task_type, left((SELECT model_key FROM ai_models m WHERE m.id = b.model_id), 255), NULL`+sums+` GROUP BY model_id, task_type
		UNION ALL SELECT 'pricing_version', pricing_version_id, (SELECT version_no::text FROM ai_pricing_versions v WHERE v.id = b.pricing_version_id), '', NULL`+sums+` GROUP BY pricing_version_id
		UNION ALL SELECT 'subscription', subscription_id, '', '', NULL`+sums+` GROUP BY subscription_id
		-- In force during the month, but not used.
		UNION ALL SELECT 'subscription', s.id, '', '', NULL, 0, '0', '0' FROM subscriptions s
			WHERE s.user_id = $1 AND s.starts_at < $3 AND s.ends_at > $2 AND (s.canceled_at IS NULL OR s.canceled_at > greatest(s.starts_at, $2)) AND NOT EXISTS (SELECT 1 FROM b WHERE b.subscription_id = s.id)
		UNION ALL SELECT 'adjustment', NULL, entry_type, '', from_period_start, 0, sum(provider_cost_rials)::text, sum(charge_rials)::text FROM e
			WHERE entry_type NOT IN ('charge', 'cost_correction') GROUP BY entry_type, from_period_start HAVING sum(charge_rials) <> 0`,
		ownerID, month, nextAiMonth(month))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAiStatementLine)
}

// nextAiMonth is the end of the Persian month that starts at start.
func nextAiMonth(start time.Time) time.Time {
	year, month, _ := persianMonth(start)
	_, end := persianMonthBounds(year, month)
	return end
}

func plainLines(lines []aiStatementLine) []aiLine {
	plain := make([]aiLine, len(lines))
	for i, l := range lines {
		plain[i] = l.aiLine
	}
	return plain
}

// aiStatementPage is the full page of a statement, with cost and margin.
func (s *AdminService) aiStatementPage(ctx context.Context, q querier, id pgtype.UUID) (*dentalv1.GetAiStatementResponse, error) {
	head, m := new(aiStatementSummary), &dentalv1.AiStatement{}
	var charges, adjustments, cost string
	var credit int64
	var replaces, replacedBy pgtype.UUID
	var counts [5]int64 // exact, estimated, pending, held, failed
	err := q.QueryRow(ctx, `
		SELECT `+aiStatementSummaryFields+`, s.replaces_statement_id, (SELECT r.id FROM ai_statements r WHERE r.replaces_statement_id = s.id),
			coalesce(s.charges_rials, 0)::text, coalesce(s.adjustments_rials, 0)::text, coalesce(s.provider_cost_rials, 0)::text, coalesce(s.trial_credit_rials, 0),
			coalesce(s.exact_lines, 0)::bigint, coalesce(s.estimated_lines, 0)::bigint, coalesce(s.pending_lines, 0)::bigint, coalesce(s.held_lines, 0)::bigint,
			coalesce(s.failed_lines, 0)::bigint, s.finalized_with_estimates, coalesce(s.carried_to_next_rials, 0), coalesce(s.unused_credit_rials, 0),
			coalesce(s.payment_reference, ''), coalesce(s.void_reason, '')
		FROM ai_statements s WHERE s.id = $1`, id).
		Scan(append(head.fields(), &replaces, &replacedBy, &charges, &adjustments, &cost, &credit, &counts[0], &counts[1], &counts[2], &counts[3], &counts[4],
			&m.FinalizedWithEstimates, &m.CarriedToNextRials, &m.UnusedCreditRials, &m.PaymentReference, &m.VoidReason)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonAiStatementNotFound)
	}
	if err != nil {
		return nil, err
	}
	var lines []aiStatementLine
	var due int64
	if aiStatementOpen(head.status) {
		if lines, err = liveAiLines(ctx, q, head.ownerID, head.month); err != nil {
			return nil, err
		}
		totals, err := openAiTotals(ctx, q, []pgtype.UUID{head.ownerID})
		if err != nil {
			return nil, err
		}
		t := totals[id]
		due, credit, head.total, m.UnusedCreditRials = t.due, t.credit, t.total(), max(-t.due, 0)
		charges = sumLines(plainLines(lines), "clinic").FloatString(6)
		if err := q.QueryRow(ctx, `SELECT coalesce(sum(provider_cost_rials), 0)::text FROM ai_ledger WHERE owner_user_id = $1 AND period_start = $2`,
			head.ownerID, head.month).Scan(&cost); err != nil {
			return nil, err
		}
		if counts, _, err = aiLineCounts(ctx, q, head.ownerID, head.month); err != nil {
			return nil, err
		}
	} else {
		rows, err := q.Query(ctx, `
			SELECT kind, group_id, group_key, label, from_period_start, calls::bigint, provider_cost_rials::text, charge_rials::text
			FROM ai_statement_items WHERE statement_id = $1 ORDER BY line_no`, id)
		if err != nil {
			return nil, err
		}
		if lines, err = pgx.CollectRows(rows, scanAiStatementLine); err != nil {
			return nil, err
		}
		due = wholeRials(new(big.Rat).Add(rat(charges), rat(adjustments)))
	}
	m.Summary, m.ReplacesId, m.ReplacedById = head.message(), idBytes(replaces), idBytes(replacedBy)
	m.ExactLines, m.EstimatedLines, m.PendingLines, m.HeldLines, m.FailedLines =
		uint32(counts[0]), uint32(counts[1]), uint32(counts[2]), uint32(counts[3]), uint32(counts[4])

	// The margin counts late corrections, whose cost is in the statement's cost; the other
	// adjustments are gifts, debts or carried amounts.
	earned := rat(charges)
	slices.SortStableFunc(lines, func(a, b aiStatementLine) int {
		return cmp.Or(b.amount.Cmp(a.amount), strings.Compare(a.groupID.String(), b.groupID.String()), strings.Compare(a.key, b.key))
	})
	for _, l := range lines {
		if l.key == "late_correction" {
			earned.Add(earned, l.amount)
		}
		group := &dentalv1.AiStatementGroup{Id: uuidBytes(l.groupID), Label: l.label, ChargeRialsDec: decimalText(l.amount, 6), Calls: uint32(l.calls),
			ProviderCostRialsDec: decimalText(rat(l.cost), 6), MarginRialsDec: decimalText(new(big.Rat).Sub(l.amount, rat(l.cost)), 6)}
		switch l.kind {
		case "model_task":
			group.Task = aiTask(l.key)
			m.ByModelTask = append(m.ByModelTask, group)
		case "clinic":
			m.ByClinic = append(m.ByClinic, group)
		case "installation":
			m.ByInstallation = append(m.ByInstallation, group)
		case "user":
			m.ByUser = append(m.ByUser, group)
		case "subscription":
			m.SubscriptionIds = append(m.SubscriptionIds, group.Id)
		case "pricing_version":
			version, err := strconv.ParseUint(l.key, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("statement line: %w", err)
			}
			m.PricingVersions = append(m.PricingVersions, uint32(version))
		}
	}
	slices.Sort(m.PricingVersions)
	m.ChargesRialsDec, m.ProviderCostRialsDec = decimalText(rat(charges), 6), decimalText(rat(cost), 6)
	m.MarginRialsDec = decimalText(earned.Sub(earned, rat(cost)), 6)
	if m.Adjustments, err = aiStatementAdjustments(ctx, q, head, plainLines(lines), wholeRials(rat(charges)), due, credit); err != nil {
		return nil, err
	}
	res := &dentalv1.GetAiStatementResponse{Statement: m}
	res.DatabaseRoleActive, err = database.SplitActive(ctx, q)
	return res, err
}

// aiLineCounts counts the calls of an owner's month by cost status (exact, estimated,
// pending, held, failed) and those that are still running.
func aiLineCounts(ctx context.Context, q querier, ownerID pgtype.UUID, month time.Time) (counts [5]int64, running int64, err error) {
	err = q.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE cost_status = 'exact'), count(*) FILTER (WHERE cost_status = 'estimated'), count(*) FILTER (WHERE cost_status = 'pending'),
			count(*) FILTER (WHERE cost_status = 'held'), count(*) FILTER (WHERE cost_status = 'failed'), count(*) FILTER (WHERE status = 'in_flight')
		FROM ai_provider_calls WHERE owner_user_id = $1 AND created_at >= $2 AND created_at < $3`, ownerID, month, nextAiMonth(month)).
		Scan(&counts[0], &counts[1], &counts[2], &counts[3], &counts[4], &running)
	return counts, running, err
}

// aiStatementAdjustments are the adjustments of a statement, each credit and debit of an
// administrator on its own, with its reason.
func aiStatementAdjustments(ctx context.Context, q querier, head *aiStatementSummary, lines []aiLine, charges, due, credit int64) ([]*dentalv1.AiAdjustment, error) {
	late := map[time.Time]int64{}
	for _, l := range wholeAdjustments(lines, charges, due) {
		if l.key == "late_correction" {
			late[l.from.Time.UTC()] = l.rials
		}
	}
	// The month of a void statement can get entries again: they are on its replacement.
	items, err := aiAdjustmentItems(ctx, q, `
		WHERE owner_user_id = $1 AND period_start = $2 AND ($3::timestamptz IS NULL OR created_at <= $3) ORDER BY created_at, id`,
		head.ownerID, head.month, head.finalizedAt)
	if err != nil {
		return nil, err
	}
	var res []*dentalv1.AiAdjustment
	for _, item := range items {
		item.message.StatementId = uuidBytes(head.id)
		if item.message.GetKind() == dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_LATE_CORRECTION {
			whole, ok := late[item.from.Time.UTC()]
			if !ok { // they cancel each other out
				continue
			}
			item.message.AmountRials = whole
		}
		res = append(res, item.message)
	}
	if credit > 0 {
		res = append(res, &dentalv1.AiAdjustment{OwnerId: uuidBytes(head.ownerID), Kind: dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TRIAL_CREDIT,
			AmountRials: -credit, StatementId: uuidBytes(head.id), CreatedAt: optionalTimestamp(head.finalizedAt)})
	}
	return res, nil
}

func (s *AdminService) GetAiStatement(ctx context.Context, req *dentalv1.GetAiStatementRequest) (*dentalv1.GetAiStatementResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var res *dentalv1.GetAiStatementResponse
	if err := s.d.readAtOnce(ctx, func(tx pgx.Tx) (err error) {
		res, err = s.aiStatementPage(ctx, tx, id)
		return err
	}); err != nil {
		return nil, clientError(err)
	}
	return res, nil
}

// ---- clinic copy ----

// GetAiStatementClinicCopy is what the owner sees of a statement, to print or to send as CSV.
func (s *AdminService) GetAiStatementClinicCopy(ctx context.Context, req *dentalv1.GetAiStatementClinicCopyRequest) (*dentalv1.GetAiStatementClinicCopyResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var view *dentalv1.AiOwnerStatement
	if err := s.d.readAtOnce(ctx, func(tx pgx.Tx) (err error) {
		view, err = ownerStatementView(ctx, tx, `id = $1`, id)
		return err
	}); err != nil {
		return nil, clientError(err)
	}
	// The two messages have the same fields (a test compares them), so nothing can be added on the way.
	copied := &dentalv1.AiStatementClinicCopy{}
	encoded, err := proto.Marshal(view)
	if err == nil {
		err = proto.Unmarshal(encoded, copied)
	}
	if err != nil {
		return nil, internal(err)
	}
	file, err := clinicCopyCSV(copied)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.GetAiStatementClinicCopyResponse{Copy: copied, CsvFileName: clinicCopyName(copied.GetSummary()), Csv: file}, nil
}

func aiMonthText(m *dentalv1.AiMonth) string {
	if m == nil {
		return ""
	}
	return fmt.Sprintf("%04d-%02d", m.GetYear(), m.GetMonth())
}

func aiStatusText(status dentalv1.AiStatementStatus) string {
	return strings.ToLower(strings.TrimPrefix(status.String(), "AI_STATEMENT_STATUS_"))
}

func clinicCopyName(s *dentalv1.AiClinicCopySummary) string {
	return "ai-statement-" + aiMonthText(s.GetMonth()) + "-" + cmp.Or(s.GetNumber(), aiStatusText(s.GetStatus())) + ".csv"
}

// clinicCopyTexts are the texts of the clinic copy's CSV. Clinics open that file themselves, so it
// is in Persian, the language built into their app; the internal export stays in English.
var clinicCopyTexts = sync.OnceValues(func() (map[string]string, error) { return languages.Texts("fa", "aiStatement") })

// clinicCopyCSV writes the clinic copy, and only that, as CSV.
func clinicCopyCSV(c *dentalv1.AiStatementClinicCopy) ([]byte, error) {
	texts, err := clinicCopyTexts()
	if err != nil {
		return nil, err
	}
	var missing []string
	text := func(key string) string {
		found, ok := texts[key]
		if !ok {
			missing = append(missing, key)
		}
		return found
	}
	h := c.GetSummary()
	rials := func(n int64) string { return strconv.FormatInt(n, 10) }
	var rows [][]string
	add := func(section, name, month, value string) { rows = append(rows, []string{section, name, month, value}) }

	add(text("columns.section"), text("columns.name"), text("columns.month"), text("columns.value"))
	statement := text("sections.statement")
	add(statement, text("fields.owner"), "", csvText(h.GetOwnerName()))
	add(statement, text("fields.number"), "", h.GetNumber())
	add(statement, text("fields.month"), "", aiMonthText(h.GetMonth()))
	add(statement, text("fields.status"), "", text("statuses."+aiStatusText(h.GetStatus())))
	if at := h.GetFinalizedAt(); at != nil {
		add(statement, text("fields.finalizedAt"), "", persianDateTime(at.AsTime()))
	}
	if at := h.GetPaidAt(); at != nil {
		add(statement, text("fields.paidAt"), "", persianDateTime(at.AsTime()))
	}
	for _, g := range c.GetByTask() {
		add(text("sections.byTask"), text("tasks."+g.GetLabel()), "", rials(g.GetChargeRials()))
	}
	for _, g := range c.GetByClinic() {
		add(text("sections.byClinic"), csvText(g.GetLabel()), "", rials(g.GetChargeRials()))
	}
	for _, g := range c.GetByUser() {
		add(text("sections.byUser"), csvText(g.GetLabel()), "", rials(g.GetChargeRials()))
	}
	totals := text("sections.totals")
	add(totals, text("fields.charges"), "", rials(c.GetChargesRials()))
	for _, a := range c.GetAdjustments() {
		kind := strings.ToLower(strings.TrimPrefix(a.GetKind().String(), "AI_ADJUSTMENT_KIND_"))
		add(text("sections.adjustments"), text("adjustments."+kind), aiMonthText(a.GetFromMonth()), rials(a.GetAmountRials()))
	}
	if n := c.GetCarriedToNextRials(); n > 0 {
		add(totals, text("fields.carriedToNext"), "", rials(n))
	}
	add(totals, text("fields.totalDue"), "", rials(h.GetTotalDueRials()))
	if len(missing) > 0 {
		return nil, fmt.Errorf("texts missing in aiStatement: %s", strings.Join(missing, ", "))
	}

	var file bytes.Buffer
	file.WriteString(csvBOM)
	err = csv.NewWriter(&file).WriteAll(rows)
	return file.Bytes(), err
}

// ---- finalize, pay, void, replace ----

// aiStatementAudit is a statement as in the audit.
type aiStatementAudit struct {
	OwnerID       string `json:"owner_id"`
	OwnerName     string `json:"owner_name"`
	Month         string `json:"month"`
	Status        string `json:"status"`
	Number        int64  `json:"number,omitempty"`
	TotalDue      *int64 `json:"total_due_rials,omitempty"`
	Carried       int64  `json:"carried_to_next_rials,omitempty"`
	UnusedCredit  int64  `json:"unused_credit_rials,omitempty"`
	TrialCredit   int64  `json:"trial_credit_rials,omitempty"`
	WithEstimates bool   `json:"with_estimates,omitempty"`
	Reference     string `json:"payment_reference,omitempty"`
	PaidAt        string `json:"paid_at,omitempty"`
	Replaces      string `json:"replaces_id,omitempty"`
}

// lockAiStatement reads a statement and keeps everyone else from changing it, and from adding
// an entry to its month, until the transaction ends.
func lockAiStatement(ctx context.Context, tx pgx.Tx, id pgtype.UUID) (*aiStatementSummary, aiStatementAudit, error) {
	s := new(aiStatementSummary)
	err := tx.QueryRow(ctx, `SELECT `+aiStatementSummaryFields+` FROM ai_statements s WHERE s.id = $1 FOR UPDATE`, id).Scan(s.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, aiStatementAudit{}, fail(connect.CodeNotFound, reasonAiStatementNotFound)
	}
	if err != nil {
		return nil, aiStatementAudit{}, err
	}
	audit := aiStatementAudit{OwnerID: s.ownerID.String(), OwnerName: s.ownerName, Month: aiMonthText(aiMonthOf(s.month)), Status: s.status, Number: s.number}
	if !aiStatementOpen(s.status) {
		audit.TotalDue = &s.total
	}
	return s, audit, nil
}

// changeAiStatement runs change and returns the statement as it is afterwards.
func (s *AdminService) changeAiStatement(ctx context.Context, id []byte, reason, action string,
	change func(tx pgx.Tx, id pgtype.UUID, now time.Time) (after pgtype.UUID, old, new aiStatementAudit, err error)) (*dentalv1.GetAiStatementResponse, error) {
	statementID, ok := toUUID(id)
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var res *dentalv1.GetAiStatementResponse
	err := s.changeAI(ctx, reason, func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		after, old, new, err := change(tx, statementID, now)
		if err != nil {
			return aiAudit{}, err
		}
		res, err = s.aiStatementPage(ctx, tx, after)
		return aiAudit{action: action, objectType: "statement", objectID: after.String(), old: old, new: new}, err
	})
	return res, err
}

func (s *AdminService) FinalizeAiStatement(ctx context.Context, req *dentalv1.FinalizeAiStatementRequest) (*dentalv1.FinalizeAiStatementResponse, error) {
	statement, err := s.changeAiStatement(ctx, req.GetId(), req.GetReason(), "finalize",
		func(tx pgx.Tx, id pgtype.UUID, _ time.Time) (after pgtype.UUID, old, new aiStatementAudit, err error) {
			old, new, err = s.finalizeAiStatement(ctx, tx, id, req.GetWithEstimates())
			return id, old, new, err
		})
	if err != nil {
		return nil, err
	}
	return &dentalv1.FinalizeAiStatementResponse{Statement: statement}, nil
}

// finalizeAiStatement fixes the totals and lines of a month for good. The database checks the
// totals against the ledger once more (ai_statements_guard).
func (s *AdminService) finalizeAiStatement(ctx context.Context, tx pgx.Tx, id pgtype.UUID, withEstimates bool) (old, final aiStatementAudit, err error) {
	refuse := func(reason string) error { return fail(connect.CodeFailedPrecondition, reason) }
	// A login that could change the ledger behind our back must not make a statement final.
	if active, err := database.SplitActive(ctx, tx); err != nil {
		return old, final, err
	} else if !active {
		return old, final, refuse(reasonAiDatabaseRoleRequired)
	}
	if agree, err := s.d.clocksAgree(ctx, tx); err != nil {
		return old, final, err
	} else if !agree {
		return old, final, refuse(reasonAiClockDifference)
	}
	var ownerID pgtype.UUID
	var month time.Time
	var status string
	err = tx.QueryRow(ctx, `SELECT owner_user_id, period_start, status FROM ai_statements WHERE id = $1`, id).Scan(&ownerID, &month, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return old, final, fail(connect.CodeNotFound, reasonAiStatementNotFound)
	}
	if err != nil {
		return old, final, err
	}
	if status != "provisional" {
		return old, final, refuse(reasonAiStatementNotProvisional)
	}
	// The same lock as in ai_trial_credit_uses_guard: one finalization of an owner at a time.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai_trial_credit:' || $1::uuid::text, 0))`, ownerID); err != nil {
		return old, final, err
	}
	// Every call of the month must be on it, also one that the billing worker has not reached.
	unbilled, err := unbilledCalls(ctx, tx, ` AND c.owner_user_id = $1 AND c.created_at >= $2 AND c.created_at < $3 ORDER BY c.created_at`, ownerID, month, nextAiMonth(month))
	if err != nil {
		return old, final, err
	}
	for _, call := range unbilled {
		if _, err := billCall(ctx, tx, call, s.d.Now()); err != nil {
			return old, final, err
		}
	}
	head, old, err := lockAiStatement(ctx, tx, id)
	if err != nil {
		return old, final, err
	}
	if head.status != "provisional" { // finalized while this one waited
		return old, final, refuse(reasonAiStatementNotProvisional)
	}
	counts, running, err := aiLineCounts(ctx, tx, ownerID, month)
	if err != nil {
		return old, final, err
	}
	estimates := counts[2]+counts[3]+counts[4] > 0
	if running > 0 || (estimates && !withEstimates) {
		return old, final, refuse(reasonAiStatementOpenCosts)
	}

	// Read after the lock, so that every entry of the statement is older than this.
	now := s.d.Now()
	lines, err := liveAiLines(ctx, tx, ownerID, month)
	if err != nil {
		return old, final, err
	}
	var charges, adjustments, cost string
	var due, trial, minimum int64
	if err := tx.QueryRow(ctx, `
		SELECT charges::text, adjustments::text, cost::text, round(charges + adjustments)::bigint,
			coalesce((SELECT remaining_rials FROM ai_owner_trial_credits WHERE owner_user_id = $1), 0), (SELECT min_statement_rials FROM ai_settings)
		FROM (SELECT coalesce(sum(charge_rials) FILTER (WHERE entry_type IN ('charge', 'cost_correction')), 0) AS charges,
				coalesce(sum(charge_rials) FILTER (WHERE entry_type NOT IN ('charge', 'cost_correction')), 0) AS adjustments,
				coalesce(sum(provider_cost_rials), 0) AS cost
			FROM ai_ledger WHERE owner_user_id = $1 AND period_start = $2) l`, ownerID, month).
		Scan(&charges, &adjustments, &cost, &due, &trial, &minimum); err != nil {
		return old, final, err
	}
	credit := min(max(due, 0), trial)
	total, carried, unused := max(due, 0)-credit, int64(0), max(-due, 0)
	status = "finalized"
	if total > 0 && total < minimum {
		total, carried, status = 0, total, "carried_over"
	}
	if credit > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO ai_trial_credit_uses (owner_user_id, statement_id, amount_rials, created_at) VALUES ($1, $2, $3, $4)`, ownerID, id, credit, now); err != nil {
			return old, final, err
		}
		lines = append(lines, aiStatementLine{aiLine: aiLine{kind: "adjustment", key: aiTrialCreditLine, amount: new(big.Rat).SetInt64(-credit)}, cost: "0"})
	}
	if err := freezeAiLines(ctx, tx, id, lines); err != nil {
		return old, final, err
	}
	var number int64
	var name string
	if err := tx.QueryRow(ctx, `
		UPDATE ai_statements SET status = $3, number = nextval('ai_statement_number_seq'), owner_full_name = `+aiOwnerNameSQL+`,
			owner_username = coalesce(nullif(`+aiOwnerUsernameSQL+`, ''), owner_username), charges_rials = $4::numeric, adjustments_rials = $5::numeric,
			provider_cost_rials = $6::numeric, trial_credit_rials = $7, total_due_rials = $8, carried_to_next_rials = $9, unused_credit_rials = $10,
			exact_lines = $11::bigint, estimated_lines = $12::bigint, pending_lines = $13::bigint, held_lines = $14::bigint, failed_lines = $15::bigint,
			finalized_with_estimates = $16, finalized_at = $17, finalized_by = $18, updated_at = $17
		WHERE id = $2 RETURNING number, owner_full_name`, ownerID, id, status, charges, adjustments, cost, credit, total, carried, unused,
		counts[0], counts[1], counts[2], counts[3], counts[4], estimates, now, adminSessionFrom(ctx).AdminID).Scan(&number, &name); err != nil {
		return old, final, err
	}
	if moved := carried - unused; moved != 0 {
		_, next, err := nextAiStatement(ctx, tx, ownerID, month, now)
		if err != nil {
			return old, final, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ai_ledger (owner_user_id, period_start, entry_type, charge_rials, from_period_start, from_statement_id, occurred_at, created_at)
			VALUES ($1, $2, 'carry_over', $3, $4, $5, $6, $6)`, ownerID, next, moved, month, id, now); err != nil {
			return old, final, err
		}
	}
	final = aiStatementAudit{OwnerID: old.OwnerID, OwnerName: name, Month: old.Month, Status: status, Number: number, TotalDue: &total,
		Carried: carried, UnusedCredit: unused, TrialCredit: credit, WithEstimates: estimates}
	return old, final, nil
}

// freezeAiLines stores the lines of a statement for good.
func freezeAiLines(ctx context.Context, tx pgx.Tx, id pgtype.UUID, lines []aiStatementLine) error {
	var numbers, calls []int64
	var kinds, keys, labels, costs, amounts []string
	var groups []pgtype.UUID
	var months []pgtype.Timestamptz
	for i, l := range lines {
		numbers, kinds, groups, keys, labels = append(numbers, int64(i+1)), append(kinds, l.kind), append(groups, l.groupID), append(keys, l.key), append(labels, l.label)
		months, calls, costs, amounts = append(months, l.from), append(calls, l.calls), append(costs, l.cost), append(amounts, l.amount.FloatString(6))
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO ai_statement_items (statement_id, line_no, kind, group_id, group_key, label, from_period_start, calls, provider_cost_rials, charge_rials)
		SELECT $1, line_no, kind, group_id, group_key, label, from_period_start, calls, cost::numeric, amount::numeric
		FROM unnest($2::bigint[], $3::text[], $4::uuid[], $5::text[], $6::text[], $7::timestamptz[], $8::bigint[], $9::text[], $10::text[])
			AS l (line_no, kind, group_id, group_key, label, from_period_start, calls, cost, amount)`,
		id, numbers, kinds, groups, keys, labels, months, calls, costs, amounts)
	return err
}

func (s *AdminService) MarkAiStatementPaid(ctx context.Context, req *dentalv1.MarkAiStatementPaidRequest) (*dentalv1.MarkAiStatementPaidResponse, error) {
	reference := strings.TrimSpace(req.GetReference())
	if req.GetPaidAt().CheckValid() != nil || reference == "" {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	paidAt := req.GetPaidAt().AsTime()
	statement, err := s.changeAiStatement(ctx, req.GetId(), req.GetReason(), "mark_paid",
		func(tx pgx.Tx, id pgtype.UUID, now time.Time) (after pgtype.UUID, old, paid aiStatementAudit, err error) {
			head, old, err := lockAiStatement(ctx, tx, id)
			switch {
			case err != nil:
				return id, old, paid, err
			case head.status == "paid":
				return id, old, paid, fail(connect.CodeFailedPrecondition, reasonAiStatementPaid)
			case head.status != "finalized":
				return id, old, paid, fail(connect.CodeFailedPrecondition, reasonAiStatementNotFinalized)
			case req.GetAmountRials() != head.total:
				return id, old, paid, fail(connect.CodeInvalidArgument, reasonAiAmountMismatch)
			case paidAt.After(now.Add(time.Minute)) || paidAt.Before(head.month):
				return id, old, paid, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
			}
			paid = old
			paid.Status, paid.Reference, paid.PaidAt = "paid", reference, paidAt.Format(time.RFC3339)
			_, err = tx.Exec(ctx, `
				UPDATE ai_statements SET status = 'paid', paid_amount_rials = $2, paid_at = $3, payment_reference = $4, paid_by = $5, updated_at = $6 WHERE id = $1`,
				id, head.total, paidAt, reference, adminSessionFrom(ctx).AdminID, now)
			if err == nil {
				err = creditAiBalance(ctx, tx, head.ownerID, pgtype.UUID{}, head.total, now)
			}
			return id, old, paid, err
		})
	if err != nil {
		return nil, err
	}
	return &dentalv1.MarkAiStatementPaidResponse{Statement: statement}, nil
}

func (s *AdminService) VoidAiStatement(ctx context.Context, req *dentalv1.VoidAiStatementRequest) (*dentalv1.VoidAiStatementResponse, error) {
	statement, err := s.changeAiStatement(ctx, req.GetId(), req.GetReason(), "void",
		func(tx pgx.Tx, id pgtype.UUID, now time.Time) (after pgtype.UUID, old, void aiStatementAudit, err error) {
			head, old, err := lockAiStatement(ctx, tx, id)
			switch {
			case err != nil:
				return id, old, void, err
			case head.status == "paid":
				return id, old, void, fail(connect.CodeFailedPrecondition, reasonAiStatementPaid)
			case head.status != "finalized":
				return id, old, void, fail(connect.CodeFailedPrecondition, reasonAiStatementNotFinalized)
			}
			// A replacement would give the credit that was left over a second time.
			var carried bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_ledger WHERE entry_type = 'carry_over' AND from_statement_id = $1)`, id).Scan(&carried); err != nil {
				return id, old, void, err
			}
			if carried {
				return id, old, void, fail(connect.CodeFailedPrecondition, reasonAiStatementCreditCarried)
			}
			void = old
			void.Status = "void"
			_, err = tx.Exec(ctx, `UPDATE ai_statements SET status = 'void', void_reason = $2, voided_at = $3, voided_by = $4, updated_at = $3 WHERE id = $1`,
				id, strings.TrimSpace(req.GetReason()), now, adminSessionFrom(ctx).AdminID)
			return id, old, void, err
		})
	if err != nil {
		return nil, err
	}
	return &dentalv1.VoidAiStatementResponse{Statement: statement}, nil
}

// ReplaceAiStatement opens the month of a void statement again: the replacement has the same
// entries, and is finalized like any other.
func (s *AdminService) ReplaceAiStatement(ctx context.Context, req *dentalv1.ReplaceAiStatementRequest) (*dentalv1.ReplaceAiStatementResponse, error) {
	statement, err := s.changeAiStatement(ctx, req.GetVoidedId(), req.GetReason(), "replace",
		func(tx pgx.Tx, id pgtype.UUID, now time.Time) (after pgtype.UUID, old, next aiStatementAudit, err error) {
			head, old, err := lockAiStatement(ctx, tx, id)
			if err != nil {
				return id, old, next, err
			}
			if head.status != "void" {
				return id, old, next, fail(connect.CodeFailedPrecondition, reasonAiStatementNotVoided)
			}
			err = tx.QueryRow(ctx, `
				INSERT INTO ai_statements (owner_user_id, owner_full_name, owner_username, jalali_year, jalali_month, period_start, period_end, status,
					replaces_statement_id, created_at, updated_at)
				SELECT owner_user_id, owner_full_name, owner_username, jalali_year, jalali_month, period_start, period_end, 'provisional', id, $2, $2
				FROM ai_statements WHERE id = $1
				ON CONFLICT (replaces_statement_id) DO NOTHING RETURNING id`, id, now).Scan(&after)
			if errors.Is(err, pgx.ErrNoRows) {
				return id, old, next, fail(connect.CodeAlreadyExists, reasonAiStatementReplaced)
			}
			next = aiStatementAudit{OwnerID: old.OwnerID, OwnerName: old.OwnerName, Month: old.Month, Status: "provisional", Replaces: id.String()}
			return after, old, next, err
		})
	if err != nil {
		return nil, err
	}
	return &dentalv1.ReplaceAiStatementResponse{Statement: statement}, nil
}
