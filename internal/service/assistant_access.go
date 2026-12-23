package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/logging"
)

// aiStanding is everything that decides whether a clinic may use AI now.
type aiStanding struct {
	aiEnabled bool
	limits    aiLimitsRow
	// How long content and conversations live.
	stateIdle, stateMax, conversationIdle, conversationMax time.Duration

	ownerID      pgtype.UUID
	ownerEnabled bool
	ownerBudget  *int64 // nil: the default budget
	clinicOptIn  bool
	// The owner's subscriptions in force: exactly one is needed.
	subscriptions []pgtype.UUID
	maxClinics    int64
	// The clinic's place among the owner's clinics, the oldest first.
	clinicRank int64
	overdue    bool

	// The exchange rate and the pricing version in force; not valid: none.
	rateID, pricingID pgtype.UUID
	rate              string
	pricing           aiPricing
	// Charges of the month and cost of the day so far, with the worst case of every call
	// whose exact cost is not known.
	monthUsed, dayUsed string
}

func (s *aiStanding) budget() *int64 {
	if s.ownerBudget != nil {
		return s.ownerBudget
	}
	return s.limits.DefaultMonthlyBudgetRials
}

// refusal is why AI may not be used now, or "". turnSubscription is the subscription a
// running turn began with; not valid at its start.
func (s *aiStanding) refusal(turnSubscription pgtype.UUID) string {
	reached := func(used string, limit int64) bool { return rat(used).Cmp(new(big.Rat).SetInt64(limit)) >= 0 }
	switch {
	case !s.aiEnabled || !s.ownerEnabled || s.budget() == nil || len(aiMissing(s.limits, s.rateID.Valid, s.pricingID.Valid)) > 0:
		return reasonAiDisabled
	case !s.clinicOptIn:
		return reasonAiClinicNotEnabled
	case len(s.subscriptions) != 1 || (turnSubscription.Valid && turnSubscription != s.subscriptions[0]):
		return reasonAiNoSubscription
	case s.clinicRank > s.maxClinics:
		return reasonAiClinicNotCovered
	case s.overdue:
		return reasonAiPaymentOverdue
	case reached(s.monthUsed, *s.budget()):
		return reasonAiBudgetReached
	case reached(s.dayUsed, *s.limits.DailyCostCapRials):
		return reasonAiDailyCapReached
	}
	return ""
}

func aiTask(name string) dentalv1.AiTaskType {
	for _, t := range aiTasks {
		if t.name == name {
			return t.task
		}
	}
	return dentalv1.AiTaskType_AI_TASK_TYPE_UNSPECIFIED
}

