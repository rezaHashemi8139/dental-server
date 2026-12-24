package service

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// What owners are charged: the global policy and the owners' overrides. Every save is a new
// row of ai_pricing_versions; none is ever changed. A call keeps the version it began with.

const (
	reasonAiPriceBelowCost   = "ai_price_below_cost"
	reasonAiEffectiveAtPast  = "ai_effective_at_past"
	reasonAiOverrideNotFound = "ai_override_not_found"
	reasonAiRateNotSet       = "ai_rate_not_set"
)

// aiPricingVersion is a row of ai_pricing_versions. mode inherit: the override ends, the
// global policy applies.
type aiPricingVersion struct {
	id, ownerID pgtype.UUID // ownerID not valid: the global policy
	number      int64
	pricing     aiPricing
	validFrom   time.Time
	createdAt   time.Time
	createdBy   string
	reason      string
}

const aiPricingFields = `v.id, v.owner_user_id, v.version_no::bigint, v.valid_from, v.created_at, v.created_by_name, v.reason, v.mode,
	coalesce(trim_scale(v.markup_percent)::text, ''), coalesce(trim_scale(v.multiplier)::text, ''),
	coalesce(trim_scale(v.rate_input_per_1m_rials)::text, ''), coalesce(trim_scale(v.rate_cached_input_per_1m_rials)::text, ''),
	coalesce(trim_scale(v.rate_output_per_1m_rials)::text, ''), coalesce(trim_scale(v.rate_audio_per_minute_rials)::text, ''),
	coalesce(trim_scale(v.rate_per_image_rials)::text, '')`

func (v *aiPricingVersion) fields() []any {
	return []any{&v.id, &v.ownerID, &v.number, &v.validFrom, &v.createdAt, &v.createdBy, &v.reason, &v.pricing.mode,
		&v.pricing.markup, &v.pricing.multiplier,
		&v.pricing.rates.input, &v.pricing.rates.cachedInput, &v.pricing.rates.output, &v.pricing.rates.audioMinute, &v.pricing.rates.image}
}

// liveAiPricing are the versions that count. The latest save wins: a version that was still
// waiting for its time when a newer one was saved never comes into force.
const liveAiPricing = `
	WITH live AS (
		SELECT * FROM ai_pricing_versions v WHERE v.valid_from <= v.created_at OR NOT EXISTS (
			SELECT 1 FROM ai_pricing_versions n
			WHERE n.owner_user_id IS NOT DISTINCT FROM v.owner_user_id AND n.version_no > v.version_no AND n.created_at <= v.valid_from))`

// oneAiPricing returns the version that rest (after SELECT ... FROM live v) selects, or nil.
func oneAiPricing(ctx context.Context, q querier, rest string, args ...any) (*aiPricingVersion, error) {
	v := new(aiPricingVersion)
	err := q.QueryRow(ctx, liveAiPricing+` SELECT `+aiPricingFields+` FROM live v `+rest, args...).Scan(v.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// aiPricingOf returns the version of the global policy (ownerID not valid) or of an owner's
// override in force at a time, and the one that will replace it. nil: none.
func aiPricingOf(ctx context.Context, q querier, ownerID pgtype.UUID, at time.Time) (current, scheduled *aiPricingVersion, err error) {
	const where = `WHERE v.owner_user_id IS NOT DISTINCT FROM $1 AND v.valid_from `
	if current, err = oneAiPricing(ctx, q, where+`<= $2 ORDER BY v.version_no DESC LIMIT 1`, ownerID, at); err != nil {
		return nil, nil, err
	}
	scheduled, err = oneAiPricing(ctx, q, where+`> $2 ORDER BY v.version_no DESC LIMIT 1`, ownerID, at)
	return current, scheduled, err
}

// aiPricingFor returns the version that an owner is charged by at a time: the owner's own,
// else the global one. nil: none. An ownerID that is not valid asks for the global one.
func aiPricingFor(ctx context.Context, q querier, ownerID pgtype.UUID, at time.Time) (*aiPricingVersion, error) {
	own, _, err := aiPricingOf(ctx, q, ownerID, at)
	if err != nil || !ownerID.Valid || own.isPrice() {
		return own, err
	}
	global, _, err := aiPricingOf(ctx, q, pgtype.UUID{}, at)
	return global, err
}

// isPrice is false for none and for the end of an override.
func (v *aiPricingVersion) isPrice() bool { return v != nil && v.pricing.mode != "inherit" }

func (v *aiPricingVersion) message() *dentalv1.AiPricingVersion {
	if v == nil {
		return nil
	}
	res := &dentalv1.AiPricingVersion{Version: uint32(v.number), Terms: v.pricing.terms(), EffectiveAt: timestamppb.New(v.validFrom),
		CreatedAt: timestamppb.New(v.createdAt), CreatedByName: v.createdBy, Reason: v.reason}
	if v.ownerID.Valid {
		res.OwnerId = uuidBytes(v.ownerID)
	}
	return res
}

func (p aiPricing) terms() *dentalv1.AiPricingTerms {
	switch p.mode {
	case "markup":
		return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_MARKUP, MarkupPercentDec: p.markup}
	case "multiplier":
		return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_MULTIPLIER, MultiplierDec: p.multiplier}
	case "custom_rates":
		return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_CUSTOM_RATES, CustomRates: &dentalv1.AiCustomRates{
			InputPerMtokDec: p.rates.input, CachedInputPerMtokDec: p.rates.cachedInput, OutputPerMtokDec: p.rates.output,
			AudioPerMinuteDec: p.rates.audioMinute, ImageDec: p.rates.image}}
	default:
		return nil
	}
}

