package service

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
)

// maxClockDifference is how far the clocks of the server and the database may be apart (C-4):
// more would close a month at the wrong time.
const maxClockDifference = time.Minute

// clocksAgree compares the computer's clock with the database's.
func (d *Deps) clocksAgree(ctx context.Context, q querier) (bool, error) {
	system := time.Now
	if d.SystemTime != nil {
		system = d.SystemTime
	}
	var agree bool
	err := q.QueryRow(ctx, `SELECT abs(extract(epoch FROM clock_timestamp() - $1::timestamptz)) <= $2::bigint`, system(), int64(maxClockDifference/time.Second)).Scan(&agree)
	return agree, err
}

// GetAiDashboard shows one month, and what needs an administrator's attention now.
func (s *AdminService) GetAiDashboard(ctx context.Context, req *dentalv1.GetAiDashboardRequest) (*dentalv1.GetAiDashboardResponse, error) {
	filter, ok := aiUsageFilterFrom(&dentalv1.AiUsageFilter{Month: req.GetMonth()})
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.GetAiDashboardResponse{}
	var err error
	if res.Totals, err = aiUsageTotals(ctx, s.d.DB, filter.where, filter.args...); err != nil {
		return nil, internal(err)
	}
	if res.CostStatuses, err = s.aiCostStatusCounts(ctx, filter); err != nil {
		return nil, internal(err)
	}
	if res.TopOwners, res.OwnersNearBudget, err = s.aiOwnerTotals(ctx, filter); err != nil {
		return nil, internal(err)
	}
	// Not of the chosen month: the oldest one waiting.
	var oldest pgtype.Timestamptz
	if err := s.d.DB.QueryRow(ctx, `
		SELECT (SELECT min(c.created_at) FROM ai_cost_queue q JOIN ai_provider_calls c ON c.id = q.provider_call_id), ai_enabled FROM ai_settings`).
		Scan(&oldest, &res.AiEnabled); err != nil {
		return nil, internal(err)
	}
	res.OldestPendingAt = optionalTimestamp(oldest)
	if res.Alerts, err = s.aiAlerts(ctx, filter); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) aiCostStatusCounts(ctx context.Context, filter *aiUsageFilter) ([]*dentalv1.AiCostStatusCount, error) {
	rows, err := s.d.DB.Query(ctx, `SELECT c.cost_status, count(*)`+aiUsageFrom+filter.where+` GROUP BY c.cost_status`, filter.args...)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	var name string
	var n int64
	if _, err := pgx.ForEachRow(rows, []any{&name, &n}, func() error { counts[name] = n; return nil }); err != nil {
		return nil, err
	}
	var res []*dentalv1.AiCostStatusCount
	for _, status := range aiCostStatuses {
		res = append(res, &dentalv1.AiCostStatusCount{Status: status.status, Calls: uint32(counts[status.name])})
	}
	return res, nil
}

const topAiOwners = 10

// aiOwnerTotals returns the owners with the highest charges, and those that used the warning
// percentage of their budget or more, the highest first. The budgets are today's.
func (s *AdminService) aiOwnerTotals(ctx context.Context, filter *aiUsageFilter) (top, nearBudget []*dentalv1.AiOwnerTotal, err error) {
	var warnAt int64
	if err := s.d.DB.QueryRow(ctx, `SELECT budget_warn_percent::bigint FROM ai_settings`).Scan(&warnAt); err != nil {
		return nil, nil, err
	}
	rows, err := s.d.DB.Query(ctx, `
		SELECT c.owner_user_id, (array_agg(t.owner_name ORDER BY c.created_at DESC, c.id DESC))[1], trim_scale(sum(c.charge_rials))::text,
			(SELECT b.budget_rials FROM ai_owner_budgets b WHERE b.owner_user_id = c.owner_user_id)`+aiSplitColumns("charge_rials")+
		aiUsageFrom+filter.where+` GROUP BY c.owner_user_id ORDER BY sum(c.charge_rials) DESC, c.owner_user_id`, filter.args...)
	if err != nil {
		return nil, nil, err
	}
	owners, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiOwnerTotal, error) {
		owner := &dentalv1.AiOwnerTotal{ChargeSplit: &dentalv1.AiAmountSplit{}}
		var id pgtype.UUID
		var budget *int64 // nil: no budget is set, or the owner was deleted
		if err := row.Scan(append([]any{&id, &owner.OwnerName, &owner.ChargeRialsDec, &budget}, aiSplitFields(owner.ChargeSplit)...)...); err != nil {
			return nil, err
		}
		owner.OwnerId = uuidBytes(id)
		if budget != nil {
			owner.BudgetUsedPercent = aiPercentOf(owner.ChargeRialsDec, *budget)
		}
		return owner, nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, owner := range owners {
		if int64(owner.GetBudgetUsedPercent()) >= warnAt {
			nearBudget = append(nearBudget, owner)
		}
	}
	slices.SortStableFunc(nearBudget, func(a, b *dentalv1.AiOwnerTotal) int {
		return int(b.GetBudgetUsedPercent()) - int(a.GetBudgetUsedPercent())
	})
	return owners[:min(len(owners), topAiOwners)], nearBudget, nil
}

