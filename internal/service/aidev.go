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

	DailyCapRials, TomanPerUSD, MarkupPercent                   int64
	MaxCallsPerTurn, MaxOutputTokensPerCall, UserTurnsPerMinute int64
}

// checkCap: 1 rial is allowed. It lets no call through, which is the first test of the caps.
func checkCap(rials int64) error {
	if rials < 1 || rials > 10_000_000*rialsPerToman {
		return errors.New("-daily-cap-toman is required, from 0.1 to 10000000")
	}
	return nil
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
	return checkCap(o.DailyCapRials)
}

const rialsPerToman = 10

// aiDevBalance is a balance so large that the daily cap always bites first: 32 full
// days with the markup, and never less than a single call could cost.
func aiDevBalance(capRials, markupPercent int64) int64 {
	return max(capRials*32*(100+markupPercent)/100, 10_000_000)
}

const (
	aiDevReason = "aidev: local test with invented data"
	// Not a version anyone was shown: the last number there is, far from the real ones.
	aiDevDisclosureVersion = int64(1<<32 - 1)
	aiDevDisclosureText    = "LOCAL TEST, INVENTED DATA ONLY. This is not a disclosure text and nobody agreed to it."
)

// Only this build counts the opt-in that aiDevOptIn stores.
func init() { testDisclosureVersion = aiDevDisclosureVersion }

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
			// Also when the time for the command is over.
			offCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
			defer cancel()
			if offErr := s.aiDevSwitch(offCtx, false); offErr != nil {
				err = errors.Join(err, fmt.Errorf("AI could not be switched off again: %w", offErr))
			}
		}
	}()

	// Every limit first; the switch comes last.
	if err = s.aiDevLimits(ctx, o.DailyCapRials, func(l *dentalv1.AiLimits) {
		l.MaxProviderCallsPerTurn, l.MaxOutputTokensPerCall = uint32(o.MaxCallsPerTurn), uint32(o.MaxOutputTokensPerCall)
		l.TurnsPerMinutePerUser = uint32(o.UserTurnsPerMinute)
	}); err != nil {
		return "", fmt.Errorf("limits: %w", err)
	}
	if _, err = s.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{
		UsdToRialDec: fmt.Sprint(o.TomanPerUSD * rialsPerToman), Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("exchange rate: %w", err)
	}
	if err = s.aiDevPricing(ctx, o.MarkupPercent); err != nil {
		return "", fmt.Errorf("pricing: %w", err)
	}
	if _, err = s.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: uuidBytes(ownerID), AiEnabled: true, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("owner: %w", err)
	}
	if err = s.aiDevTopUp(ctx, ownerID, aiDevBalance(o.DailyCapRials, o.MarkupPercent)); err != nil {
		return "", fmt.Errorf("balance: %w", err)
	}
	if err = s.aiDevOptIn(ctx, clinicID); err != nil {
		return "", fmt.Errorf("clinic: %w", err)
	}

	const providerKey = "avalai"
	if _, err = s.UpdateAiProvider(ctx, &dentalv1.UpdateAiProviderRequest{Id: providerKey, Enabled: true, IsDefault: true, Reason: aiDevReason}); err != nil {
		return "", fmt.Errorf("provider: %w", err)
	}
	// The list of models can only be asked for while the switch is on. It is off again before
	// the model is chosen.
	if err = s.aiDevSwitch(ctx, true); err != nil {
		return "", err
	}
	_, err = s.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: providerKey})
	if offErr := s.aiDevSwitch(ctx, false); err == nil {
		err = offErr
	}
	if err != nil {
		return "", fmt.Errorf("list of models: %w", err)
	}
	if err = s.aiDevModel(ctx, providerKey, o.Model); err != nil {
		return "", err
	}
	if err = s.aiDevSwitch(ctx, true); err != nil {
		return "", err
	}

	standing, err := loadAiStanding(ctx, d, d.DB, clinicID, d.Now())
	if err != nil {
		return "", err
	}
	if reason := standing.refusal(); reason != "" {
		return "", fmt.Errorf("everything is set, but the clinic could not use AI yet: %s", reason)
	}
	values, err := aiDevValues(ctx, d)
	return fmt.Sprintf("AI is on for the clinic %q.\n%s", clinic, values), err
}

func (s *AdminService) aiDevSwitch(ctx context.Context, on bool) error {
	if _, err := s.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: on, Reason: aiDevReason}); err != nil {
		return fmt.Errorf("switch: %w", err)
	}
	return nil
}

// aiDevLimits sets the daily cap with the monthly budget that belongs to it, and what change sets.
func (s *AdminService) aiDevLimits(ctx context.Context, capRials int64, change func(*dentalv1.AiLimits)) error {
	stored, err := s.GetAiLimits(ctx, &dentalv1.GetAiLimitsRequest{})
	if err != nil {
		return err
	}
	limits := stored.GetLimits()
	limits.DailyCostCapRials = &capRials
	// Required before any turn, though the check that uses them is not built: the same amount.
	limits.SpendAlarmMarginRials, limits.BalanceFloorRials, limits.UnexplainedSpendTripRials = &capRials, &capRials, &capRials
	if change != nil {
		change(limits)
	}
	_, err = s.UpdateAiLimits(ctx, &dentalv1.UpdateAiLimitsRequest{Limits: limits, Reason: aiDevReason})
	return err
}