// aiPricingFrom reads the terms of a request. ok is false for a value outside its range, the
// same as in the database. How a number is written, and that only the mode's own values are
// there, was checked by the rules of the message.
func aiPricingFrom(terms *dentalv1.AiPricingTerms) (p aiPricing, ok bool) {
	within := func(text string, above, atMost int64) bool {
		value, ok := new(big.Rat).SetString(text)
		return ok && value.Cmp(big.NewRat(above, 1)) > 0 && value.Cmp(big.NewRat(atMost, 1)) <= 0
	}
	switch terms.GetMode() {
	case dentalv1.AiPricingMode_AI_PRICING_MODE_MARKUP:
		return aiPricing{mode: "markup", markup: terms.GetMarkupPercentDec()}, within(terms.GetMarkupPercentDec(), -100, 10000)
	case dentalv1.AiPricingMode_AI_PRICING_MODE_MULTIPLIER:
		return aiPricing{mode: "multiplier", multiplier: terms.GetMultiplierDec()}, within(terms.GetMultiplierDec(), 0, 1000)
	case dentalv1.AiPricingMode_AI_PRICING_MODE_CUSTOM_RATES:
		r := terms.GetCustomRates()
		p = aiPricing{mode: "custom_rates", rates: aiCustomRates{input: r.GetInputPerMtokDec(), cachedInput: r.GetCachedInputPerMtokDec(),
			output: r.GetOutputPerMtokDec(), audioMinute: r.GetAudioPerMinuteDec(), image: r.GetImageDec()}}
		for _, rate := range []string{p.rates.input, p.rates.cachedInput, p.rates.output, p.rates.audioMinute, p.rates.image} {
			if value, ok := new(big.Rat).SetString(rate); !ok || value.Sign() < 0 {
				return p, false
			}
		}
		return p, true
	default:
		return p, false
	}
}

// belowCost reports whether these terms can charge less than a call costs. models are the
// enabled ones and rate is the rials per USD in force, "" for none. Without a model or a rate
// there is nothing to compare custom rates with, and they count as below cost.
func (p aiPricing) belowCost(models []*aiModel, rate string) bool {
	switch p.mode {
	case "markup":
		return rat(p.markup).Sign() < 0
	case "multiplier":
		return rat(p.multiplier).Cmp(big.NewRat(1, 1)) < 0
	}
	if rate == "" || len(models) == 0 {
		return true
	}
	less := func(own, usd string) bool { return rat(own).Cmp(new(big.Rat).Mul(rat(usd), rat(rate))) < 0 }
	for _, m := range models {
		cached := m.Price.CachedInputPer1M
		if cached == "" {
			cached = m.Price.InputPer1M
		}
		if less(p.rates.input, m.Price.InputPer1M) || less(p.rates.cachedInput, cached) || less(p.rates.output, m.Price.OutputPer1M) ||
			less(p.rates.audioMinute, m.Price.AudioPerMinute) || less(p.rates.image, m.Price.PerImage) {
			return true
		}
	}
	return false
}

