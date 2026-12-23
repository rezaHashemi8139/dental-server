//go:build aidev

package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
)

// Switches AI on and off in the database of the local trial, which has no admin panel. Only
// in builds with the tag aidev; the command and its checks are in aidev.go of the main package.
//
// It goes through the admin panel's own code, as an administrator who exists, so every
// change is in ai_audit under that name with a reason that starts with "aidev:".

// AIDevOptions are the trial's values. None has a default.
type AIDevOptions struct {
	Admin    string // username of an administrator
	ClinicID string // needed only when there is more than one clinic
	Model    string // AvalAI's name of the one model to use

	DailyCapToman, TomanPerUSD, MarkupPercent                   int64
	MaxCallsPerTurn, MaxOutputTokensPerCall, UserTurnsPerMinute int64
}

// check refuses a missing value and anything above the limits of the trial (SEC-025, K-2).
func (o AIDevOptions) check() error {
	if o.Admin == "" || o.Model == "" {
		return errors.New("-admin and -model are required")
	}
	for _, v := range []struct {
		name            string
		value, low, max int64
	}{
		{"-daily-cap-toman", o.DailyCapToman, 1, 10_000_000},
		{"-toman-per-usd", o.TomanPerUSD, 1000, 100_000_000},
		{"-markup-percent", o.MarkupPercent, 0, 1000},
		{"-max-calls-per-turn", o.MaxCallsPerTurn, 1, 4},
		{"-max-output-tokens", o.MaxOutputTokensPerCall, 256, 2048},
		{"-turns-per-minute", o.UserTurnsPerMinute, 1, 6},
	} {
		if v.value < v.low || v.value > v.max {
			return fmt.Errorf("%s is required, from %d to %d", v.name, v.low, v.max)
		}
	}
	return nil
}

const rialsPerToman = 10

// monthlyBudgetRials is so large that the daily cap always bites first: 32 full days with the markup.
func (o AIDevOptions) monthlyBudgetRials() int64 {
	return o.DailyCapToman * rialsPerToman * 32 * (100 + o.MarkupPercent) / 100
}

const (
	aiDevReason = "aidev: local test with invented data"
	// Not a version anyone was shown: the last number there is, far from the real ones.
	aiDevDisclosureVersion = int64(1<<32 - 1)
	aiDevDisclosureText    = "LOCAL TEST, INVENTED DATA ONLY. This is not a disclosure text and nobody agreed to it."
)

// aiDevAdmin returns ctx as the named administrator's session would carry it.
func aiDevAdmin(ctx context.Context, d *Deps, username string) (context.Context, error) {
	var id pgtype.UUID
	err := d.DB.QueryRow(ctx, `SELECT id FROM admins WHERE lower(username) = lower($1) AND disabled_at IS NULL`, username).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("-admin: no such administrator in this database")
	}
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, adminSessionKey{}, AdminSession{AdminID: id}), nil
}

// AIDevOff closes the kill switch.
func AIDevOff(ctx context.Context, d *Deps, admin string) error {
	ctx, err := aiDevAdmin(ctx, d, admin)
	if err != nil {
		return err
	}
	_, err = NewAdminService(d).SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Reason: aiDevReason})
	return err
}