func loadAiStanding(ctx context.Context, q querier, clinicID pgtype.UUID, now time.Time) (*aiStanding, error) {
	s := new(aiStanding)
	seconds := [4]int64{}
	if err := q.QueryRow(ctx, `
		SELECT ai_enabled, extract(epoch FROM turn_state_idle_ttl)::bigint, extract(epoch FROM turn_state_max_ttl)::bigint,
			extract(epoch FROM conversation_idle_ttl)::bigint, extract(epoch FROM conversation_max_age)::bigint, `+aiLimitsFields+`
		FROM ai_settings`).
		Scan(append([]any{&s.aiEnabled, &seconds[0], &seconds[1], &seconds[2], &seconds[3]}, s.limits.fields()...)...); err != nil {
		return nil, err
	}
	for i, target := range []*time.Duration{&s.stateIdle, &s.stateMax, &s.conversationIdle, &s.conversationMax} {
		*target = time.Duration(seconds[i]) * time.Second
	}

	// The opt-in counts only while the person who gave it owns the clinic.
	if err := q.QueryRow(ctx, `
		SELECT c.owner_id, coalesce(o.ai_enabled, false), o.monthly_budget_rials,
			coalesce(a.ai_enabled AND a.changed_by = c.owner_id, false),
			(SELECT count(*) FROM clinics x WHERE x.owner_id = c.owner_id AND (x.created_at, x.id) <= (c.created_at, c.id)),
			EXISTS (SELECT 1 FROM ai_statements st
				WHERE st.owner_user_id = c.owner_id AND st.status = 'finalized' AND st.total_due_rials > 0
				  AND st.finalized_at < $2::timestamptz - make_interval(days => $3::integer)
				  AND NOT EXISTS (SELECT 1 FROM ai_payment_block_lifts l WHERE l.statement_id = st.id)),
			coalesce((SELECT charge_rials + reserved_charge_rials FROM ai_owner_month_spend
				WHERE owner_user_id = c.owner_id AND period_start = $4), 0)::text,
			coalesce((SELECT cost_rials + reserved_cost_rials FROM ai_daily_spend WHERE day = $5::date), 0)::text
		FROM clinics c
		LEFT JOIN ai_owner_settings o ON o.owner_user_id = c.owner_id
		LEFT JOIN ai_clinic_settings a ON a.clinic_id = c.id
		WHERE c.id = $1`, clinicID, now, s.limits.OverdueDays, billingMonth(now), billingDay(now)).
		Scan(&s.ownerID, &s.ownerEnabled, &s.ownerBudget, &s.clinicOptIn, &s.clinicRank, &s.overdue, &s.monthUsed, &s.dayUsed); err != nil {
		return nil, err
	}

	rows, err := q.Query(ctx, `
		SELECT id, max_clinics FROM subscriptions
		WHERE user_id = $1 AND canceled_at IS NULL AND starts_at <= $2 AND ends_at > $2`, s.ownerID, now)
	if err != nil {
		return nil, err
	}
	var id pgtype.UUID
	if _, err := pgx.ForEachRow(rows, []any{&id, &s.maxClinics}, func() error {
		s.subscriptions = append(s.subscriptions, id)
		return nil
	}); err != nil {
		return nil, err
	}

	if err := q.QueryRow(ctx, `
		SELECT id, rials_per_usd::text FROM ai_exchange_rates WHERE valid_from <= $1 ORDER BY valid_from DESC LIMIT 1`, now).
		Scan(&s.rateID, &s.rate); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// The owner's own version, unless it says that the global one applies.
	if err := q.QueryRow(ctx, `
		SELECT id, mode, coalesce(markup_percent::text, ''), coalesce(multiplier::text, '') FROM (
			(SELECT * FROM ai_pricing_versions WHERE owner_user_id = $1 AND valid_from <= $2 ORDER BY version_no DESC LIMIT 1)
			UNION ALL
			(SELECT * FROM ai_pricing_versions WHERE owner_user_id IS NULL AND valid_from <= $2 ORDER BY version_no DESC LIMIT 1)) v
		WHERE mode <> 'inherit' ORDER BY owner_user_id NULLS LAST LIMIT 1`, s.ownerID, now).
		Scan(&s.pricingID, &s.pricing.mode, &s.pricing.markup, &s.pricing.multiplier); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return s, nil
}

// GetAssistantAccess tells everyone whether the assistant can be used, and only that: the
// owner's figures of the month stay 0 until statements are built, and there is no disclosure
// text to show before one is approved.
func (s *AssistantService) GetAssistantAccess(ctx context.Context, _ *dentalv1.GetAssistantAccessRequest) (*dentalv1.GetAssistantAccessResponse, error) {
	standing, err := loadAiStanding(ctx, s.d.DB, sessionFrom(ctx).ClinicID, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	reason := standing.refusal(pgtype.UUID{})
	return &dentalv1.GetAssistantAccessResponse{Available: reason == "", Reason: reason, ClinicEnabled: standing.clinicOptIn}, nil
}

// aiClinicSwitch is the clinic's opt-in as in the audit.
type aiClinicSwitch struct {
	ClinicName   string `json:"clinic_name"`
	AIEnabled    bool   `json:"ai_enabled"`
	VoiceEnabled bool   `json:"voice_enabled"`
}

// SetClinicAiEnabled lets the owner switch AI off for the clinic. Switching it on needs an
// approved disclosure text, and this build has none, so every version counts as outdated.
func (s *AssistantService) SetClinicAiEnabled(ctx context.Context, req *dentalv1.SetClinicAiEnabledRequest) (*dentalv1.SetClinicAiEnabledResponse, error) {
	ownerID, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetEnabled() {
		slog.Warn("AI not enabled for a clinic: this build has no approved disclosure text")
		return nil, refuse(reasonAiDisclosureOutdated)
	}
	clinicID, now := sessionFrom(ctx).ClinicID, s.d.Now()
	err = pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		old := aiClinicSwitch{}
		err := tx.QueryRow(ctx, `
			SELECT c.name, a.ai_enabled, a.voice_enabled FROM ai_clinic_settings a JOIN clinics c ON c.id = a.clinic_id
			WHERE a.clinic_id = $1 FOR UPDATE OF a`, clinicID).Scan(&old.ClinicName, &old.AIEnabled, &old.VoiceEnabled)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !old.AIEnabled) {
			return nil // already off
		}
		if err != nil {
			return err
		}
		return disableClinicAI(ctx, tx, clinicID, ownerID, old, now)
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SetClinicAiEnabledResponse{}, nil
}

