package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// aiModelsFrom is what aiModelFields select from: the model m and its latest price p.
const aiModelsFrom = `
	FROM ai_models m
	LEFT JOIN LATERAL (SELECT * FROM ai_model_prices WHERE model_id = m.id ORDER BY valid_from DESC LIMIT 1) p ON true`

// Prices are read as plain text without trailing zeros, "" for none: as provider.Price.
const aiModelFields = `m.id, m.provider_key, m.model_key, m.owned_by, m.mode, m.min_tier::integer, m.context_tokens, m.max_output_tokens,
	m.supports_vision, m.supports_function_calling, m.supports_parallel_tools, m.supports_response_schema,
	m.supports_prompt_caching, m.supports_transcription, m.enabled, m.missing_since IS NULL, m.accepted_audio_formats, m.last_seen_at,
	p.valid_from, ` + aiPriceFields

const aiPriceFields = `coalesce(trim_scale(p.input_per_1m)::text, ''), coalesce(trim_scale(p.cached_input_per_1m)::text, ''),
	coalesce(trim_scale(p.output_per_1m)::text, ''), coalesce(trim_scale(p.audio_input_per_1m)::text, ''),
	coalesce(trim_scale(p.audio_per_minute)::text, ''), coalesce(trim_scale(p.image_input_per_1m)::text, ''),
	coalesce(trim_scale(p.per_image)::text, '')`

// aiModel is a row of ai_models with its latest price.
type aiModel struct {
	id          pgtype.UUID
	providerKey string
	provider.Model
	enabled      bool
	listed       bool
	audioFormats []string
	lastSeenAt   time.Time
	pricedAt     pgtype.Timestamptz // not valid: never priced
}

func scanAiModel(row pgx.Row) (*aiModel, error) {
	m := new(aiModel)
	err := row.Scan(&m.id, &m.providerKey, &m.Key, &m.OwnedBy, &m.Mode, &m.MinTier, &m.ContextTokens, &m.MaxOutputTokens,
		&m.Vision, &m.FunctionCalling, &m.ParallelTools, &m.ResponseSchema, &m.PromptCaching, &m.Transcription,
		&m.enabled, &m.listed, &m.audioFormats, &m.lastSeenAt, &m.pricedAt,
		&m.Price.InputPer1M, &m.Price.CachedInputPer1M, &m.Price.OutputPer1M, &m.Price.AudioInputPer1M,
		&m.Price.AudioPerMinute, &m.Price.ImageInputPer1M, &m.Price.PerImage)
	return m, err
}

// queryAiModels returns the models that rest (WHERE, ORDER BY, LIMIT) selects.
func queryAiModels(ctx context.Context, q querier, rest string, args ...any) ([]*aiModel, error) {
	rows, err := q.Query(ctx, `SELECT `+aiModelFields+aiModelsFrom+rest, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*aiModel, error) { return scanAiModel(row) })
}

func aiSupport(value *bool) dentalv1.AiSupport {
	switch {
	case value == nil:
		return dentalv1.AiSupport_AI_SUPPORT_UNKNOWN
	case *value:
		return dentalv1.AiSupport_AI_SUPPORT_YES
	default:
		return dentalv1.AiSupport_AI_SUPPORT_NO
	}
}

func aiPriceMessage(p provider.Price, validFrom pgtype.Timestamptz) *dentalv1.AiModelPrice {
	return &dentalv1.AiModelPrice{
		InputUsdPerMtokDec: p.InputPer1M, CachedInputUsdPerMtokDec: p.CachedInputPer1M, OutputUsdPerMtokDec: p.OutputPer1M,
		AudioInputUsdPerMtokDec: p.AudioInputPer1M, AudioUsdPerMinuteDec: p.AudioPerMinute,
		ImageInputUsdPerMtokDec: p.ImageInputPer1M, ImageUsdDec: p.PerImage, ValidFrom: optionalTimestamp(validFrom),
	}
}