// AIDevOn makes everything ready for the clinic's turns and says what it set. It asks the
// provider only for its free list of models. When a step fails, the kill switch is closed again.
func AIDevOn(ctx context.Context, d *Deps, o AIDevOptions) (summary string, err error) {
	if err := o.check(); err != nil {
		return "", err
	}
	if ctx, err = aiDevAdmin(ctx, d, o.Admin); err != nil {
		return "", err
	}
	clinicID, clinic, ownerID, err := aiDevClinic(ctx, d, o.ClinicID)
	if err != nil {
		return "", err
	}
	s := NewAdminService(d)
	defer func() {
		if err != nil {
			if _, offErr := s.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Reason: aiDevReason}); offErr != nil {
				err = errors.Join(err, fmt.Errorf("AI could not be switched off again: %w", offErr))
			}
		}
	}()

	// Every limit first; the switch only after them.
	stored, err := s.GetAiLimits(ctx, &dentalv1.GetAiLimitsRequest{})
	if err != nil {
		return "", fmt.Errorf("limits: %w", err)
	}
	limits, dailyCap, budget := stored.GetLimits(), o.DailyCapToman*rialsPerToman, o.monthlyBudgetRials()
	limits.DailyCostCapRials, limits.DefaultMonthlyBudgetRials = &dailyCap, &budget
	limits.MaxProviderCallsPerTurn, limits.MaxOutputTokensPerCall = uint32(o.MaxCallsPerTurn), uint32(o.MaxOutputTokensPerCall)
	limits.TurnsPerMinutePerUser = uint32(o.UserTurnsPerMinute)
	// Required before any turn, though the check that uses them is not built: the same amount.
	limits.SpendAlarmMarginRials, limits.BalanceFloorRials, limits.UnexplainedSpendTripRials = &dailyCap, &dailyCap, &dailyCap
	if _, err = s.UpdateAiLimits(ctx, &dentalv1.UpdateAiLimitsRequest{Limits: limits, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("limits: %w", err)
	}
	if _, err = s.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{
		UsdToRialDec: fmt.Sprint(o.TomanPerUSD * rialsPerToman), Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("exchange rate: %w", err)
	}
	if err = s.aiDevPricing(ctx, o.MarkupPercent); err != nil {
		return "", fmt.Errorf("pricing: %w", err)
	}
	// Without a budget of his own the owner has the default one, set above.
	if _, err = s.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: uuidBytes(ownerID), AiEnabled: true, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("owner: %w", err)
	}
	if err = s.aiDevOptIn(ctx, clinicID); err != nil {
		return "", fmt.Errorf("clinic: %w", err)
	}

	const providerKey = "avalai"
	if _, err = s.UpdateAiProvider(ctx, &dentalv1.UpdateAiProviderRequest{Id: providerKey, Enabled: true, IsDefault: true, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("provider: %w", err)
	}
	if _, err = s.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("switch: %w", err)
	}
	if _, err = s.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: providerKey}); err != nil {
		return "", fmt.Errorf("list of models: %w", err)
	}
	model, err := s.aiDevModel(ctx, providerKey, o.Model)
	if err != nil {
		return "", err
	}

	standing, err := loadAiStanding(ctx, d.DB, clinicID, d.Now())
	if err != nil {
		return "", err
	}
	if reason := standing.refusal(pgtype.UUID{}); reason != "" {
		return "", fmt.Errorf("everything is set, but the clinic could not use AI yet: %s", reason)
	}
	return fmt.Sprintf("AI is on for the clinic %q.\nModel: %s, USD %s in and %s out per 1M tokens (from AvalAI's list).\n"+
		"Daily cap: %d toman. Monthly budget: %d toman, so the daily cap always comes first.\nRate: %d toman per USD. Markup: %d%%.\n"+
		"Limits: %d calls per turn, %d output tokens per call, %d turns per minute.",
		clinic, model.Key, model.Price.InputPer1M, model.Price.OutputPer1M, o.DailyCapToman, budget/rialsPerToman, o.TomanPerUSD, o.MarkupPercent,
		o.MaxCallsPerTurn, o.MaxOutputTokensPerCall, o.UserTurnsPerMinute), nil
}

// aiDevClinic is the clinic with this id, or the only one there is.
func aiDevClinic(ctx context.Context, d *Deps, wanted string) (id pgtype.UUID, name string, ownerID pgtype.UUID, err error) {
	rows, err := d.DB.Query(ctx, `SELECT id, name, owner_id FROM clinics WHERE $1 = '' OR id::text = lower($1) ORDER BY created_at LIMIT 2`, wanted)
	if err != nil {
		return id, "", ownerID, err
	}
	n := 0
	if _, err = pgx.ForEachRow(rows, []any{&id, &name, &ownerID}, func() error { n++; return nil }); err != nil {
		return id, "", ownerID, err
	}
	if n != 1 {
		return id, "", ownerID, errors.New("-clinic: name exactly one clinic by its id; without it there must be exactly one clinic")
	}
	return id, name, ownerID, nil
}

// aiPricingRow is a pricing version as in the audit.
type aiPricingRow struct {
	Mode          string `json:"mode"`
	MarkupPercent int64  `json:"markup_percent"`
}