// aiDevTopUp fills the owner's shared balance up to this many rials.
func (s *AdminService) aiDevTopUp(ctx context.Context, ownerID pgtype.UUID, rials int64) error {
	balances, _, err := ownerBalances(ctx, s.d.DB, ownerID)
	if err != nil || balances.GetSharedRials() >= rials {
		return err
	}
	_, err = s.CreateAiAdjustment(ctx, &dentalv1.CreateAiAdjustmentRequest{OwnerId: uuidBytes(ownerID), Kind: dentalv1.AiAdjustmentKind_AI_ADJUSTMENT_KIND_TOP_UP,
		AmountRials: rials - balances.GetSharedRials(), Reason: aiDevReason, RequestId: uuidBytes(randomUUID())})
	return err
}

// AIDevCap changes only the daily cap.
func AIDevCap(ctx context.Context, d *Deps, admin string, capRials int64) (summary string, err error) {
	if err := checkCap(capRials); err != nil {
		return "", err
	}
	if ctx, err = aiDevAdmin(ctx, d, admin); err != nil {
		return "", err
	}
	var ready bool
	if err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_pricing_versions WHERE owner_user_id IS NULL AND mode = 'markup')`).Scan(&ready); err != nil {
		return "", err
	}
	if !ready {
		return "", errors.New("nothing is set up yet: run ai-dev-on first")
	}
	if err := NewAdminService(d).aiDevLimits(ctx, capRials, nil); err != nil {
		return "", fmt.Errorf("limits: %w", err)
	}
	return aiDevValues(ctx, d)
}

// aiDevValues are the values in force, read back from the database.
func aiDevValues(ctx context.Context, d *Deps) (string, error) {
	var on bool
	var limits aiLimitsRow
	if err := d.DB.QueryRow(ctx, `SELECT ai_enabled, `+aiLimitsFields+` FROM ai_settings`).
		Scan(append([]any{&on}, limits.fields()...)...); err != nil {
		return "", err
	}
	var rate, markup, day string
	if err := d.DB.QueryRow(ctx, `
		SELECT coalesce((SELECT trim_scale(rials_per_usd / 10)::text FROM ai_exchange_rates ORDER BY valid_from DESC LIMIT 1), 'none'),
			coalesce((SELECT trim_scale(markup_percent)::text FROM ai_pricing_versions WHERE owner_user_id IS NULL ORDER BY version_no DESC LIMIT 1), 'none'),
			coalesce((SELECT cost_rials + reserved_cost_rials FROM ai_daily_spend WHERE day = $1::date), 0)::text`, billingDay(d.Now())).
		Scan(&rate, &markup, &day); err != nil {
		return "", err
	}
	toman := func(rials *int64) string {
		if rials == nil {
			return "none"
		}
		return tomanText(new(big.Rat).SetInt64(*rials))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Values in force:\n  Kill switch: AI is %s\n  Daily cap: %s toman, of which %s are counted today\n"+
		"  Rate: %s toman per USD, markup %s%%\n  Limits: %d calls per turn, %d output tokens per call, %d turns per minute",
		map[bool]string{true: "ON", false: "OFF"}[on], toman(limits.DailyCostCapRials), tomanText(rat(day)),
		rate, markup, limits.TurnMaxProviderCalls, limits.CallMaxOutputTokens, limits.UserTurnsPerMinute)
	models, err := queryAiModels(ctx, d.DB, "")
	if err != nil {
		return "", err
	}
	for _, task := range []string{taskAssistantText, taskAssistantTools} {
		var fixed pgtype.UUID
		if err := d.DB.QueryRow(ctx, `SELECT fixed_model_id FROM ai_routing_policies WHERE task_type = $1`, task).Scan(&fixed); err != nil {
			return "", err
		}
		name := "none"
		for _, m := range models {
			if fixed.Valid && m.id == fixed {
				name = fmt.Sprintf("%s, USD %s in and %s out per 1M tokens", m.Key, m.Price.InputPer1M, m.Price.OutputPer1M)
			}
		}
		fmt.Fprintf(&b, "\n  Model for %s: %s", task, name)
	}
	return b.String(), nil
}

func tomanText(rials *big.Rat) string {
	return new(big.Rat).Quo(rials, big.NewRat(rialsPerToman, 1)).FloatString(2)
}

// sealedReplyOverhead is what a stored reply is longer than its text: key id, nonce and tag
// around {"text":""}.
const sealedReplyOverhead = 4 + 12 + 16 + len(`{"text":""}`)

// reasoningText: 0 is also stored when AvalAI does not report the number.
func reasoningText(tokens int) string {
	if tokens == 0 {
		return "0 or not reported"
	}
	return fmt.Sprint(tokens)
}

// AIDevCost shows what was recorded for the paid calls of the latest turn, to compare with
// AvalAI's own page. It shows no content: of the answer only its length, without opening it.
func AIDevCost(ctx context.Context, d *Deps) (string, error) {
	rows, err := d.DB.Query(ctx, `
		SELECT c.attempt_no::integer, m.model_key, c.status, c.created_at, coalesce(c.input_tokens, 0), coalesce(c.cached_input_tokens, 0),
			coalesce(c.output_tokens, 0), coalesce(c.reasoning_tokens, 0), coalesce(c.est_cost_usd, 0)::text, coalesce(c.cost_rials, 0)::text,
			(CASE WHEN c.status = 'in_flight' THEN c.reserved_cost_rials ELSE coalesce(c.cost_rials, 0) END)::text
		FROM ai_provider_calls c JOIN ai_models m ON m.id = c.model_id
		WHERE c.turn_id = (SELECT turn_id FROM ai_provider_calls ORDER BY created_at DESC, id DESC LIMIT 1) ORDER BY c.attempt_no`)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	usd, rials, counted := new(big.Rat), new(big.Rat), new(big.Rat)
	var attempt, input, cached, output, reasoning int
	var model, status, callUSD, callRials, counts string
	var at time.Time
	tag, err := pgx.ForEachRow(rows, []any{&attempt, &model, &status, &at, &input, &cached, &output, &reasoning, &callUSD, &callRials, &counts}, func() error {
		fmt.Fprintf(&b, "Call %d at %s: %s, %s. Tokens: %d in (%d cached), %d out (reasoning: %s). Cost: USD %s, %s toman\n",
			attempt, at.In(tehran).Format("2006-01-02 15:04:05"), model, status, input, cached, output, reasoningText(reasoning), rat(callUSD).FloatString(6), tomanText(rat(callRials)))
		usd.Add(usd, rat(callUSD))
		rials.Add(rials, rat(callRials))
		counted.Add(counted, rat(counts))
		return nil
	})
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "No paid call was made yet (ai_provider_calls is empty).", nil
	}
	// The last call of a completed turn wrote the answer. Its length is known for the 10 minutes
	// in which the reply is kept.
	var length int
	err = d.DB.QueryRow(ctx, `
		SELECT octet_length(s.sealed) FROM ai_turn_states s
		WHERE s.holds = 'final_reply' AND s.turn_id = (SELECT turn_id FROM ai_provider_calls ORDER BY created_at DESC, id DESC LIMIT 1)`).Scan(&length)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		b.WriteString("Visible answer: length not known (no answer, or more than 10 minutes ago).\n")
	case err != nil:
		return "", err
	default:
		length = max(length-sealedReplyOverhead, 0)
		fmt.Fprintf(&b, "Visible answer: about %d bytes, in Persian about %d characters; the last call wrote it with %d tokens.\n"+
			"Clearly more tokens than characters means hidden reasoning.\n", length, length/2, output)
	}
	fmt.Fprintf(&b, "Latest turn, estimated from the tokens and AvalAI's price list: USD %s, %s toman.\nCounted against the daily cap: %s toman (a call that is still running counts with its worst case).",
		usd.FloatString(6), tomanText(rials), tomanText(counted))
	return b.String(), nil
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
func (s *AdminService) aiDevModel(ctx context.Context, providerKey, key string) error {
	listed, err := queryAiModels(ctx, s.d.DB, ` WHERE m.provider_key = $1 AND m.missing_since IS NULL ORDER BY m.model_key`, providerKey)
	if err != nil {
		return err
	}
	able := eligibleAiModels(listed, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS)
	var model *aiModel
	for _, m := range able {
		if m.Key == key {
			model = m
		}
	}
	if model == nil {
		return fmt.Errorf("-model %q: not in AvalAI's list, or the list states no tool calling or no price. AI is off and no other model was chosen. %s", key, aiDevChoices(able))
	}
	if aiReferenceCost(model).Cmp(new(big.Rat)) <= 0 {
		return fmt.Errorf("-model %q: the list states a price of 0, so no cap would hold", key)
	}
	if _, err := s.UpdateAiModel(ctx, &dentalv1.UpdateAiModelRequest{Id: uuidBytes(model.id), Enabled: true, Reason: aiDevReason}); err != nil {
		return fmt.Errorf("model: %w", err)
	}
	for _, task := range []dentalv1.AiTaskType{dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS} {
		if _, err := s.UpdateAiRoute(ctx, &dentalv1.UpdateAiRouteRequest{Task: task, Mode: dentalv1.AiRouteMode_AI_ROUTE_MODE_FIXED,
			FixedModelId: uuidBytes(model.id), Reason: aiDevReason}); err != nil {
			return fmt.Errorf("route: %w", err)
		}
	}
	return nil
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