func (m *aiModel) message() *dentalv1.AiModel {
	res := &dentalv1.AiModel{
		Id: uuidBytes(m.id), ProviderId: m.providerKey, ModelId: m.Key, OwnedBy: m.OwnedBy, Mode: m.Mode,
		Capabilities: &dentalv1.AiModelCapabilities{
			Vision: aiSupport(m.Vision), FunctionCalling: aiSupport(m.FunctionCalling), ParallelFunctionCalling: aiSupport(m.ParallelTools),
			StructuredOutput: aiSupport(m.ResponseSchema), PromptCaching: aiSupport(m.PromptCaching), Transcription: aiSupport(m.Transcription),
		},
		Price: aiPriceMessage(m.Price, m.pricedAt), Enabled: m.enabled, Listed: m.listed,
		AcceptedAudioFormats: m.audioFormats, RefreshedAt: timestamppb.New(m.lastSeenAt),
	}
	if m.ContextTokens != nil {
		res.ContextTokens = uint32(*m.ContextTokens)
	}
	if m.MaxOutputTokens != nil {
		res.MaxOutputTokens = uint32(*m.MaxOutputTokens)
	}
	if m.MinTier != nil {
		res.MinTier = strconv.Itoa(int(*m.MinTier))
	}
	return res
}

// aiCapabilityColumns are the columns behind ListAiModelsRequest.capability.
var aiCapabilityColumns = map[dentalv1.AiCapability]string{
	dentalv1.AiCapability_AI_CAPABILITY_UNSPECIFIED:               "true",
	dentalv1.AiCapability_AI_CAPABILITY_VISION:                    "m.supports_vision",
	dentalv1.AiCapability_AI_CAPABILITY_FUNCTION_CALLING:          "m.supports_function_calling",
	dentalv1.AiCapability_AI_CAPABILITY_PARALLEL_FUNCTION_CALLING: "m.supports_parallel_tools",
	dentalv1.AiCapability_AI_CAPABILITY_STRUCTURED_OUTPUT:         "m.supports_response_schema",
	dentalv1.AiCapability_AI_CAPABILITY_PROMPT_CACHING:            "m.supports_prompt_caching",
	dentalv1.AiCapability_AI_CAPABILITY_TRANSCRIPTION:             "m.supports_transcription",
}

