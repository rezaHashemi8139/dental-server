package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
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
	// The clinic is one of AI_ALLOWED_CLINICS.
	clinicAllowed bool
	// The clinic's present owner accepted the current disclosure text and did not switch AI off since.
	clinicOptIn bool
	// He accepted an earlier text instead, so AI is off until he accepts the current one.
	acceptedEarlier bool
	// He also switched voice on, with a text that covers it.
	voiceOptIn bool
	// The text he accepted is the current one and covers photos. They have no switch of their own (AC-39).
	photoOptIn bool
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
	// Charges of the month and cost of the day so far, with the worst case of every call that
	// is still running.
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
	case !s.clinicAllowed:
		return reasonAiDisabled // the owner's yes stands, the operator stopped it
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

// voiceRefusal is why a recording may not be sent now, or "". It comes after refusal.
func (s *aiStanding) voiceRefusal() string {
	switch {
	case !s.voiceOptIn:
		return reasonAiVoiceNotEnabled
	case s.limits.TurnMaxAudio < 1:
		return reasonAiTooManyAttachments
	}
	return ""
}

// photoRefusal is why this many photos may not be sent now, or "". It comes after refusal.
func (s *aiStanding) photoRefusal(photos int) string {
	if int64(photos) > s.maxPhotos() {
		return reasonAiTooManyAttachments
	}
	return ""
}

// maxPhotos is how many photos a turn may have now. Without a yes to a text that covers them it is none.
func (s *aiStanding) maxPhotos() int64 {
	if !s.photoOptIn {
		return 0
	}
	return s.limits.TurnMaxImages
}

func aiTask(name string) dentalv1.AiTaskType {
	for _, t := range aiTasks {
		if t.name == name {
			return t.task
		}
	}
	return dentalv1.AiTaskType_AI_TASK_TYPE_UNSPECIFIED
}

// testDisclosureVersion is the version of an opt-in made for a test. 0 in every usual build:
// there no such opt-in counts.
var testDisclosureVersion int64

// disclosureVersions are the versions of an opt-in that count: the current text's (0: none is
// approved) and that of a test (0 in every usual build). No opt-in has version 0.
func (d *Deps) disclosureVersions() (current, test int64) {
	if d.AIDisclosure != nil {
		current = int64(d.AIDisclosure.Version)
	}
	return current, testDisclosureVersion
}

// voiceOffered reports whether the current text covers voice, so that it can be switched on.
func (d *Deps) voiceOffered() bool { return d.AIDisclosure != nil && d.AIDisclosure.Voice }

// photosCovered reports whether the current text tells that photos are sent.
func (d *Deps) photosCovered() bool { return d.AIDisclosure != nil && d.AIDisclosure.Photos }

func loadAiStanding(ctx context.Context, d *Deps, q querier, clinicID pgtype.UUID, now time.Time) (*aiStanding, error) {
	s := &aiStanding{clinicAllowed: d.AIAllowedClinics[clinicID.Bytes]}
	current, test := d.disclosureVersions()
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

	// The opt-in counts only while the person who gave it owns the clinic, and only for the
	// current text: nobody agreed to a newer one.
	if err := q.QueryRow(ctx, `
		SELECT c.owner_id, coalesce(o.ai_enabled, false), o.monthly_budget_rials,
			coalesce(a.ai_enabled AND a.changed_by = c.owner_id AND a.disclosure_version IN ($6::bigint, $7::bigint), false),
			coalesce(a.ai_enabled AND a.changed_by = c.owner_id AND a.disclosure_version < $6::bigint, false),
			coalesce($8::boolean AND a.voice_enabled AND a.voice_changed_by = c.owner_id AND a.voice_disclosure_version = $6::bigint, false),
			coalesce($9::boolean AND a.ai_enabled AND a.changed_by = c.owner_id AND a.disclosure_version = $6::bigint, false),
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
		WHERE c.id = $1`, clinicID, now, s.limits.OverdueDays, billingMonth(now), billingDay(now), current, test, d.voiceOffered(), d.photosCovered()).
		Scan(&s.ownerID, &s.ownerEnabled, &s.ownerBudget, &s.clinicOptIn, &s.acceptedEarlier, &s.voiceOptIn, &s.photoOptIn, &s.clinicRank, &s.overdue, &s.monthUsed, &s.dayUsed); err != nil {
		return nil, err
	}
	s.voiceOptIn = s.voiceOptIn && s.clinicOptIn // off with AI, always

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
	version, err := aiPricingFor(ctx, q, s.ownerID, now)
	if err != nil {
		return nil, err
	}
	if version != nil {
		s.pricingID, s.pricing = version.id, version.pricing
	}
	return s, nil
}