func loadAiPricingBelowCost(ctx context.Context, q querier, p aiPricing, now time.Time) (bool, error) {
	models, err := queryAiModels(ctx, q, ` WHERE m.enabled`)
	if err != nil {
		return false, err
	}
	rate, err := aiRateAt(ctx, q, now)
	return p.belowCost(models, rate), err
}

// aiRateAt is the administrator's rials per USD in force, or "".
func aiRateAt(ctx context.Context, q querier, at time.Time) (string, error) {
	var rate string
	err := q.QueryRow(ctx, `SELECT trim_scale(rials_per_usd)::text FROM ai_exchange_rates WHERE valid_from <= $1 ORDER BY valid_from DESC LIMIT 1`, at).Scan(&rate)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return rate, err
}

// aiEffectiveAt is when a change takes effect: now unless a later time is asked for. A time
// up to a minute ago is now, because the browser's clock may differ.
func aiEffectiveAt(asked *timestamppb.Timestamp, now time.Time) (time.Time, error) {
	if asked == nil {
		return now, nil
	}
	if asked.CheckValid() != nil {
		return time.Time{}, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	at := asked.AsTime()
	if at.Before(now.Add(-time.Minute)) {
		return time.Time{}, fail(connect.CodeInvalidArgument, reasonAiEffectiveAtPast)
	}
	if at.Before(now) {
		return now, nil
	}
	return at, nil
}

// aiPricingAudit is a version as in the audit.
type aiPricingAudit struct {
	Version        int64  `json:"version"`
	Owner          string `json:"owner,omitempty"`
	EffectiveAt    string `json:"effective_at"`
	Mode           string `json:"mode"`
	MarkupPercent  string `json:"markup_percent,omitempty"`
	Multiplier     string `json:"multiplier,omitempty"`
	InputPerMtok   string `json:"input_per_mtok_rials,omitempty"`
	CachedPerMtok  string `json:"cached_input_per_mtok_rials,omitempty"`
	OutputPerMtok  string `json:"output_per_mtok_rials,omitempty"`
	AudioPerMinute string `json:"audio_per_minute_rials,omitempty"`
	Image          string `json:"image_rials,omitempty"`
	BelowCost      bool   `json:"below_cost_confirmed,omitempty"`
	// The scheduled version that never comes into force because of this one.
	Cancels int64 `json:"cancels_version,omitempty"`
}

func (v *aiPricingVersion) auditRow(ownerName string) aiPricingAudit {
	p := v.pricing
	return aiPricingAudit{Version: v.number, Owner: ownerName, EffectiveAt: v.validFrom.UTC().Format(time.RFC3339), Mode: p.mode,
		MarkupPercent: p.markup, Multiplier: p.multiplier, InputPerMtok: p.rates.input, CachedPerMtok: p.rates.cachedInput,
		OutputPerMtok: p.rates.output, AudioPerMinute: p.rates.audioMinute, Image: p.rates.image}
}

// newAiPricing is a version to save: of the global policy (ownerID not valid) or of an
// owner's override. mode inherit ends the override.
type newAiPricing struct {
	ownerID     pgtype.UUID
	pricing     aiPricing
	effectiveAt *timestamppb.Timestamp
	belowCostOK bool
	reason      string
}

func (s *AdminService) saveAiPricing(ctx context.Context, next newAiPricing) (*dentalv1.AiPricingVersion, error) {
	var res *dentalv1.AiPricingVersion
	err := s.changeAI(ctx, next.reason, func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		validFrom, err := aiEffectiveAt(next.effectiveAt, now)
		if err != nil {
			return aiAudit{}, err
		}
		// One save at a time, so that each audit record names the version it replaced.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai_pricing', 0))`); err != nil {
			return aiAudit{}, err
		}
		record := aiAudit{action: "set", objectType: "pricing", objectID: "global"}
		var ownerName string
		if next.ownerID.Valid {
			record.objectID = next.ownerID.String()
			err := tx.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1 FOR KEY SHARE`, next.ownerID).Scan(&ownerName)
			if errors.Is(err, pgx.ErrNoRows) {
				return aiAudit{}, fail(connect.CodeNotFound, reasonUserNotFound)
			}
			if err != nil {
				return aiAudit{}, err
			}
		}
		current, scheduled, err := aiPricingOf(ctx, tx, next.ownerID, now)
		if err != nil {
			return aiAudit{}, err
		}
		p, belowCost := next.pricing, false
		if p.mode == "inherit" {
			record.action = "delete"
			if !current.isPrice() && !scheduled.isPrice() {
				return aiAudit{}, fail(connect.CodeNotFound, reasonAiOverrideNotFound)
			}
		} else {
			if belowCost, err = loadAiPricingBelowCost(ctx, tx, p, now); err != nil {
				return aiAudit{}, err
			}
			if belowCost && !next.belowCostOK {
				return aiAudit{}, fail(connect.CodeFailedPrecondition, reasonAiPriceBelowCost)
			}
		}

		saved := new(aiPricingVersion)
		if err := tx.QueryRow(ctx, `
			INSERT INTO ai_pricing_versions AS v (owner_user_id, valid_from, mode, markup_percent, multiplier, rate_input_per_1m_rials,
				rate_cached_input_per_1m_rials, rate_output_per_1m_rials, rate_audio_per_minute_rials, rate_per_image_rials,
				below_cost_confirmed, reason, created_by, created_by_name, created_at)
			VALUES ($1, $2, $3, nullif($4, '')::numeric, nullif($5, '')::numeric, nullif($6, '')::numeric, nullif($7, '')::numeric,
				nullif($8, '')::numeric, nullif($9, '')::numeric, nullif($10, '')::numeric, $11, $12, $13,
				coalesce((SELECT left(full_name, 200) FROM admins WHERE id = $13), ''), $14)
			RETURNING `+aiPricingFields,
			next.ownerID, validFrom, p.mode, p.markup, p.multiplier, p.rates.input, p.rates.cachedInput, p.rates.output, p.rates.audioMinute,
			p.rates.image, belowCost, strings.TrimSpace(next.reason), adminSessionFrom(ctx).AdminID, now).Scan(saved.fields()...); err != nil {
			return aiAudit{}, err
		}
		if current != nil {
			record.old = current.auditRow(ownerName)
		}
		row := saved.auditRow(ownerName)
		row.BelowCost = belowCost
		if scheduled != nil {
			row.Cancels = scheduled.number
		}
		record.new, res = row, saved.message()
		return record, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *AdminService) GetAiPricing(ctx context.Context, _ *dentalv1.GetAiPricingRequest) (*dentalv1.GetAiPricingResponse, error) {
	current, scheduled, err := aiPricingOf(ctx, s.d.DB, pgtype.UUID{}, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.GetAiPricingResponse{Current: current.message(), Scheduled: scheduled.message()}
	rows, err := s.d.DB.Query(ctx, `SELECT `+aiPricingFields+` FROM ai_pricing_versions v WHERE v.owner_user_id IS NULL ORDER BY v.version_no DESC`)
	if err != nil {
		return nil, internal(err)
	}
	if res.History, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiPricingVersion, error) {
		v := new(aiPricingVersion)
		err := row.Scan(v.fields()...)
		return v.message(), err
	}); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) CreateAiPricingPolicy(ctx context.Context, req *dentalv1.CreateAiPricingPolicyRequest) (*dentalv1.CreateAiPricingPolicyResponse, error) {
	p, ok := aiPricingFrom(req.GetTerms())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
	}
	version, err := s.saveAiPricing(ctx, newAiPricing{pricing: p, effectiveAt: req.GetEffectiveAt(), belowCostOK: req.GetConfirmBelowCost(), reason: req.GetReason()})
	if err != nil {
		return nil, err
	}
	return &dentalv1.CreateAiPricingPolicyResponse{Version: version}, nil
}

func (s *AdminService) SetAiOwnerPricing(ctx context.Context, req *dentalv1.SetAiOwnerPricingRequest) (*dentalv1.SetAiOwnerPricingResponse, error) {
	ownerID, ok := toUUID(req.GetOwnerId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	p, ok := aiPricingFrom(req.GetTerms())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
	}
	version, err := s.saveAiPricing(ctx, newAiPricing{ownerID: ownerID, pricing: p, effectiveAt: req.GetEffectiveAt(), belowCostOK: req.GetConfirmBelowCost(), reason: req.GetReason()})
	if err != nil {
		return nil, err
	}
	return &dentalv1.SetAiOwnerPricingResponse{Version: version}, nil
}

func (s *AdminService) DeleteAiOwnerPricing(ctx context.Context, req *dentalv1.DeleteAiOwnerPricingRequest) (*dentalv1.DeleteAiOwnerPricingResponse, error) {
	ownerID, ok := toUUID(req.GetOwnerId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	version, err := s.saveAiPricing(ctx, newAiPricing{ownerID: ownerID, pricing: aiPricing{mode: "inherit"}, effectiveAt: req.GetEffectiveAt(), reason: req.GetReason()})
	if err != nil {
		return nil, err
	}
	return &dentalv1.DeleteAiOwnerPricingResponse{Version: version}, nil
}

// ListAiOwnerPricing lists the owners with an override: the one in force and what will replace
// it, else the one that is scheduled.
func (s *AdminService) ListAiOwnerPricing(ctx context.Context, req *dentalv1.ListAiOwnerPricingRequest) (*dentalv1.ListAiOwnerPricingResponse, error) {
	from := `
		FROM users u CROSS JOIN LATERAL (
			SELECT * FROM (
				(SELECT * FROM live WHERE owner_user_id = u.id AND valid_from <= $1 ORDER BY version_no DESC LIMIT 1)
				UNION ALL
				(SELECT * FROM live WHERE owner_user_id = u.id AND valid_from > $1 ORDER BY version_no DESC LIMIT 1)) x
			WHERE mode <> 'inherit' ORDER BY valid_from LIMIT 1) v
		WHERE ($2 = '' OR ` + ownerMatchesSQL("$2") + `)`
	now := s.d.Now()
	args := []any{now, searchText(req.GetQuery())}
	res := &dentalv1.ListAiOwnerPricingResponse{}
	inForce := map[pgtype.UUID]*dentalv1.AiOwnerPricing{}
	var owners []pgtype.UUID
	var total int64
	if err := s.d.DB.QueryRow(ctx, liveAiPricing+` SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	rows, err := s.d.DB.Query(ctx, liveAiPricing+` SELECT u.full_name, `+aiPricingFields+from+` ORDER BY u.full_name, u.id LIMIT $3 OFFSET $4`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, internal(err)
	}
	if res.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiOwnerPricing, error) {
		v, item := new(aiPricingVersion), new(dentalv1.AiOwnerPricing)
		err := row.Scan(append([]any{&item.OwnerName}, v.fields()...)...)
		item.OwnerId, item.Version = uuidBytes(v.ownerID), v.message()
		if !v.validFrom.After(now) {
			inForce[v.ownerID], owners = item, append(owners, v.ownerID)
		}
		return item, err
	}); err != nil {
		return nil, internal(err)
	}
	if rows, err = s.d.DB.Query(ctx, liveAiPricing+` SELECT `+aiPricingFields+` FROM live v
		WHERE v.owner_user_id = ANY ($1::uuid[]) AND v.valid_from > $2 ORDER BY v.version_no`, owners, now); err != nil {
		return nil, internal(err)
	}
	v := new(aiPricingVersion)
	if _, err := pgx.ForEachRow(rows, v.fields(), func() error {
		inForce[v.ownerID].Scheduled = v.message()
		return nil
	}); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// maxPreviewAmount bounds each number of the example call.
const maxPreviewAmount = 1_000_000_000

// aiUseFrom reads the example call of a preview.
func aiUseFrom(req *dentalv1.PreviewAiPricingRequest) (use aiUse, ok bool) {
	t := req.GetTokens()
	for _, n := range []uint64{t.GetInput(), t.GetCachedInput(), t.GetOutput(), uint64(req.GetAudioSeconds()), uint64(req.GetImages())} {
		if n > maxPreviewAmount {
			return use, false
		}
	}
	use = aiUse{input: int64(t.GetInput()), cached: int64(t.GetCachedInput()), output: int64(t.GetOutput()),
		audioSeconds: int64(req.GetAudioSeconds()), images: int64(req.GetImages())}
	return use, use.cached <= use.input
}

// aiUseCostUSD is what a call costs at a price. ok is false when something was used that has no price.
func aiUseCostUSD(p provider.Price, use aiUse) (cost *big.Rat, ok bool) {
	if use.input > 0 && p.InputPer1M == "" || use.output > 0 && p.OutputPer1M == "" ||
		use.audioSeconds > 0 && p.AudioPerMinute == "" || use.images > 0 && p.PerImage == "" {
		return nil, false
	}
	cost = chatCostUSD(p, use.input, use.cached, use.output)
	cost.Add(cost, new(big.Rat).Mul(big.NewRat(use.audioSeconds, 60), rat(p.AudioPerMinute)))
	return cost.Add(cost, new(big.Rat).Mul(big.NewRat(use.images, 1), rat(p.PerImage))), true
}

// decimalText writes an amount with at most this many decimals, without trailing zeros.
func decimalText(value *big.Rat, decimals int) string {
	text := value.FloatString(decimals)
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	if text == "-0" {
		return "0"
	}
	return text
}

func (s *AdminService) PreviewAiPricing(ctx context.Context, req *dentalv1.PreviewAiPricingRequest) (*dentalv1.PreviewAiPricingResponse, error) {
	now := s.d.Now()
	modelID, okModel := toUUID(req.GetModelId())
	use, okUse := aiUseFrom(req)
	if !okModel || !okUse {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	p, ok := aiPricingFrom(req.GetTerms())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonAiValueOutOfRange)
	}
	at, err := aiEffectiveAt(req.GetEffectiveAt(), now)
	if err != nil {
		return nil, err
	}
	models, err := queryAiModels(ctx, s.d.DB, ` WHERE m.id = $1`, modelID)
	if err != nil {
		return nil, internal(err)
	}
	if len(models) == 0 {
		return nil, fail(connect.CodeNotFound, reasonAiModelNotFound)
	}
	costUSD, priced := aiUseCostUSD(models[0].Price, use)
	if !priced {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiModelNotEligible)
	}
	rate, err := aiRateAt(ctx, s.d.DB, now)
	if err != nil {
		return nil, internal(err)
	}
	if rate == "" {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiRateNotSet)
	}
	cost := new(big.Rat).Mul(costUSD, rat(rate))
	charge, _ := p.charge(cost, use)
	res := &dentalv1.PreviewAiPricingResponse{ProviderCostUsdDec: decimalText(costUSD, 12), ProviderCostRialsDec: decimalText(cost, 6),
		ChargeRialsDec: decimalText(charge, 6), AffectedOwners: 1}
	if res.BelowCost, err = loadAiPricingBelowCost(ctx, s.d.DB, p, now); err != nil {
		return nil, internal(err)
	}
	ownerID := optionalUUID(req.GetOwnerId())
	inForce, err := aiPricingFor(ctx, s.d.DB, ownerID, now)
	if err != nil {
		return nil, internal(err)
	}
	if inForce != nil {
		before, _ := inForce.pricing.charge(cost, use)
		res.CurrentChargeRialsDec = decimalText(before, 6)
	}
	if ownerID.Valid {
		return res, nil
	}
	var affected int64
	if err := s.d.DB.QueryRow(ctx, liveAiPricing+`
		SELECT count(*) FROM (SELECT owner_id AS owner_user_id FROM clinics UNION SELECT owner_user_id FROM ai_owner_settings) o
		WHERE NOT EXISTS (SELECT 1 FROM ai_owner_settings x WHERE x.owner_user_id = o.owner_user_id AND NOT x.ai_enabled) AND coalesce((
			SELECT v.mode FROM live v WHERE v.owner_user_id = o.owner_user_id AND v.valid_from <= $1
			ORDER BY v.version_no DESC LIMIT 1), 'inherit') = 'inherit'`, at).Scan(&affected); err != nil {
		return nil, internal(err)
	}
	res.AffectedOwners = uint32(affected)
	return res, nil
}