func (s *AdminService) ListAiModels(ctx context.Context, req *dentalv1.ListAiModelsRequest) (*dentalv1.ListAiModelsResponse, error) {
	filter := map[dentalv1.AiModelFilter]string{
		dentalv1.AiModelFilter_AI_MODEL_FILTER_UNSPECIFIED: "true",
		dentalv1.AiModelFilter_AI_MODEL_FILTER_ENABLED:     "m.enabled",
		dentalv1.AiModelFilter_AI_MODEL_FILTER_NOT_LISTED:  "m.missing_since IS NOT NULL",
	}[req.GetFilter()]
	capability := aiCapabilityColumns[req.GetCapability()]
	if filter == "" || capability == "" {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	where := ` WHERE ($1 = '' OR m.provider_key = $1) AND ($2 = '' OR strpos(lower(m.model_key), $2) > 0)
		AND ($3 = '' OR m.owned_by = $3) AND ` + filter + ` AND ` + capability
	args := []any{req.GetProviderId(), searchText(req.GetQuery()), req.GetOwnedBy()}

	res := &dentalv1.ListAiModelsResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM ai_models m`+where, args...).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)

	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	models, err := queryAiModels(ctx, s.d.DB, where+` ORDER BY m.model_key, m.provider_key LIMIT $4 OFFSET $5`, append(args, limit, offset)...)
	if err != nil {
		return nil, internal(err)
	}
	for _, m := range models {
		res.Models = append(res.Models, m.message())
	}
	rows, err := s.d.DB.Query(ctx, `SELECT DISTINCT owned_by FROM ai_models WHERE owned_by <> '' ORDER BY owned_by`)
	if err != nil {
		return nil, internal(err)
	}
	if res.OwnedByValues, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// aiModelRow is what an administrator can change of a model, as in the audit.
type aiModelRow struct {
	Name                 string   `json:"name"`
	Enabled              bool     `json:"enabled"`
	AcceptedAudioFormats []string `json:"accepted_audio_formats"`
}

func (s *AdminService) UpdateAiModel(ctx context.Context, req *dentalv1.UpdateAiModelRequest) (*dentalv1.UpdateAiModelResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.UpdateAiModelResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, _ time.Time) (aiAudit, error) {
		m, err := scanAiModel(tx.QueryRow(ctx, `SELECT `+aiModelFields+aiModelsFrom+` WHERE m.id = $1 FOR UPDATE OF m`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return aiAudit{}, fail(connect.CodeNotFound, reasonAiModelNotFound)
		}
		if err != nil {
			return aiAudit{}, err
		}
		formats := append([]string{}, req.GetAcceptedAudioFormats()...)
		slices.Sort(formats)
		if len(formats) > 0 && m.Mode != "transcription" {
			return aiAudit{}, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
		}
		if req.GetEnabled() && !m.enabled && !m.listed {
			return aiAudit{}, fail(connect.CodeFailedPrecondition, reasonAiModelNotListed)
		}
		old := aiModelRow{Name: m.Key, Enabled: m.enabled, AcceptedAudioFormats: m.audioFormats}
		m.enabled, m.audioFormats = req.GetEnabled(), formats
		if _, err := tx.Exec(ctx, `UPDATE ai_models SET enabled = $2, accepted_audio_formats = $3 WHERE id = $1`, id, m.enabled, formats); err != nil {
			return aiAudit{}, err
		}
		res.Model = m.message()
		return aiAudit{action: "update", objectType: "model", objectID: id.String(), old: old,
			new: aiModelRow{Name: m.Key, Enabled: m.enabled, AcceptedAudioFormats: formats}}, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ---- catalogue refresh ----

// maxAiPriceChanges is how many changed prices a refresh lists; it counts all.
const maxAiPriceChanges = 200

// aiRefreshPlan is what a refresh has to write.
type aiRefreshPlan struct {
	added   []provider.Model
	changed []aiModelChange
	gone    []pgtype.UUID // listed until now
	skipped int
}

type aiModelChange struct {
	old *aiModel
	new provider.Model
	// The price differs: a new row of history. metadata: anything else does, or the model came back.
	price, metadata bool
}

// planAiRefresh compares the stored models with a new catalogue. A price that is no longer
// stated is a change too: the model is then not priced.
func planAiRefresh(stored []*aiModel, catalogue provider.Catalogue) aiRefreshPlan {
	plan := aiRefreshPlan{skipped: catalogue.Skipped}
	byKey := map[string]*aiModel{}
	for _, m := range stored {
		byKey[m.Key] = m
	}
	for _, model := range catalogue.Models {
		old := byKey[model.Key]
		if old == nil {
			plan.added = append(plan.added, model)
			continue
		}
		delete(byKey, model.Key)
		change := aiModelChange{old: old, new: model, price: old.Price != model.Price, metadata: !old.listed || !sameAiMetadata(old.Model, model)}
		if change.price || change.metadata {
			plan.changed = append(plan.changed, change)
		}
	}
	for _, m := range stored {
		if byKey[m.Key] != nil && m.listed {
			plan.gone = append(plan.gone, m.id)
		}
	}
	return plan
}

func sameAiMetadata(a, b provider.Model) bool {
	return a.OwnedBy == b.OwnedBy && a.Mode == b.Mode && samePtr(a.MinTier, b.MinTier) &&
		samePtr(a.ContextTokens, b.ContextTokens) && samePtr(a.MaxOutputTokens, b.MaxOutputTokens) &&
		samePtr(a.Vision, b.Vision) && samePtr(a.FunctionCalling, b.FunctionCalling) && samePtr(a.ParallelTools, b.ParallelTools) &&
		samePtr(a.ResponseSchema, b.ResponseSchema) && samePtr(a.PromptCaching, b.PromptCaching) && samePtr(a.Transcription, b.Transcription)
}

func samePtr[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// aiRefreshCounts is ai_providers.last_refresh_result, and the audit's record of a refresh.
type aiRefreshCounts struct {
	Added   int `json:"added"`
	Changed int `json:"changed"`
	Removed int `json:"removed"`
	Skipped int `json:"skipped"`
}

func (s *AdminService) RefreshAiModels(ctx context.Context, req *dentalv1.RefreshAiModelsRequest) (*dentalv1.RefreshAiModelsResponse, error) {
	p := s.d.aiProvider(req.GetProviderId())
	if p == nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	if !p.Configured() {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiProviderNotConfigured)
	}
	if !s.d.AIGate.Open(ctx) {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiDisabled)
	}
	catalogue, err := p.Catalogue(ctx)
	if errors.Is(err, provider.ErrDisabled) {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiDisabled)
	}
	if err != nil {
		if err := s.saveAiCheck(ctx, p, "refresh", err); err != nil {
			return nil, internal(err)
		}
		return nil, fail(connect.CodeUnavailable, reasonAiUnavailable)
	}

	now := s.d.Now()
	res := &dentalv1.RefreshAiModelsResponse{}
	err = pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		// One refresh at a time.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM ai_providers WHERE key = $1 FOR UPDATE`, p.Key()); err != nil {
			return err
		}
		stored, err := queryAiModels(ctx, tx, ` WHERE m.provider_key = $1 ORDER BY m.model_key`, p.Key())
		if err != nil {
			return err
		}
		plan := planAiRefresh(stored, catalogue)
		if err := writeAiRefresh(ctx, tx, p.Key(), plan, catalogue, now); err != nil {
			return err
		}
		counts := aiRefreshCounts{Added: len(plan.added), Changed: len(plan.changed), Removed: len(plan.gone), Skipped: plan.skipped}
		if _, err := tx.Exec(ctx, `
			UPDATE ai_providers SET last_check_status = 'configured', last_check_at = $2, last_refresh_at = $2, last_refresh_result = $3
			WHERE key = $1`, p.Key(), now, counts); err != nil {
			return err
		}
		res.Added, res.Changed, res.Removed, res.SkippedInvalid =
			uint32(counts.Added), uint32(counts.Changed), uint32(counts.Removed), uint32(counts.Skipped)
		for _, c := range plan.changed {
			if c.price && len(res.PriceChanges) < maxAiPriceChanges {
				res.PriceChanges = append(res.PriceChanges, &dentalv1.AiModelPriceChange{
					ModelId: uuidBytes(c.old.id), ModelKey: c.old.Key, Old: aiPriceMessage(c.old.Price, c.old.pricedAt),
					New: aiPriceMessage(c.new.Price, pgtype.Timestamptz{Time: now, Valid: true}),
				})
			}
		}
		return s.auditAI(ctx, tx, now, aiAudit{action: "refresh", objectType: "provider", objectID: p.Key(), new: counts})
	})
	if err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// writeAiRefresh never touches enabled and accepted_audio_formats: a new model starts