// disableClinicAI switches AI, and with it voice, off for a clinic, and records that its owner did it.
func disableClinicAI(ctx context.Context, tx pgx.Tx, clinicID, ownerID pgtype.UUID, old aiClinicSwitch, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE ai_clinic_settings SET ai_enabled = false, changed_by = u.id, changed_by_name = left(u.full_name, 200), changed_at = $3,
			voice_enabled = false,
			voice_changed_by = CASE WHEN voice_enabled THEN u.id ELSE voice_changed_by END,
			voice_changed_by_name = CASE WHEN voice_enabled THEN left(u.full_name, 200) ELSE voice_changed_by_name END,
			voice_changed_at = CASE WHEN voice_enabled THEN $3 ELSE voice_changed_at END
		FROM users u WHERE ai_clinic_settings.clinic_id = $1 AND u.id = $2`, clinicID, ownerID, now); err != nil {
		return err
	}
	before, err := json.Marshal(old)
	if err != nil {
		return err
	}
	after, err := json.Marshal(aiClinicSwitch{ClinicName: old.ClinicName})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO ai_audit (occurred_at, actor_type, actor_id, actor_name, action, object_type, object_id, old_value, new_value)
		SELECT $1::timestamptz, 'owner', u.id, left(u.full_name, 200), 'disable', 'clinic', $3::text, $4::jsonb, $5::jsonb FROM users u WHERE u.id = $2`,
		now, ownerID, clinicID.String(), before, after)
	return err
}

// A step or call that is still running after this long was lost with the server that ran it:
// more than the longest step (110 s) and the time to store its outcome.
const lostAfter = 3 * time.Minute

// CleanAssistantTurns deletes the content of turns that are over and closes what a stopped
// server left behind, now and every minute until ctx is done. ready is asked first.
func CleanAssistantTurns(ctx context.Context, d *Deps, ready func() error) {
	defer logging.LogPanic("assistant clean-up")
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if ready() == nil {
			if err := cleanTurns(ctx, d.DB, d.Now()); err != nil && ctx.Err() == nil {
				slog.Error("assistant clean-up failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func cleanTurns(ctx context.Context, q querier, now time.Time) error {
	lost := now.Add(-lostAfter)
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM ai_turn_states WHERE expires_at <= $1`, []any{now}},
		// By the database's clock: a wrong server clock must not keep content.
		{`DELETE FROM ai_turn_states WHERE stored_at < now() - interval '60 minutes'`, nil},
		{`UPDATE ai_turns t SET status = 'expired', updated_at = $1, completed_at = $1, request_hmac = NULL
			WHERE status IN ('open', 'awaiting_tools') AND NOT EXISTS (SELECT 1 FROM ai_turn_states s WHERE s.turn_id = t.id)`, []any{now}},
		// The answer to a lost call may have been paid: its worst case counts.
		{`UPDATE ai_provider_calls c SET status = 'unknown_outcome', completed_at = $1, cost_status = 'estimated', rate_source = 'admin',
				est_cost_rials = c.reserved_cost_rials, cost_rials = c.reserved_cost_rials, charge_rials = 0,
				rials_per_usd = x.rials_per_usd, est_cost_usd = round(c.reserved_cost_rials / x.rials_per_usd, 12)
			FROM ai_exchange_rates x WHERE x.id = c.admin_rate_id AND c.status = 'in_flight' AND c.created_at < $2`, []any{now, lost}},
		{`WITH lost AS (
				UPDATE ai_turns SET status = 'failed', failure_reason = 'ai_unavailable', step = step + 1, updated_at = $1, completed_at = $1
				WHERE status = 'open' AND updated_at < $2 RETURNING id, step)
			UPDATE ai_turn_states s SET holds = 'failed', sealed = NULL, step = lost.step, updated_at = $1,
				expires_at = least($1::timestamptz + interval '10 minutes', s.hard_expires_at)
			FROM lost WHERE s.turn_id = lost.id AND s.holds = 'working'`, []any{now, lost}},
	} {
		if _, err := q.Exec(ctx, step.sql, step.args...); err != nil {
			return err
		}
	}
	return nil
}
