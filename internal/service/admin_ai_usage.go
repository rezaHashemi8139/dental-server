package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// What the provider calls cost and what the owners are charged for them. For administrators
// only: no message of this file is ever sent to a clinic. The dashboard: admin_ai_dashboard.go,
// the export: admin_ai_export.go.
//
// Every amount is added up in PostgreSQL (numeric) and passed on as text, never as a float.
// A call that is still running has no cost yet and is left out everywhere.

// aiCostStatuses are the values of ai_provider_calls.cost_status, in the order of AiAmountSplit.
var aiCostStatuses = []struct {
	status dentalv1.AiCostStatus
	name   string
}{
	{dentalv1.AiCostStatus_AI_COST_STATUS_EXACT, "exact"},
	{dentalv1.AiCostStatus_AI_COST_STATUS_ESTIMATED, "estimated"},
	{dentalv1.AiCostStatus_AI_COST_STATUS_PENDING, "pending"},
	{dentalv1.AiCostStatus_AI_COST_STATUS_FAILED, "failed"},
	{dentalv1.AiCostStatus_AI_COST_STATUS_HELD, "held"},
}

func aiCostStatus(name string) dentalv1.AiCostStatus {
	for _, s := range aiCostStatuses {
		if s.name == name {
			return s.status
		}
	}
	return dentalv1.AiCostStatus_AI_COST_STATUS_UNSPECIFIED
}

// aiTurnOutcomes are the values of ai_turns.status.
var aiTurnOutcomes = map[string]dentalv1.AiTurnOutcome{
	turnOpen:          dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_OPEN,
	turnAwaitingTools: dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_OPEN,
	turnCompleted:     dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_COMPLETED,
	turnFailed:        dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_FAILED,
	"cancelled":       dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_CANCELLED,
	"expired":         dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_EXPIRED,
}

// aiUsageFrom is what every query of this file selects from: the finished calls c with
// their turn t, model m and stored exact cost x (none until the provider's figures arrive).
// A call always has a turn and a model; LEFT, because then a query that asks for nothing of
// them does not read them.
const aiUsageFrom = `
	FROM ai_provider_calls c
	LEFT JOIN ai_turns t ON t.id = c.turn_id
	LEFT JOIN ai_models m ON m.id = c.model_id
	LEFT JOIN ai_provider_costs x ON x.provider_call_id = c.id
	WHERE c.status <> 'in_flight'`

// aiUsageFilter is AiUsageFilter as conditions to add to aiUsageFrom, with their arguments from $1.
type aiUsageFilter struct {
	where  string
	args   []any
	period string            // the month in a file name, or ""
	shown  map[string]string // for the audit
}

func (f *aiUsageFilter) add(name, condition string, value any, shown string) {
	f.args = append(f.args, value)
	f.where += fmt.Sprintf(" AND "+condition, len(f.args))
	f.shown[name] = shown
}