// disabled, and the rest is the administrators' (AC-11, AC-12).
func writeAiRefresh(ctx context.Context, tx pgx.Tx, providerKey string, plan aiRefreshPlan, catalogue provider.Catalogue, now time.Time) error {
	const prices = `
		INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, cached_input_per_1m, output_per_1m, audio_input_per_1m,
			audio_per_minute, image_input_per_1m, per_image)
		SELECT id, $3, nullif($4, '')::numeric, nullif($5, '')::numeric, nullif($6, '')::numeric, nullif($7, '')::numeric,
			nullif($8, '')::numeric, nullif($9, '')::numeric, nullif($10, '')::numeric
		FROM ai_models WHERE provider_key = $1 AND model_key = $2`
	batch := &pgx.Batch{}
	addPrice := func(m provider.Model) {
		batch.Queue(prices, providerKey, m.Key, now, m.Price.InputPer1M, m.Price.CachedInputPer1M, m.Price.OutputPer1M,
			m.Price.AudioInputPer1M, m.Price.AudioPerMinute, m.Price.ImageInputPer1M, m.Price.PerImage)
	}
	for _, m := range plan.added {
		batch.Queue(`
			INSERT INTO ai_models (provider_key, model_key, owned_by, mode, min_tier, context_tokens, max_output_tokens, supports_vision,
				supports_function_calling, supports_parallel_tools, supports_response_schema, supports_prompt_caching,
				supports_transcription, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
			providerKey, m.Key, m.OwnedBy, m.Mode, m.MinTier, m.ContextTokens, m.MaxOutputTokens, m.Vision,
			m.FunctionCalling, m.ParallelTools, m.ResponseSchema, m.PromptCaching, m.Transcription, now)
		if m.Price != (provider.Price{}) {
			addPrice(m)
		}
	}
	for _, c := range plan.changed {
		if c.metadata {
			m := c.new
			batch.Queue(`
				UPDATE ai_models SET owned_by = $2, mode = $3, min_tier = $4, context_tokens = $5, max_output_tokens = $6, supports_vision = $7,
					supports_function_calling = $8, supports_parallel_tools = $9, supports_response_schema = $10,
					supports_prompt_caching = $11, supports_transcription = $12, missing_since = NULL
				WHERE id = $1`,
				c.old.id, m.OwnedBy, m.Mode, m.MinTier, m.ContextTokens, m.MaxOutputTokens, m.Vision,
				m.FunctionCalling, m.ParallelTools, m.ResponseSchema, m.PromptCaching, m.Transcription)
		}
		if c.price {
			addPrice(c.new)
		}
	}
	if len(plan.gone) > 0 {
		batch.Queue(`UPDATE ai_models SET missing_since = $2 WHERE id = ANY($1)`, plan.gone, now)
	}
	seen := make([]string, len(catalogue.Models))
	for i, m := range catalogue.Models {
		seen[i] = m.Key
	}
	batch.Queue(`UPDATE ai_models SET last_seen_at = $3 WHERE provider_key = $1 AND model_key = ANY($2)`, providerKey, seen, now)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("store catalogue: %w", err)
	}
	return nil
}
