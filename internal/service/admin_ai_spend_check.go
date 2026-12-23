package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// The spend checks for administrators. How a check works: ai_spend_check.go.

func (s *AdminService) GetAiSpendCheck(ctx context.Context, _ *dentalv1.GetAiSpendCheckRequest) (*dentalv1.GetAiSpendCheckResponse, error) {
	res := &dentalv1.GetAiSpendCheckResponse{}
	for _, part := range []struct {
		where string
		out   **dentalv1.AiSpendCheck
	}{{"", &res.Latest}, {" WHERE outcome = 'tripped'", &res.LastTrip}} {
		checks, err := spendChecks(ctx, s.d.DB, part.where+` ORDER BY checked_at DESC, id DESC LIMIT 1`)
		if err != nil {
			return nil, internal(err)
		}
		if len(checks) > 0 {
			*part.out = checks[0]
		}
	}
	next, err := s.d.nextSpendCheck(ctx, s.d.DB)
	if err != nil {
		return nil, internal(err)
	}
	res.NextRunAt = optionalTimestamp(next)
	return res, nil
}

// aiSpendCheckRun is a check as in the audit.
type aiSpendCheckRun struct {
	SpendCheckID string `json:"spend_check_id"`
}

// RunAiSpendCheck answers when the check is over: seconds, or minutes after a long pause. A
// provider that does not answer is a check too, with the outcome "failed".
func (s *AdminService) RunAiSpendCheck(ctx context.Context, req *dentalv1.RunAiSpendCheckRequest) (*dentalv1.RunAiSpendCheckResponse, error) {
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	id, err := s.d.checkSpend(ctx, adminSessionFrom(ctx).AdminID, func(tx pgx.Tx, id pgtype.UUID, now time.Time) error {
		return s.auditAI(ctx, tx, now, aiAudit{action: "run", objectType: "spend_check", objectID: id.String(), new: aiSpendCheckRun{SpendCheckID: id.String()}, reason: reason})
	})
	switch failed, _ := errors.AsType[*provider.Error](err); {
	case errors.Is(err, provider.ErrNotConfigured):
		return nil, fail(connect.CodeFailedPrecondition, reasonAiProviderNotConfigured)
	case errors.Is(err, provider.ErrDisabled):
		return nil, fail(connect.CodeFailedPrecondition, reasonAiDisabled)
	case errors.Is(err, errTaskBusy): // it uses the requests of this minute
		return nil, fail(connect.CodeResourceExhausted, reasonAiRateLimited)
	case failed != nil: // only when the administrator left
		return nil, fail(connect.CodeUnavailable, reasonAiUnavailable)
	case err != nil:
		return nil, internal(err)
	}
	checks, err := spendChecks(ctx, s.d.DB, ` WHERE id = $1`, id)
	if err != nil {
		return nil, internal(err)
	}
	if len(checks) == 0 {
		return nil, internal(errors.New("the spend check that was just stored is not there"))
	}
	return &dentalv1.RunAiSpendCheckResponse{Check: checks[0]}, nil
}

var spendCheckOutcomes = map[string]dentalv1.AiSpendCheckOutcome{
	"ok":      dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_OK,
	"alert":   dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_ALERT,
	"tripped": dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_TRIPPED,
	"failed":  dentalv1.AiSpendCheckOutcome_AI_SPEND_CHECK_OUTCOME_FAILED,
}

