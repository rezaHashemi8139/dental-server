package service

import (
	"context"
	"errors"
	"math/big"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// aiLimitsRow is what UpdateAiLimits changes of ai_settings, as in the audit. nil: not set yet.
type aiLimitsRow struct {
	DefaultMonthlyBudgetRials *int64 `json:"default_monthly_budget_rials"`
	DailyCostCapRials         *int64 `json:"daily_cost_cap_rials"`
	BudgetWarnPercent         int64  `json:"budget_warn_percent"`
	UserTurnsPerMinute        int64  `json:"user_turns_per_minute"`
	InstallationOpenTurns     int64  `json:"installation_open_turns"`
	TurnMaxProviderCalls      int64  `json:"turn_max_provider_calls"`
	TurnMaxToolCalls          int64  `json:"turn_max_tool_calls"`
	TurnMaxImages             int64  `json:"turn_max_images"`
	TurnMaxAudio              int64  `json:"turn_max_audio"`
	TurnMaxSeconds            int64  `json:"turn_max_seconds"`
	CallMaxOutputTokens       int64  `json:"call_max_output_tokens"`
	SpendAlarmMarginRials     *int64 `json:"spend_alarm_margin_rials"`
	BalanceFloorRials         *int64 `json:"balance_floor_rials"`
	UnexplainedSpendTripRials *int64 `json:"unexplained_spend_trip_rials"`
	SpendCheckIntervalMinutes int64  `json:"spend_check_interval_minutes"`
	ProviderRateBandPercent   int64  `json:"provider_rate_band_percent"`
	MinStatementRials         int64  `json:"min_statement_rials"`
	OverdueDays               int64  `json:"overdue_days"`
}

// aiLimitsFields are scanned into aiLimitsRow.fields.
const aiLimitsFields = `default_monthly_budget_rials, daily_cost_cap_rials, budget_warn_percent::bigint, user_turns_per_minute::bigint,
	installation_open_turns::bigint, turn_max_provider_calls::bigint, turn_max_tool_calls::bigint, turn_max_images::bigint,
	turn_max_audio::bigint, extract(epoch FROM turn_max_duration)::bigint, call_max_output_tokens::bigint, spend_alarm_margin_rials,
	balance_floor_rials, unexplained_spend_trip_rials, spend_check_interval_minutes::bigint, provider_rate_band_percent::bigint,
	min_statement_rials, overdue_days::bigint`

func (l *aiLimitsRow) fields() []any {
	return []any{&l.DefaultMonthlyBudgetRials, &l.DailyCostCapRials, &l.BudgetWarnPercent, &l.UserTurnsPerMinute,
		&l.InstallationOpenTurns, &l.TurnMaxProviderCalls, &l.TurnMaxToolCalls, &l.TurnMaxImages,
		&l.TurnMaxAudio, &l.TurnMaxSeconds, &l.CallMaxOutputTokens, &l.SpendAlarmMarginRials,
		&l.BalanceFloorRials, &l.UnexplainedSpendTripRials, &l.SpendCheckIntervalMinutes, &l.ProviderRateBandPercent,
		&l.MinStatementRials, &l.OverdueDays}
}

// aiLimitsFrom reads the limits of a request. A money value that is not sent keeps the one
// in stored; only the daily cap can be cleared, with 0. ok is false when a value is outside its range, the same as in the database.
func aiLimitsFrom(in *dentalv1.AiLimits, stored aiLimitsRow) (next aiLimitsRow, ok bool) {
	money := func(sent, stored *int64) *int64 {
		if sent == nil {
			return stored
		}
		return sent
	}
	limit := in.GetTurnTimeLimit()
	next = aiLimitsRow{
		DefaultMonthlyBudgetRials: money(in.DefaultMonthlyBudgetRials, stored.DefaultMonthlyBudgetRials),
		DailyCostCapRials:         money(in.DailyCostCapRials, stored.DailyCostCapRials),
		BudgetWarnPercent:         int64(in.GetBudgetWarningPercent()),
		UserTurnsPerMinute:        int64(in.GetTurnsPerMinutePerUser()),
		InstallationOpenTurns:     int64(in.GetConcurrentTurnsPerInstallation()),
		TurnMaxProviderCalls:      int64(in.GetMaxProviderCallsPerTurn()),
		TurnMaxToolCalls:          int64(in.GetMaxToolCallsPerTurn()),
		TurnMaxImages:             int64(in.GetMaxImagesPerTurn()),
		TurnMaxAudio:              int64(in.GetMaxAudioPerTurn()),
		TurnMaxSeconds:            limit.GetSeconds(),
		CallMaxOutputTokens:       int64(in.GetMaxOutputTokensPerCall()),
		SpendAlarmMarginRials:     money(in.SpendAlarmMarginRials, stored.SpendAlarmMarginRials),
		BalanceFloorRials:         money(in.BalanceFloorRials, stored.BalanceFloorRials),
		UnexplainedSpendTripRials: money(in.UnexplainedSpendTripRials, stored.UnexplainedSpendTripRials),
		SpendCheckIntervalMinutes: int64(in.GetSpendCheckIntervalMinutes()),
		ProviderRateBandPercent:   int64(in.GetProviderRateBandPercent()),
		MinStatementRials:         in.GetMinStatementRials(),
		OverdueDays:               int64(in.GetOverdueDays()),
	}
	if cap := next.DailyCostCapRials; cap != nil && *cap == 0 {
		next.DailyCostCapRials = nil // 0 removes it
	}
	within := func(value, low, high int64) bool { return low <= value && value <= high }
	atLeast := func(value *int64, low int64) bool { return value == nil || *value >= low }
	ok = atLeast(next.DefaultMonthlyBudgetRials, 0) && atLeast(next.DailyCostCapRials, 1) &&
		atLeast(next.SpendAlarmMarginRials, 0) && atLeast(next.BalanceFloorRials, 0) && atLeast(next.UnexplainedSpendTripRials, 1) &&
		within(next.BudgetWarnPercent, 1, 100) && within(next.UserTurnsPerMinute, 1, 600) && within(next.InstallationOpenTurns, 1, 50) &&
		within(next.TurnMaxProviderCalls, 1, 20) && within(next.TurnMaxToolCalls, 0, 50) && within(next.TurnMaxImages, 0, 4) &&
		within(next.TurnMaxAudio, 0, 1) && within(next.TurnMaxSeconds, 5, 110) && limit.GetNanos() == 0 &&
		within(next.CallMaxOutputTokens, 256, 32768) && within(next.SpendCheckIntervalMinutes, 5, 120) &&
		within(next.ProviderRateBandPercent, 1, 100) && next.MinStatementRials >= 0 && within(next.OverdueDays, 1, 365)
	return next, ok
}

// aiSwitch is the kill switch as stored.
type aiSwitch struct {
	enabled bool
	by      pgtype.Text // 'admin' or 'system'
	at      pgtype.Timestamptz
}

func aiLimitsMessage(ctx context.Context, q querier, now time.Time) (*dentalv1.AiLimits, error) {
	var l aiLimitsRow
	var sw aiSwitch
	var updatedAt time.Time
	var rateSet bool
	err := q.QueryRow(ctx, `
		SELECT ai_enabled, ai_switched_by, ai_switched_at, updated_at,
			EXISTS (SELECT 1 FROM ai_exchange_rates WHERE valid_from <= $1), `+aiLimitsFields+`
		FROM ai_settings`, now).
		Scan(append([]any{&sw.enabled, &sw.by, &sw.at, &updatedAt, &rateSet}, l.fields()...)...)
	if err != nil {
		return nil, err
	}
	global, err := aiPricingFor(ctx, q, pgtype.UUID{}, now)
	if err != nil {
		return nil, err
	}
	res := &dentalv1.AiLimits{
		AiEnabled: sw.enabled, DefaultMonthlyBudgetRials: l.DefaultMonthlyBudgetRials, BudgetWarningPercent: uint32(l.BudgetWarnPercent),
		DailyCostCapRials: l.DailyCostCapRials, TurnsPerMinutePerUser: uint32(l.UserTurnsPerMinute),
		ConcurrentTurnsPerInstallation: uint32(l.InstallationOpenTurns), MaxProviderCallsPerTurn: uint32(l.TurnMaxProviderCalls),
		MaxToolCallsPerTurn: uint32(l.TurnMaxToolCalls), MaxImagesPerTurn: uint32(l.TurnMaxImages), MaxAudioPerTurn: uint32(l.TurnMaxAudio),
		TurnTimeLimit:          durationpb.New(time.Duration(l.TurnMaxSeconds) * time.Second),
		MaxOutputTokensPerCall: uint32(l.CallMaxOutputTokens), OverdueDays: uint32(l.OverdueDays), UpdatedAt: timestamppb.New(updatedAt),
		SpendAlarmMarginRials: l.SpendAlarmMarginRials, BalanceFloorRials: l.BalanceFloorRials,
		UnexplainedSpendTripRials: l.UnexplainedSpendTripRials, SpendCheckIntervalMinutes: uint32(l.SpendCheckIntervalMinutes),
		ProviderRateBandPercent: uint32(l.ProviderRateBandPercent), MinStatementRials: l.MinStatementRials,
		Missing: aiMissing(l, rateSet, global != nil), AiSwitchedAt: optionalTimestamp(sw.at),
	}
	switch sw.by.String {
	case "admin":
		res.AiSwitchedBy = dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_ADMIN
	case "system":
		res.AiSwitchedBy = dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_SYSTEM
	}
	return res, nil
}

// aiMissing lists what must still be set before any turn is accepted (AC-30).
func aiMissing(l aiLimitsRow, rateSet, pricingSet bool) []dentalv1.AiSetupItem {
	var missing []dentalv1.AiSetupItem
	for _, item := range []struct {
		set  bool
		item dentalv1.AiSetupItem
	}{
		{rateSet, dentalv1.AiSetupItem_AI_SETUP_ITEM_EXCHANGE_RATE},
		{pricingSet, dentalv1.AiSetupItem_AI_SETUP_ITEM_PRICING_POLICY},
		{l.SpendAlarmMarginRials != nil && l.BalanceFloorRials != nil && l.UnexplainedSpendTripRials != nil,
			dentalv1.AiSetupItem_AI_SETUP_ITEM_SPEND_THRESHOLDS},
	} {
		if !item.set {
			missing = append(missing, item.item)
		}
	}
	return missing
}

func (s *AdminService) GetAiLimits(ctx context.Context, _ *dentalv1.GetAiLimitsRequest) (*dentalv1.GetAiLimitsResponse, error) {
	limits, err := aiLimitsMessage(ctx, s.d.DB, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.GetAiLimitsResponse{Limits: limits}, nil
}

// aiSwitchRow is the kill switch as in the audit.
type aiSwitchRow struct {
	AIEnabled   bool  `json:"ai_enabled"`
	KeyReplaced *bool `json:"key_replaced,omitempty"`
}

func (s *AdminService) SetAiEnabled(ctx context.Context, req *dentalv1.SetAiEnabledRequest) (*dentalv1.SetAiEnabledResponse, error) {
	res := &dentalv1.SetAiEnabledResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		var old aiSwitch
		if err := tx.QueryRow(ctx, `SELECT ai_enabled, ai_switched_by FROM ai_settings FOR UPDATE`).Scan(&old.enabled, &old.by); err != nil {
			return aiAudit{}, err
		}
		next := aiSwitchRow{AIEnabled: req.GetEnabled()}
		// Switched off by the spend check: the key may be in someone else's hands.
		if req.GetEnabled() && !old.enabled && old.by.String == "system" {
			if req.KeyReplaced == nil {
				return aiAudit{}, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
			}
			next.KeyReplaced = req.KeyReplaced
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ai_settings SET ai_enabled = $1, ai_switched_by = 'admin', ai_switched_by_id = $2, ai_switched_at = $3`,
			req.GetEnabled(), adminSessionFrom(ctx).AdminID, now); err != nil {
			return aiAudit{}, err
		}
		action := "disable"
		if req.GetEnabled() {
			action = "enable"
		}
		var err error
		res.Limits, err = aiLimitsMessage(ctx, tx, now)
		return aiAudit{action: action, objectType: "limits", objectID: "ai_enabled", old: aiSwitchRow{AIEnabled: old.enabled}, new: next}, err
	})
	// Also after an error: a commit whose answer was lost may still have happened.
	s.d.AIGate.Changed()
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *AdminService) UpdateAiLimits(ctx context.Context, req *dentalv1.UpdateAiLimitsRequest) (*dentalv1.UpdateAiLimitsResponse, error) {
	res := &dentalv1.UpdateAiLimitsResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		var old aiLimitsRow
		if err := tx.QueryRow(ctx, `SELECT `+aiLimitsFields+` FROM ai_settings FOR UPDATE`).Scan(old.fields()...); err != nil {
			return aiAudit{}, err
		}
		next, ok := aiLimitsFrom(req.GetLimits(), old)
		if !ok {
			return aiAudit{}, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ai_settings SET default_monthly_budget_rials = $1, daily_cost_cap_rials = $2, budget_warn_percent = $3,
				user_turns_per_minute = $4, installation_open_turns = $5, turn_max_provider_calls = $6, turn_max_tool_calls = $7,
				turn_max_images = $8, turn_max_audio = $9, turn_max_duration = $10::bigint * interval '1 second', call_max_output_tokens = $11,
				spend_alarm_margin_rials = $12, balance_floor_rials = $13, unexplained_spend_trip_rials = $14,
				spend_check_interval_minutes = $15, provider_rate_band_percent = $16, min_statement_rials = $17, overdue_days = $18,
				updated_at = $19, updated_by = $20`,
			append(next.fields(), now, adminSessionFrom(ctx).AdminID)...); err != nil {
			return aiAudit{}, err
		}
		var err error
		res.Limits, err = aiLimitsMessage(ctx, tx, now)
		return aiAudit{action: "update", objectType: "limits", objectID: "limits", old: old, new: next}, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// aiRateRow is an exchange rate as in the audit.
type aiRateRow struct {
	RialsPerUSD string `json:"rials_per_usd"`
}

func (s *AdminService) SetAiExchangeRate(ctx context.Context, req *dentalv1.SetAiExchangeRateRequest) (*dentalv1.SetAiExchangeRateResponse, error) {
	// The pattern of the request already keeps it within numeric(20,6).
	if rate, ok := new(big.Rat).SetString(req.GetUsdToRialDec()); !ok || rate.Sign() <= 0 {
		return nil, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
	}
	res := &dentalv1.SetAiExchangeRateResponse{Rate: &dentalv1.AiExchangeRate{}}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		record := aiAudit{action: "set", objectType: "exchange_rate"}
		var old string
		err := tx.QueryRow(ctx, `SELECT trim_scale(rials_per_usd)::text FROM ai_exchange_rates ORDER BY valid_from DESC LIMIT 1`).Scan(&old)
		if err == nil {
			record.old = aiRateRow{RialsPerUSD: old}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, err
		}
		var id pgtype.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO ai_exchange_rates (valid_from, rials_per_usd, created_by, created_by_name)
			VALUES ($1, $2::text::numeric, $3, coalesce((SELECT full_name FROM admins WHERE id = $3), ''))
			RETURNING id, trim_scale(rials_per_usd)::text, created_by_name`, now, req.GetUsdToRialDec(), adminSessionFrom(ctx).AdminID).
			Scan(&id, &res.Rate.UsdToRialDec, &res.Rate.SetByName); err != nil {
			return aiAudit{}, err
		}
		res.Rate.ValidFrom = timestamppb.New(now)
		record.objectID, record.new = id.String(), aiRateRow{RialsPerUSD: res.Rate.UsdToRialDec}
		return record, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ---- owners ----

// aiOwnerRow is what an administrator can change for an owner, as in the audit.
type aiOwnerRow struct {
	Name               string `json:"name"`
	AIEnabled          bool   `json:"ai_enabled"`
	MonthlyBudgetRials *int64 `json:"monthly_budget_rials"` // nil: the default budget
}

// aiOwnerMessage is the owner's switch, budget, month to date, price and balances, and the clinics' opt-ins.
func (d *Deps) aiOwnerMessage(ctx context.Context, q querier, userID pgtype.UUID, now time.Time) (*dentalv1.AiOwner, error) {
	res := &dentalv1.AiOwner{UserId: uuidBytes(userID)}
	err := q.QueryRow(ctx, `
		SELECT u.full_name, coalesce(o.ai_enabled, true), o.monthly_budget_rials, coalesce(b.budget_rials, 0)
		FROM users u
		JOIN ai_owner_budgets b ON b.owner_user_id = u.id
		LEFT JOIN ai_owner_settings o ON o.owner_user_id = u.id
		WHERE u.id = $1`, userID).Scan(&res.FullName, &res.AiEnabled, &res.MonthlyBudgetRials, &res.EffectiveBudgetRials)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	if err != nil {
		return nil, err
	}
	// A yes counts only while the person who gave it owns the clinic, and only for the current text.
	current, test := d.disclosureVersions()
	rows, err := q.Query(ctx, `
		SELECT c.id, c.name, coalesce(a.ai_enabled AND a.changed_by = c.owner_id AND a.disclosure_version IN ($2::bigint, $3::bigint), false), coalesce(a.changed_by_name, ''), a.changed_at,
			coalesce(a.disclosure_version, 0),
			coalesce(a.ai_enabled AND a.changed_by = c.owner_id AND a.disclosure_version IN ($2::bigint, $3::bigint) AND a.voice_enabled AND a.voice_changed_by = c.owner_id, false),
			coalesce(a.voice_changed_by_name, ''), a.voice_changed_at, coalesce(a.voice_disclosure_version, 0)
		FROM clinics c LEFT JOIN ai_clinic_settings a ON a.clinic_id = c.id
		WHERE c.owner_id = $1 ORDER BY c.name, c.id`, userID, current, test)
	if err != nil {
		return nil, err
	}
	res.Clinics, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiClinicOptIn, error) {
		c := &dentalv1.AiClinicOptIn{}
		var id pgtype.UUID
		var changedAt, voiceChangedAt pgtype.Timestamptz
		var version, voiceVersion int64
		err := row.Scan(&id, &c.ClinicName, &c.Enabled, &c.ChangedByName, &changedAt, &version,
			&c.VoiceEnabled, &c.VoiceChangedByName, &voiceChangedAt, &voiceVersion)
		c.ClinicId, c.DisclosureVersion, c.VoiceDisclosureVersion = uuidBytes(id), uint32(version), uint32(voiceVersion)
		c.ChangedAt, c.VoiceChangedAt = optionalTimestamp(changedAt), optionalTimestamp(voiceChangedAt)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	return res, addAiOwnerMonth(ctx, q, res, now)
}

func (s *AdminService) GetAiOwner(ctx context.Context, req *dentalv1.GetAiOwnerRequest) (*dentalv1.GetAiOwnerResponse, error) {
	id, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	owner, err := s.d.aiOwnerMessage(ctx, s.d.DB, id, s.d.Now())
	if err != nil {
		return nil, clientError(err)
	}
	return &dentalv1.GetAiOwnerResponse{Owner: owner}, nil
}

func (s *AdminService) UpdateAiOwner(ctx context.Context, req *dentalv1.UpdateAiOwnerRequest) (*dentalv1.UpdateAiOwnerResponse, error) {
	id, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.UpdateAiOwnerResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		// Locks the account, so that two first changes cannot both read "no settings yet".
		var name string
		err := tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, fail(connect.CodeNotFound, reasonUserNotFound)
		}
		if err != nil {
			return aiAudit{}, err
		}
		old := aiOwnerRow{Name: name, AIEnabled: true} // on until an administrator stops it
		err = tx.QueryRow(ctx, `SELECT ai_enabled, monthly_budget_rials FROM ai_owner_settings WHERE owner_user_id = $1`, id).
			Scan(&old.AIEnabled, &old.MonthlyBudgetRials)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, err
		}
		next := aiOwnerRow{Name: name, AIEnabled: req.GetAiEnabled(), MonthlyBudgetRials: req.MonthlyBudgetRials}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ai_owner_settings (owner_user_id, ai_enabled, monthly_budget_rials, updated_at, updated_by)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (owner_user_id) DO UPDATE SET ai_enabled = excluded.ai_enabled, monthly_budget_rials = excluded.monthly_budget_rials,
				updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			id, next.AIEnabled, next.MonthlyBudgetRials, now, adminSessionFrom(ctx).AdminID); err != nil {
			return aiAudit{}, err
		}
		res.Owner, err = s.d.aiOwnerMessage(ctx, tx, id, now)
		return aiAudit{action: "update", objectType: "owner", objectID: id.String(), old: old, new: next}, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