// GetAssistantAccess tells everyone whether the assistant can be used, and the owner what the
// month costs so far. The disclosure text, once one is approved, goes only to the owner of an
// allowed clinic, or to one whose yes is valid: he can always read again what he accepted.
func (s *AssistantService) GetAssistantAccess(ctx context.Context, req *dentalv1.GetAssistantAccessRequest) (*dentalv1.GetAssistantAccessResponse, error) {
	d, now, text := s.d.DB, s.d.Now(), s.d.AIDisclosure
	standing, err := loadAiStanding(ctx, s.d, d, sessionFrom(ctx).ClinicID, now)
	if err != nil {
		return nil, internal(err)
	}
	reason := standing.refusal(pgtype.UUID{})
	res := &dentalv1.GetAssistantAccessResponse{Available: reason == "", Reason: reason, ClinicEnabled: standing.clinicOptIn, VoiceEnabled: standing.voiceOptIn}
	if s.d.voiceOffered() && standing.limits.TurnMaxAudio > 0 {
		res.MaxAudioFiles, res.MaxAudioBytes, res.MaxAudioSeconds = uint32(standing.limits.TurnMaxAudio), maxAudioBytes, uint32(maxAudioLength/time.Second)
	}
	if photos := standing.maxPhotos(); photos > 0 {
		res.MaxImages, res.MaxImageBytes = uint32(photos), maxImageBytes
	}
	if s := sessionFrom(ctx); s.IsOwner {
		lines, err := ownerMonthLines(ctx, d, s.UserID, billingMonth(now))
		if err != nil {
			return nil, internal(err)
		}
		if res.MonthChargeRials, res.MonthlyBudgetRials, res.BudgetUsedPercent, err = ownerBudgetUse(ctx, d, s.UserID, lines); err != nil {
			return nil, internal(err)
		}
		if (standing.clinicAllowed || standing.clinicOptIn) && text != nil {
			res.DisclosureVersion = text.Version
			res.DisclosureText, res.DisclosureLanguage = text.Text(req.GetLanguage())
			if standing.acceptedEarlier {
				// Before any other reason: he sees that the text changed.
				res.Available, res.Reason = false, reasonAiDisclosureOutdated
			}
		}
	}
	return res, nil
}

// aiClinicSwitch is the clinic's opt-in as in the audit.
type aiClinicSwitch struct {
	ClinicName   string `json:"clinic_name"`
	AIEnabled    bool   `json:"ai_enabled"`
	VoiceEnabled bool   `json:"voice_enabled"`
	// The text the owner accepted.
	DisclosureVersion  int64  `json:"disclosure_version,omitempty"`
	DisclosureLanguage string `json:"disclosure_language,omitempty"`
}