// aiAlerts is what needs attention now. Only the costs that were given up are of the filter's
// month: nothing can be done about them any more. Money that is missing is shown for a week, so
// that a weekend does not hide it; the other alerts of the spend check are those of the last one.
func (s *AdminService) aiAlerts(ctx context.Context, filter *aiUsageFilter) ([]*dentalv1.AiAlert, error) {
	now := s.d.Now()
	var alerts []*dentalv1.AiAlert
	// Each query returns how many there are and since when; 0: no alert.
	for _, check := range []struct {
		kind dentalv1.AiAlertKind
		sql  string
		args []any
	}{
		// Calls are refused before the cap is passed, so the turns that were refused show it too.
		{dentalv1.AiAlertKind_AI_ALERT_KIND_DAILY_CAP_REACHED, `
			SELECT count(*), min(since) FROM (
				SELECT d.updated_at AS since FROM ai_daily_spend d, ai_settings s
				WHERE d.day = $1::date AND d.cost_rials + d.reserved_cost_rials >= s.daily_cost_cap_rials
				UNION ALL
				SELECT created_at FROM ai_turns WHERE failure_reason = 'ai_daily_cap_reached' AND created_at >= $2) x`,
			[]any{billingDay(now), tehranMidnight(now)}},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_PENDING_OVER_1H, `
			SELECT count(*), min(c.created_at) FROM ai_cost_queue q JOIN ai_provider_calls c ON c.id = q.provider_call_id
			WHERE c.created_at < $1`, []any{now.Add(-time.Hour)}},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_RECONCILIATION_FAILED,
			`SELECT count(*), min(c.created_at)` + aiUsageFrom + ` AND c.cost_status = 'failed'` + filter.where, filter.args},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_COST_HELD,
			`SELECT count(*), min(created_at) FROM ai_provider_calls WHERE cost_status = 'held'`, nil},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_PROVIDER_ERROR,
			`SELECT count(*), min(last_check_at) FROM ai_providers WHERE enabled AND last_check_status = 'connection_error'`, nil},
		// A rate that was never set is one of the missing settings (SETUP_INCOMPLETE below).
		{dentalv1.AiAlertKind_AI_ALERT_KIND_RATE_NOT_SET_THIS_MONTH, `
			SELECT count(*), max(valid_from) FROM (SELECT max(valid_from) AS valid_from FROM ai_exchange_rates WHERE valid_from <= $1) r
			WHERE valid_from < $2`, []any{now, billingMonth(now)}},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_KILL_SWITCH_TRIPPED,
			`SELECT count(*), min(ai_switched_at) FROM ai_settings WHERE NOT ai_enabled AND ai_switched_by = 'system'`, nil},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_BALANCE_LOW, `
			SELECT count(*), min(checked_at) FROM (SELECT checked_at, alerts FROM ai_spend_checks WHERE balance_rials IS NOT NULL ORDER BY checked_at DESC, id DESC LIMIT 1) k
			WHERE 'balance_low' = ANY (alerts)`, nil},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_UNEXPLAINED,
			`SELECT count(*), min(checked_at) FROM ai_spend_checks WHERE 'spend_unexplained' = ANY (alerts) AND checked_at >= $1`, []any{now.Add(-spendAlertAge)}},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_FOREIGN_TRANSACTION,
			`SELECT coalesce(sum(foreign_transactions), 0)::bigint, min(checked_at) FROM ai_spend_checks WHERE foreign_transactions > 0 AND checked_at >= $1`, []any{now.Add(-spendAlertAge)}},
		// While AI is off nothing is checked, so the last check says nothing about now.
		{dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_CHECK_FAILED, `
			SELECT CASE WHEN count(*) = 2 THEN 2 ELSE 0 END, min(checked_at) FROM (SELECT checked_at, error_category FROM ai_spend_checks, ai_settings
				WHERE ai_enabled AND checked_at >= coalesce(ai_switched_at, '-infinity') ORDER BY checked_at DESC, ai_spend_checks.id DESC LIMIT 2) k WHERE error_category IS NOT NULL`, nil},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_LIST_FAILED, lastSpendCheckSQL, []any{"list_failed"}},
		{dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_LIST_CAPPED, lastSpendCheckSQL, []any{"list_capped"}},
	} {
		var n int64
		var since pgtype.Timestamptz
		if err := s.d.DB.QueryRow(ctx, check.sql, check.args...).Scan(&n, &since); err != nil {
			return nil, err
		}
		if n > 0 {
			alerts = append(alerts, &dentalv1.AiAlert{Kind: check.kind, Count: uint32(n), Since: optionalTimestamp(since)})
		}
	}
	limits, err := aiLimitsMessage(ctx, s.d.DB, now)
	if err != nil {
		return nil, err
	}
	if n := len(limits.GetMissing()); n > 0 {
		alerts = append(alerts, &dentalv1.AiAlert{Kind: dentalv1.AiAlertKind_AI_ALERT_KIND_SETUP_INCOMPLETE, Count: uint32(n)})
	}
	agree, err := s.d.clocksAgree(ctx, s.d.DB)
	if err != nil {
		return nil, err
	}
	if !agree {
		alerts = append(alerts, &dentalv1.AiAlert{Kind: dentalv1.AiAlertKind_AI_ALERT_KIND_CLOCK_DIFFERENCE, Count: 1})
	}
	return alerts, nil
}

// How long money that is missing stays on the dashboard.
const spendAlertAge = 7 * 24 * time.Hour

const lastSpendCheckSQL = `
	SELECT count(*), min(checked_at) FROM (SELECT checked_at, alerts FROM ai_spend_checks, ai_settings
		WHERE ai_enabled AND checked_at >= coalesce(ai_switched_at, '-infinity') ORDER BY checked_at DESC, ai_spend_checks.id DESC LIMIT 1) k WHERE $1 = ANY (alerts)`

func tehranMidnight(t time.Time) time.Time {
	t = t.In(tehran)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, tehran)
}