func (s *AdminService) aiDevPricing(ctx context.Context, markup int64) error {
	return s.changeAI(ctx, aiDevReason, func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		var id pgtype.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO ai_pricing_versions (valid_from, mode, markup_percent, reason, created_by, created_by_name)
			SELECT $1::timestamptz, 'markup', $2::bigint, $3::text, id, left(full_name, 200) FROM admins WHERE id = $4 RETURNING id`,
			now, markup, aiDevReason, adminSessionFrom(ctx).AdminID).Scan(&id)
		return aiAudit{action: "set", objectType: "pricing", objectID: id.String(), new: aiPricingRow{Mode: "markup", MarkupPercent: markup}}, err
	})
}

// aiDevOptIn stores an opt-in that says what it is: a test. The database ties an opt-in to the
// clinic's owner, so changed_by holds his id; the name beside it and the audit say who did it.
func (s *AdminService) aiDevOptIn(ctx context.Context, clinicID pgtype.UUID) error {
	return s.changeAI(ctx, aiDevReason, func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO ai_disclosures (version, language, body) VALUES ($1, 'en', $2) ON CONFLICT DO NOTHING`,
			aiDevDisclosureVersion, aiDevDisclosureText); err != nil {
			return aiAudit{}, err
		}
		next := aiClinicSwitch{AIEnabled: true}
		err := tx.QueryRow(ctx, `
			WITH clinic AS (SELECT id, name, owner_id FROM clinics WHERE id = $1),
			saved AS (
				INSERT INTO ai_clinic_settings (clinic_id, ai_enabled, disclosure_version, disclosure_language, changed_by, changed_by_name, changed_at)
				SELECT id, true, $2::bigint, 'en', owner_id, 'aidev: local test, not the owner', $3::timestamptz FROM clinic
				ON CONFLICT (clinic_id) DO UPDATE SET ai_enabled = true, disclosure_version = excluded.disclosure_version,
					disclosure_language = excluded.disclosure_language, changed_by = excluded.changed_by,
					changed_by_name = excluded.changed_by_name, changed_at = excluded.changed_at)
			SELECT name FROM clinic`, clinicID, aiDevDisclosureVersion, now).Scan(&next.ClinicName)
		return aiAudit{action: "enable", objectType: "clinic", objectID: clinicID.String(), new: next}, err
	})
}

// aiDevModel enables the model and makes it the only one for text, with and without tools.
func (s *AdminService) aiDevModel(ctx context.Context, providerKey, key string) (*aiModel, error) {
	listed, err := queryAiModels(ctx, s.d.DB, ` WHERE m.provider_key = $1 AND m.missing_since IS NULL ORDER BY m.model_key`, providerKey)
	if err != nil {
		return nil, err
	}
	able := eligibleAiModels(listed, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS)
	var model *aiModel
	for _, m := range able {
		if m.Key == key {
			model = m
		}
	}
	if model == nil {
		return nil, fmt.Errorf("-model %q: not in AvalAI's list, or the list states no tool calling or no price. %s", key, aiDevChoices(able))
	}
	if aiReferenceCost(model).Cmp(new(big.Rat)) <= 0 {
		return nil, fmt.Errorf("-model %q: the list states a price of 0, so no cap would hold", key)
	}
	if _, err := s.UpdateAiModel(ctx, &dentalv1.UpdateAiModelRequest{Id: uuidBytes(model.id), Enabled: true, Reason: aiDevReason}); err != nil {
		return nil, fmt.Errorf("model: %w", err)
	}
	for _, task := range []dentalv1.AiTaskType{dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS} {
		if _, err := s.UpdateAiRoute(ctx, &dentalv1.UpdateAiRouteRequest{Task: task, Mode: dentalv1.AiRouteMode_AI_ROUTE_MODE_FIXED,
			FixedModelId: uuidBytes(model.id), Reason: aiDevReason}); err != nil {
			return nil, fmt.Errorf("route: %w", err)
		}
	}
	return model, nil
}

// aiDevChoices names the cheapest models that would do.
func aiDevChoices(able []*aiModel) string {
	if len(able) == 0 {
		return "No model in the list would do."
	}
	var b strings.Builder
	b.WriteString("The cheapest that would do, with USD per 1M tokens in and out:")
	for _, m := range able[:min(len(able), 15)] {
		fmt.Fprintf(&b, "\n  %s  %s  %s", m.Key, m.Price.InputPer1M, m.Price.OutputPer1M)
	}
	return b.String()
}