// SetClinicAiEnabled lets the owner switch AI on or off for the session's clinic, and voice
// while AI is on. On needs a clinic of AI_ALLOWED_CLINICS and the current disclosure text, for
// voice one that covers it; AI, and voice with it, can always be switched off. A
// billing-only session never gets here (SessionInterceptor).
func (s *AssistantService) SetClinicAiEnabled(ctx context.Context, req *dentalv1.SetClinicAiEnabledRequest) (*dentalv1.SetClinicAiEnabledResponse, error) {
	ownerID, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	clinicID, now := sessionFrom(ctx).ClinicID, s.d.Now()
	if req.GetEnabled() {
		voice, err := s.enableClinicAI(ctx, clinicID, ownerID, req, now)
		if err != nil {
			return nil, clientError(err)
		}
		return &dentalv1.SetClinicAiEnabledResponse{Enabled: true, VoiceEnabled: voice}, nil
	}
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

// enableClinicAI stores that the clinic's owner accepted the current disclosure text, with
// the text itself, so that it stays provable. Voice changes only if the request says so, and
// needs a yes of its own. It returns whether voice is on.
func (s *AssistantService) enableClinicAI(ctx context.Context, clinicID, ownerID pgtype.UUID, req *dentalv1.SetClinicAiEnabledRequest, now time.Time) (voice bool, err error) {
	if !s.d.AIAllowedClinics[clinicID.Bytes] {
		return false, refuse(reasonAiClinicNotEnabled)
	}
	current := s.d.AIDisclosure
	if current == nil {
		slog.Warn("AI not enabled for a clinic: this build has no approved disclosure text")
		return false, refuse(reasonAiDisclosureOutdated)
	}
	if req.GetVoiceEnabled() && !current.Voice {
		return false, refuse(reasonAiVoiceNotEnabled) // the text does not say what is sent then
	}
	text, language := current.Text(req.GetDisclosureLanguage())
	if req.GetDisclosureVersion() != current.Version || (req.GetDisclosureLanguage() != "" && req.GetDisclosureLanguage() != language) {
		return false, refuse(reasonAiDisclosureOutdated)
	}
	version := int64(current.Version)
	err = pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		// Still the owner, and one change of the switch at a time.
		next := aiClinicSwitch{AIEnabled: true, DisclosureVersion: version, DisclosureLanguage: language}
		err := tx.QueryRow(ctx, `SELECT name FROM clinics WHERE id = $1 AND owner_id = $2 FOR NO KEY UPDATE`, clinicID, ownerID).Scan(&next.ClinicName)
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(connect.CodePermissionDenied, reasonNotClinicOwner)
		}
		if err != nil {
			return err
		}
		old, changedBy, voiceIsHis := aiClinicSwitch{ClinicName: next.ClinicName}, pgtype.UUID{}, false
		err = tx.QueryRow(ctx, `
			SELECT ai_enabled, voice_enabled, coalesce(disclosure_version, 0), coalesce(disclosure_language, ''), changed_by,
				coalesce(voice_changed_by = $2 AND voice_disclosure_version = $3, false)
			FROM ai_clinic_settings WHERE clinic_id = $1 FOR UPDATE`, clinicID, ownerID, version).
			Scan(&old.AIEnabled, &old.VoiceEnabled, &old.DisclosureVersion, &old.DisclosureLanguage, &changedBy, &voiceIsHis)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		accepted := old.AIEnabled && old.DisclosureVersion == version && changedBy == ownerID
		voice = accepted && old.VoiceEnabled && voiceIsHis
		if accepted && (req.VoiceEnabled == nil || req.GetVoiceEnabled() == voice) {
			return nil // already so: the earlier record stays
		}
		voice = req.GetVoiceEnabled()
		next.VoiceEnabled = voice
		if accepted {
			// The yes to AI stays as it is, with its time and its language.
			next.DisclosureLanguage = old.DisclosureLanguage
		}

		if _, err := tx.Exec(ctx, `INSERT INTO ai_disclosures (version, language, body, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			version, language, text, now); err != nil {
			return err
		}
		var stored string
		if err := tx.QueryRow(ctx, `SELECT body FROM ai_disclosures WHERE version = $1 AND language = $2`, version, language).Scan(&stored); err != nil {
			return err
		}
		if stored != text {
			return fmt.Errorf("disclosure version %d in %q was stored with other words: new words need a new version", version, language)
		}
		if !accepted {
			if err := acceptDisclosure(ctx, tx, clinicID, ownerID, version, language, now); err != nil {
				return err
			}
		}
		if voice || (accepted && old.VoiceEnabled) {
			if _, err := tx.Exec(ctx, `
				UPDATE ai_clinic_settings SET voice_enabled = $3, voice_disclosure_version = $4, voice_disclosure_language = $5,
					voice_changed_by = u.id, voice_changed_by_name = left(u.full_name, 200), voice_changed_at = $6
				FROM users u WHERE ai_clinic_settings.clinic_id = $1 AND u.id = $2`, clinicID, ownerID, voice, version, language, now); err != nil {
				return err
			}
		}
		return auditClinicSwitch(ctx, tx, "enable", clinicID, ownerID, old, next, now)
	})
	return voice, err
}

// acceptDisclosure stores the owner's yes to AI with this text.
func acceptDisclosure(ctx context.Context, tx pgx.Tx, clinicID, ownerID pgtype.UUID, version int64, language string, now time.Time) error {
	_, err := tx.Exec(ctx, `
			INSERT INTO ai_clinic_settings AS s (clinic_id, ai_enabled, disclosure_version, disclosure_language, changed_by, changed_by_name, changed_at)
			SELECT $1, true, $2, $3, u.id, left(u.full_name, 200), $5 FROM users u WHERE u.id = $4
			ON CONFLICT (clinic_id) DO UPDATE SET ai_enabled = true, disclosure_version = excluded.disclosure_version,
				disclosure_language = excluded.disclosure_language, changed_by = excluded.changed_by,
				changed_by_name = excluded.changed_by_name, changed_at = excluded.changed_at,
				-- A yes to this text is none to voice: an earlier one ends, as the audit record says.
				voice_enabled = false,
				voice_changed_by = CASE WHEN s.voice_enabled THEN excluded.changed_by ELSE s.voice_changed_by END,
				voice_changed_by_name = CASE WHEN s.voice_enabled THEN excluded.changed_by_name ELSE s.voice_changed_by_name END,
				voice_changed_at = CASE WHEN s.voice_enabled THEN excluded.changed_at ELSE s.voice_changed_at END`,
		clinicID, version, language, ownerID, now)
	return err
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
	return auditClinicSwitch(ctx, tx, "disable", clinicID, ownerID, old, aiClinicSwitch{ClinicName: old.ClinicName}, now)
}

// auditClinicSwitch records what the clinic's owner did to its switch.
func auditClinicSwitch(ctx context.Context, tx pgx.Tx, action string, clinicID, ownerID pgtype.UUID, old, next aiClinicSwitch, now time.Time) error {
	before, err := json.Marshal(old)
	if err != nil {
		return err
	}
	after, err := json.Marshal(next)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO ai_audit (occurred_at, actor_type, actor_id, actor_name, action, object_type, object_id, old_value, new_value)
		SELECT $1::timestamptz, 'owner', u.id, left(u.full_name, 200), $6::text, 'clinic', $3::text, $4::jsonb, $5::jsonb FROM users u WHERE u.id = $2`,
		now, ownerID, clinicID.String(), before, after, action)
	return err
}

// A step or call that is still running after this long was lost with the server that ran it:
// more than the longest step (110 s) and the time to store its outcome.
const lostAfter = 3 * time.Minute

// CleanAssistantTurns deletes the content of turns that are over and closes what a stopped
// server left behind, now and every minute until ctx is done. ready is asked first.
func CleanAssistantTurns(ctx context.Context, d *Deps, ready func() error) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if ready() == nil {
			if err := guarded("assistant clean-up", func() error { return cleanTurns(ctx, d.DB, d.Now()) }); err != nil && ctx.Err() == nil {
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