func (s *AdminService) ListAiSpendChecks(ctx context.Context, req *dentalv1.ListAiSpendChecksRequest) (*dentalv1.ListAiSpendChecksResponse, error) {
	outcome := "" // all
	for name, value := range spendCheckOutcomes {
		if value == req.GetOutcome() {
			outcome = name
		}
	}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM ai_spend_checks WHERE $1 IN ('', outcome)`, outcome).Scan(&total); err != nil {
		return nil, internal(err)
	}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	checks, err := spendChecks(ctx, s.d.DB, ` WHERE $1 IN ('', outcome) ORDER BY checked_at DESC, id DESC LIMIT $2 OFFSET $3`, outcome, limit, offset)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ListAiSpendChecksResponse{Checks: checks, TotalCount: uint32(total)}, nil
}

var spendCheckAlerts = map[string]dentalv1.AiAlertKind{
	"balance_low":         dentalv1.AiAlertKind_AI_ALERT_KIND_BALANCE_LOW,
	"spend_unexplained":   dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_UNEXPLAINED,
	"foreign_transaction": dentalv1.AiAlertKind_AI_ALERT_KIND_FOREIGN_TRANSACTION,
	"list_failed":         dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_LIST_FAILED,
	"list_capped":         dentalv1.AiAlertKind_AI_ALERT_KIND_SPEND_LIST_CAPPED,
	"kill_switch_tripped": dentalv1.AiAlertKind_AI_ALERT_KIND_KILL_SWITCH_TRIPPED,
}

var spendCheckTripReasons = map[string]dentalv1.AiTripReason{
	"window":  dentalv1.AiTripReason_AI_TRIP_REASON_UNEXPLAINED,
	"day":     dentalv1.AiTripReason_AI_TRIP_REASON_UNEXPLAINED_24H,
	"blocked": dentalv1.AiTripReason_AI_TRIP_REASON_CHECKS_BLOCKED,
}

var spendCheckActors = map[string]dentalv1.AiSwitchActor{
	"admin":  dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_ADMIN,
	"system": dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_SYSTEM,
}

// spendChecks returns the checks that rest (WHERE, ORDER BY, LIMIT) selects.
func spendChecks(ctx context.Context, q querier, rest string, args ...any) ([]*dentalv1.AiSpendCheck, error) {
	rows, err := q.Query(ctx, `
		SELECT id, checked_at, window_from, window_to, outcome, run_by, coalesce(trim_scale(balance_rials)::text, ''), coalesce(trim_scale(balance_usd)::text, ''),
			coalesce(trim_scale(balance_drop_rials)::text, ''), coalesce(trim_scale(recorded_cost_rials)::text, ''), foreign_transactions::bigint,
			trim_scale(foreign_cost_rials)::text, trim_scale(unexplained_rials)::text, trim_scale(unexplained_24h_rials)::text, margin_rials, balance_floor_rials,
			trip_rials, coalesce(trip_reason, ''), coalesce(error_category, ''), coalesce(list_error, ''), alerts
		FROM ai_spend_checks`+rest, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiSpendCheck, error) {
		c := &dentalv1.AiSpendCheck{}
		var id pgtype.UUID
		var at time.Time
		var from, to pgtype.Timestamptz
		var outcome, runBy, tripReason string
		var foreign int64
		var alerts []string
		err := row.Scan(&id, &at, &from, &to, &outcome, &runBy, &c.BalanceRialsDec, &c.BalanceUsdDec, &c.BalanceDropRialsDec, &c.RecordedCostRialsDec, &foreign,
			&c.ForeignCostRialsDec, &c.UnexplainedRialsDec, &c.Unexplained_24HRialsDec, &c.MarginRials, &c.BalanceFloorRials, &c.TripRials, &tripReason,
			&c.ErrorCategory, &c.ListErrorCategory, &alerts)
		c.Id, c.CheckedAt, c.WindowFrom, c.WindowTo = uuidBytes(id), timestamppb.New(at), optionalTimestamp(from), optionalTimestamp(to)
		c.Outcome, c.RunBy, c.TripReason, c.ForeignTransactions = spendCheckOutcomes[outcome], spendCheckActors[runBy], spendCheckTripReasons[tripReason], uint32(foreign)
		for _, name := range alerts {
			c.Alerts = append(c.Alerts, spendCheckAlerts[name])
		}
		return c, err
	})
}