// aiUsageFilterFrom reads a filter. ok is false without a period, because such a report reads
// every call there ever was; for a month together with a range; and for a range that ends
// before it begins.
func aiUsageFilterFrom(in *dentalv1.AiUsageFilter) (f *aiUsageFilter, ok bool) {
	f = &aiUsageFilter{shown: map[string]string{}}
	from, to := in.GetFrom(), in.GetTo()
	if month := in.GetMonth(); month != nil {
		if from != nil || to != nil {
			return nil, false
		}
		start, end := persianMonthBounds(int(month.GetYear()), int(month.GetMonth()))
		f.period = fmt.Sprintf("%04d-%02d", month.GetYear(), month.GetMonth())
		f.add("month", "c.created_at >= $%d", start, f.period)
		f.add("month", "c.created_at < $%d", end, f.period)
	}
	if in.GetMonth() == nil && (from == nil || to == nil || !from.AsTime().Before(to.AsTime())) {
		return nil, false
	}
	for _, bound := range []struct {
		name, condition string
		at              *timestamppb.Timestamp
	}{{"from", "c.created_at >= $%d", from}, {"to", "c.created_at < $%d", to}} {
		if bound.at == nil {
			continue
		}
		if bound.at.CheckValid() != nil {
			return nil, false
		}
		f.add(bound.name, bound.condition, bound.at.AsTime(), bound.at.AsTime().Format(time.RFC3339))
	}
	for _, id := range []struct {
		name  string
		value []byte
	}{
		{"owner_user_id", in.GetOwnerId()}, {"subscription_id", in.GetSubscriptionId()}, {"clinic_id", in.GetClinicId()},
		{"installation_id", in.GetInstallationId()}, {"user_id", in.GetUserId()}, {"model_id", in.GetModelId()},
	} {
		if len(id.value) > 0 {
			f.add(id.name, "c."+id.name+" = $%d", optionalUUID(id.value), hex.EncodeToString(id.value))
		}
	}
	if key := in.GetProviderId(); key != "" {
		f.add("provider", "c.provider_key = $%d", key, key)
	}
	for _, t := range aiTasks {
		if t.task == in.GetTask() {
			f.add("task", "c.task_type = $%d", t.name, t.name)
		}
	}
	for _, s := range aiCostStatuses {
		if s.status == in.GetCostStatus() {
			f.add("cost_status", "c.cost_status = $%d", s.name, s.name)
		}
	}
	if in.GetTurnOutcome() != dentalv1.AiTurnOutcome_AI_TURN_OUTCOME_UNSPECIFIED {
		var names []string
		for name, outcome := range aiTurnOutcomes {
			if outcome == in.GetTurnOutcome() {
				names = append(names, name)
			}
		}
		f.add("turn_status", "t.status = ANY ($%d::text[])", names, strings.ToLower(strings.TrimPrefix(in.GetTurnOutcome().String(), "AI_TURN_OUTCOME_")))
	}
	return f, true
}

// ---- totals ----

// aiSplitColumns adds up column (cost_rials or charge_rials) of the calls c for each cost status.
func aiSplitColumns(column string) string {
	var b strings.Builder
	for _, s := range aiCostStatuses {
		fmt.Fprintf(&b, `, trim_scale(coalesce(sum(c.%s) FILTER (WHERE c.cost_status = '%s'), 0))::text`, column, s.name)
	}
	return b.String()
}

func aiSplitFields(s *dentalv1.AiAmountSplit) []any {
	return []any{&s.ExactRialsDec, &s.EstimatedRialsDec, &s.PendingRialsDec, &s.FailedRialsDec, &s.HeldRialsDec}
}

// aiTotalsColumns are scanned into aiTotals.fields.
var aiTotalsColumns = `count(DISTINCT c.turn_id), count(*), count(*) FILTER (WHERE c.cost_status = 'exact'),
	trim_scale(coalesce(sum(CASE WHEN c.cost_status = 'exact' THEN x.amount_usd ELSE c.est_cost_usd END), 0))::text,
	trim_scale(coalesce(sum(c.cost_rials), 0))::text, trim_scale(coalesce(sum(c.charge_rials), 0))::text,
	trim_scale(coalesce(sum(c.charge_rials - c.cost_rials), 0))::text` +
	aiSplitColumns("cost_rials") + aiSplitColumns("charge_rials")

type aiTotals struct {
	turns, calls, exact int64
	message             *dentalv1.AiUsageTotals
}

func newAiTotals() *aiTotals {
	return &aiTotals{message: &dentalv1.AiUsageTotals{ProviderCostSplit: &dentalv1.AiAmountSplit{}, ChargeSplit: &dentalv1.AiAmountSplit{}}}
}

func (t *aiTotals) fields() []any {
	m := t.message
	fields := []any{&t.turns, &t.calls, &t.exact, &m.ProviderCostUsdDec, &m.ProviderCostRialsDec, &m.ChargeRialsDec, &m.MarginRialsDec}
	return append(append(fields, aiSplitFields(m.ProviderCostSplit)...), aiSplitFields(m.ChargeSplit)...)
}

func (t *aiTotals) result() *dentalv1.AiUsageTotals {
	t.message.Turns, t.message.Calls, t.message.ExactCalls = uint32(t.turns), uint32(t.calls), uint32(t.exact)
	return t.message
}

// aiUsageTotals adds up the calls that where (after aiUsageFrom) selects.
func aiUsageTotals(ctx context.Context, q querier, where string, args ...any) (*dentalv1.AiUsageTotals, error) {
	totals := newAiTotals()
	if err := q.QueryRow(ctx, `SELECT `+aiTotalsColumns+aiUsageFrom+where, args...).Scan(totals.fields()...); err != nil {
		return nil, err
	}
	return totals.result(), nil
}

// ---- records ----

const aiRecordFields = `c.id, c.turn_id, c.created_at, c.completed_at, c.owner_user_id, t.owner_name, c.subscription_id, c.clinic_id, t.clinic_name,
	c.installation_id, c.user_id, t.user_name, t.client_role_id, c.provider_key, m.model_key, c.task_type, c.operation, c.attempt_no::bigint,
	c.status, coalesce(c.error_category, ''), coalesce(c.provider_request_id, ''), coalesce(c.input_tokens, 0)::bigint,
	coalesce(c.cached_input_tokens, 0)::bigint, coalesce(c.output_tokens, 0)::bigint, coalesce(c.reasoning_tokens, 0)::bigint,
	coalesce(c.total_tokens, 0)::bigint, ((coalesce(c.audio_ms, c.input_audio_ms, 0) + 999) / 1000)::bigint, coalesce(c.image_count, 0)::bigint,
	c.cost_status, trim_scale(c.est_cost_usd)::text,
	CASE WHEN c.cost_status = 'exact' THEN trim_scale(x.amount_usd)::text ELSE '' END,
	CASE WHEN c.cost_status = 'exact' THEN x.currency ELSE '' END,
	trim_scale(c.rials_per_usd)::text, c.rate_source, trim_scale(c.cost_rials)::text, trim_scale(c.charge_rials)::text,
	(SELECT p.version_no::bigint FROM ai_pricing_versions p WHERE p.id = c.pricing_version_id), c.client_request_id, c.routing`

var aiOperations = map[string]dentalv1.AiOperation{
	"decision":      dentalv1.AiOperation_AI_OPERATION_DECISION,
	"transcription": dentalv1.AiOperation_AI_OPERATION_TRANSCRIPTION,
	"chat":          dentalv1.AiOperation_AI_OPERATION_CHAT,
}

func aiRateSource(name string) dentalv1.AiRateSource {
	if name == "provider" {
		return dentalv1.AiRateSource_AI_RATE_SOURCE_PROVIDER
	}
	return dentalv1.AiRateSource_AI_RATE_SOURCE_ADMIN
}

// scanAiRecord reads a row of aiRecordFields. routing is the stored reason for the model.
func scanAiRecord(row pgx.CollectableRow) (r *dentalv1.AiUsageRecord, routing []byte, err error) {
	r = &dentalv1.AiUsageRecord{Tokens: &dentalv1.AiTokens{}}
	var id, turn, owner, subscription, clinic, installation, user, request pgtype.UUID
	var created, completed time.Time
	var task, operation, status, costStatus, rateSource string
	var attempt, audio, images, pricing int64
	var tokens [5]int64
	if err := row.Scan(&id, &turn, &created, &completed, &owner, &r.OwnerName, &subscription, &clinic, &r.ClinicName, &installation, &user,
		&r.UserName, &r.RoleId, &r.ProviderId, &r.ModelId, &task, &operation, &attempt, &status, &r.ErrorCategory, &r.ProviderRequestId,
		&tokens[0], &tokens[1], &tokens[2], &tokens[3], &tokens[4], &audio, &images, &costStatus, &r.EstimatedCostDec, &r.ExactCostDec,
		&r.ProviderCurrency, &r.ExchangeRateDec, &rateSource, &r.ProviderCostRialsDec, &r.ChargeRialsDec, &pricing, &request, &routing); err != nil {
		return nil, nil, err
	}
	r.Id, r.TurnId, r.OwnerId, r.SubscriptionId, r.ClinicId = uuidBytes(id), uuidBytes(turn), uuidBytes(owner), uuidBytes(subscription), uuidBytes(clinic)
	r.InstallationId, r.UserId, r.ClientRequestId = uuidBytes(installation), uuidBytes(user), uuidBytes(request)
	r.CreatedAt, r.CompletedAt = timestamppb.New(created), timestamppb.New(completed)
	r.Task, r.Operation, r.Attempt = aiTask(task), aiOperations[operation], uint32(attempt)
	r.Succeeded = status == "succeeded"
	if status == "unknown_outcome" {
		r.ErrorCategory = status
	}
	r.Tokens.Input, r.Tokens.CachedInput, r.Tokens.Output, r.Tokens.Reasoning, r.Tokens.Total =
		uint64(tokens[0]), uint64(tokens[1]), uint64(tokens[2]), uint64(tokens[3]), uint64(tokens[4])
	r.AudioSeconds, r.Images, r.PricingVersion = uint32(audio), uint32(images), uint32(pricing)
	r.CostStatus, r.ExchangeRateSource = aiCostStatus(costStatus), aiRateSource(rateSource)
	return r, routing, nil
}

// queryAiRecords returns the calls that rest (conditions, ORDER BY, LIMIT) selects, and the
// stored routing of each.
func queryAiRecords(ctx context.Context, q querier, rest string, args ...any) (records []*dentalv1.AiUsageRecord, routing [][]byte, err error) {
	rows, err := q.Query(ctx, `SELECT `+aiRecordFields+aiUsageFrom+rest, args...)
	if err != nil {
		return nil, nil, err
	}
	records, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiUsageRecord, error) {
		r, stored, err := scanAiRecord(row)
		routing = append(routing, stored)
		return r, err
	})
	if err != nil {
		return nil, nil, err
	}
	return records, routing, addAiHeldCosts(ctx, q, records)
}

var aiHoldReasons = map[string]dentalv1.AiHoldReason{
	"negative":          dentalv1.AiHoldReason_AI_HOLD_REASON_NEGATIVE,
	"over_estimate":     dentalv1.AiHoldReason_AI_HOLD_REASON_OVER_ESTIMATE,
	"rate_outside_band": dentalv1.AiHoldReason_AI_HOLD_REASON_RATE_OUTSIDE_BAND,
	"mixed_payment":     dentalv1.AiHoldReason_AI_HOLD_REASON_MIXED_PAYMENT,
	"no_unit":           dentalv1.AiHoldReason_AI_HOLD_REASON_NO_UNIT,
	"unknown_source":    dentalv1.AiHoldReason_AI_HOLD_REASON_UNKNOWN_SOURCE,
}

// addAiHeldCosts tells of each held record what accepting its cost would book.
func addAiHeldCosts(ctx context.Context, q querier, records []*dentalv1.AiUsageRecord) error {
	held := map[pgtype.UUID]*dentalv1.AiUsageRecord{}
	var ids []pgtype.UUID
	for _, r := range records {
		if r.GetCostStatus() == dentalv1.AiCostStatus_AI_COST_STATUS_HELD {
			id := optionalUUID(r.GetId())
			held[id], ids = r, append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT c.id, x.hold_reasons, x.cost_rials::text, trim_scale(x.rials_per_usd)::text, x.rate_source, trim_scale(a.rials_per_usd)::text, `+aiPricingFields+`
		FROM ai_provider_calls c
		JOIN ai_provider_costs x ON x.provider_call_id = c.id
		JOIN ai_exchange_rates a ON a.id = c.admin_rate_id
		JOIN ai_pricing_versions v ON v.id = c.pricing_version_id
		WHERE c.id = ANY ($1::uuid[])`, ids)
	if err != nil {
		return err
	}
	var id pgtype.UUID
	var reasons []string
	var cost, rate, source, adminRate string
	version := new(aiPricingVersion)
	_, err = pgx.ForEachRow(rows, append([]any{&id, &reasons, &cost, &rate, &source, &adminRate}, version.fields()...), func() error {
		r := held[id]
		h := &dentalv1.AiHeldCost{CostRialsDec: decimalText(rat(cost), 6), ExchangeRateDec: rate,
			ExchangeRateSource: aiRateSource(source), AdminRateDec: adminRate, CanAccept: true}
		for _, reason := range reasons {
			h.Reasons = append(h.Reasons, aiHoldReasons[reason])
			h.CanAccept = h.CanAccept && reason != "negative"
		}
		h.ChargeRialsDec = decimalText(version.pricing.exactCharge(rat(cost), r.GetSucceeded(), r.GetChargeRialsDec()), 6)
		r.Held = h
		return nil
	})
	return err
}

func (s *AdminService) ListAiUsage(ctx context.Context, req *dentalv1.ListAiUsageRequest) (*dentalv1.ListAiUsageResponse, error) {
	filter, ok := aiUsageFilterFrom(req.GetFilter())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	totals, err := aiUsageTotals(ctx, s.d.DB, filter.where, filter.args...)
	if err != nil {
		return nil, internal(err)
	}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	n := len(filter.args)
	items, _, err := queryAiRecords(ctx, s.d.DB, fmt.Sprintf(`%s ORDER BY c.created_at DESC, c.id DESC LIMIT $%d OFFSET $%d`, filter.where, n+1, n+2),
		append(filter.args, limit, offset)...)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ListAiUsageResponse{Items: items, TotalCount: totals.GetCalls(), Totals: totals}, nil
}

// aiDimensions are what GetAiUsageBreakdown groups by. The label is the name in the group's
// latest call, so what was deleted since still has one (AC-76). A subscription has no name:
// its label is its owner's.
var aiDimensions = map[dentalv1.AiUsageDimension]struct{ id, label string }{
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_OWNER:        {"c.owner_user_id", "t.owner_name"},
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_SUBSCRIPTION: {"c.subscription_id", "t.owner_name"},
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_CLINIC:       {"c.clinic_id", "t.clinic_name"},
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_INSTALLATION: {"c.installation_id", "t.installation_name"},
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_USER:         {"c.user_id", "t.user_name"},
	dentalv1.AiUsageDimension_AI_USAGE_DIMENSION_MODEL:        {"c.model_id", "m.model_key"},
}

func (s *AdminService) GetAiUsageBreakdown(ctx context.Context, req *dentalv1.GetAiUsageBreakdownRequest) (*dentalv1.GetAiUsageBreakdownResponse, error) {
	filter, okFilter := aiUsageFilterFrom(req.GetFilter())
	dimension, okDimension := aiDimensions[req.GetDimension()]
	if !okFilter || !okDimension {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.GetAiUsageBreakdownResponse{}
	var err error
	if res.Totals, err = aiUsageTotals(ctx, s.d.DB, filter.where, filter.args...); err != nil {
		return nil, internal(err)
	}
	rows, err := s.d.DB.Query(ctx, `SELECT `+dimension.id+`, (array_agg(`+dimension.label+` ORDER BY c.created_at DESC, c.id DESC))[1], `+aiTotalsColumns+
		aiUsageFrom+filter.where+` GROUP BY `+dimension.id+` ORDER BY sum(c.charge_rials) DESC, sum(c.cost_rials) DESC, `+dimension.id, filter.args...)
	if err != nil {
		return nil, internal(err)
	}
	if res.Groups, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiUsageGroup, error) {
		var id pgtype.UUID
		group, totals := &dentalv1.AiUsageGroup{}, newAiTotals()
		err := row.Scan(append([]any{&id, &group.Label}, totals.fields()...)...)
		group.Id, group.Totals = uuidBytes(id), totals.result()
		return group, err
	}); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) GetAiTurn(ctx context.Context, req *dentalv1.GetAiTurnRequest) (*dentalv1.GetAiTurnResponse, error) {
	id, ok := toUUID(req.GetTurnId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.GetAiTurnResponse{TurnId: uuidBytes(id)}
	var status string
	var steps, catalog int64
	err := s.d.DB.QueryRow(ctx, `SELECT status, failure_reason, step::bigint, client_role_id, tool_catalog_version FROM ai_turns WHERE id = $1`, id).
		Scan(&status, &res.FailureReason, &steps, &res.RoleId, &catalog)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonAiTurnNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	res.Outcome, res.Steps, res.ToolCatalogVersion = aiTurnOutcomes[status], uint32(steps), uint32(catalog)
	const ofTurn = ` AND c.turn_id = $1`
	if res.Totals, err = aiUsageTotals(ctx, s.d.DB, ofTurn, id); err != nil {
		return nil, internal(err)
	}
	var routing [][]byte
	if res.Calls, routing, err = queryAiRecords(ctx, s.d.DB, ofTurn+` ORDER BY c.attempt_no`, id); err != nil {
		return nil, internal(err)
	}
	for i, stored := range routing {
		var r aiRouting
		if err := json.Unmarshal(stored, &r); err != nil {
			return nil, internal(fmt.Errorf("routing of a call: %w", err))
		}
		res.Routing = append(res.Routing, &dentalv1.AiRoutingDecision{Stage: r.Stage, Candidates: uint32(r.Candidates),
			ChosenModelId: res.Calls[i].GetModelId(), EstimatedCostDec: decimalText(rat(r.EstimatedCostUSD), 12), ReasonCode: r.Reason, FallbackUsed: r.FallbackUsed})
	}
	return res, nil
}

// ---- an owner's month ----

// aiPercentOf is how much of a budget an amount uses, rounded down. Any amount is all of a budget of 0.
func aiPercentOf(amount string, budget int64) uint32 {
	used := rat(amount)
	if used.Sign() <= 0 {
		return 0
	}
	if budget <= 0 {
		return 100
	}
	percent := used.Mul(used, big.NewRat(100, budget))
	whole := new(big.Int).Quo(percent.Num(), percent.Denom())
	if !whole.IsInt64() || whole.Int64() > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(whole.Int64())
}

// wholeRials rounds an amount as PostgreSQL's round() does: a half away from zero. The database
// checks the totals of a statement with it.
func wholeRials(amount *big.Rat) int64 {
	text := amount.FloatString(0)
	whole, _ := strconv.ParseInt(text, 10, 64)
	return whole
}

// floorRials rounds down, below 0 too, so that nobody is shown more than there is.
func floorRials(amount *big.Rat) int64 {
	return new(big.Int).Div(amount.Num(), amount.Denom()).Int64()
}

// addAiOwnerMonth fills in what an owner used this month, his price, his credits and his balances.
func addAiOwnerMonth(ctx context.Context, q querier, owner *dentalv1.AiOwner, now time.Time) error {
	id := optionalUUID(owner.GetUserId())
	owner.MonthChargeSplit = &dentalv1.AiAmountSplit{}
	var charge string
	if err := q.QueryRow(ctx, `SELECT coalesce(sum(c.charge_rials), 0)::text`+aiSplitColumns("charge_rials")+`
		FROM ai_provider_calls c WHERE c.status <> 'in_flight' AND c.owner_user_id = $1 AND c.created_at >= $2 AND c.created_at <= $3`,
		id, billingMonth(now), now).Scan(append([]any{&charge}, aiSplitFields(owner.MonthChargeSplit)...)...); err != nil {
		return err
	}
	owner.MonthChargeRials = wholeRials(rat(charge))
	owner.BudgetUsedPercent = aiPercentOf(charge, owner.GetEffectiveBudgetRials())
	override, _, err := aiPricingOf(ctx, q, id, now)
	if err != nil {
		return err
	}
	if override.isPrice() {
		owner.PricingOverride = override.message()
	}
	if owner.Balances, owner.BalanceRials, err = ownerBalances(ctx, q, id); err != nil {
		return err
	}
	// overdue counts the statements that are unpaid for too long, lifted those an administrator let pass.
	var overdue, lifted int64
	if err := q.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE l.statement_id IS NULL), count(l.statement_id),
			coalesce((SELECT amount_rials FROM ai_trial_credits WHERE owner_user_id = $1), 0),
			coalesce((SELECT remaining_rials FROM ai_owner_trial_credits WHERE owner_user_id = $1), 0)
		FROM ai_statements s LEFT JOIN ai_payment_block_lifts l ON l.statement_id = s.id
		WHERE s.owner_user_id = $1 AND s.status = 'finalized' AND s.total_due_rials > 0
			AND s.finalized_at < $2::timestamptz - make_interval(days => (SELECT overdue_days::integer FROM ai_settings))`, id, now).
		Scan(&overdue, &lifted, &owner.TrialCreditGrantedRials, &owner.TrialCreditRemainingRials); err != nil {
		return err
	}
	owner.PaymentBlocked, owner.PaymentBlockLifted = overdue > 0, overdue == 0 && lifted > 0
	return nil
}
