package service

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// aiTasks are the rows of ai_routing_policies, in the order shown.
var aiTasks = []struct {
	task dentalv1.AiTaskType
	name string
}{
	{dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT, "assistant_text"},
	{dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS, "assistant_tools"},
	{dentalv1.AiTaskType_AI_TASK_TYPE_VISION, "vision"},
	{dentalv1.AiTaskType_AI_TASK_TYPE_TRANSCRIPTION, "transcription"},
	{dentalv1.AiTaskType_AI_TASK_TYPE_STRUCTURED_OUTPUT, "structured_output"},
	{dentalv1.AiTaskType_AI_TASK_TYPE_DECISION, "decision"},
}

// aiRoute is a row of ai_routing_policies.
type aiRoute struct {
	fixed, fallback pgtype.UUID // not valid: none; without a fixed model the route is automatic
}

// aiModelCan reports whether a model can do the task. A capability that the provider did
// not state counts as missing (AC-9). A model without the prices its cost is computed from
// is refused too, and a free one for a chat: there would be no worst case to check a budget against.
func aiModelCan(m *aiModel, task dentalv1.AiTaskType) bool {
	yes := func(value *bool) bool { return value != nil && *value }
	chat := m.Mode == "chat" && m.Price.InputPer1M != "" && m.Price.OutputPer1M != "" && aiReferenceCost(m).Sign() > 0
	switch task {
	case dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT:
		return chat
	case dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS:
		return chat && yes(m.FunctionCalling)
	case dentalv1.AiTaskType_AI_TASK_TYPE_VISION:
		return chat && yes(m.Vision) && aiPhotosCostAsText(m.Price)
	case dentalv1.AiTaskType_AI_TASK_TYPE_STRUCTURED_OUTPUT:
		return chat && yes(m.ResponseSchema)
	case dentalv1.AiTaskType_AI_TASK_TYPE_TRANSCRIPTION:
		return m.Mode == "transcription" && aiCostsByLength(m.Price) && len(m.audioFormats) > 0
	case dentalv1.AiTaskType_AI_TASK_TYPE_DECISION:
		return m.Mode == "decision" && m.Price.InputPer1M != ""
	default:
		return false
	}
}

// aiPhotosCostAsText reports whether a photo costs no more than its tokens would as text: a call's
// usage does not say how many of its tokens were of photos.
func aiPhotosCostAsText(p provider.Price) bool {
	return rat(p.PerImage).Sign() == 0 && rat(p.ImageInputPer1M).Cmp(rat(p.InputPer1M)) <= 0
}

// aiCostsByLength reports whether the length of a recording alone decides what its transcription
// costs. Where tokens have a price too, or one that is not stated, it is not known what is billed.
func aiCostsByLength(p provider.Price) bool {
	free := func(price string) bool { return price != "" && rat(price).Sign() == 0 }
	return p.AudioPerMinute != "" && !free(p.AudioPerMinute) && free(p.InputPer1M) && free(p.OutputPer1M) &&
		(p.CachedInputPer1M == "" || free(p.CachedInputPer1M)) && (p.AudioInputPer1M == "" || free(p.AudioInputPer1M))
}

// aiReferenceCost compares models where there is no request yet: 3,000 tokens in and 500
// out, or one minute of audio. Only the order counts, so the unit does not matter.
func aiReferenceCost(m *aiModel) *big.Rat {
	price := func(text string) *big.Rat {
		value, ok := new(big.Rat).SetString(text)
		if !ok {
			return new(big.Rat)
		}
		return value
	}
	if m.Mode == "transcription" {
		return price(m.Price.AudioPerMinute)
	}
	cost := new(big.Rat).Mul(price(m.Price.InputPer1M), big.NewRat(3000, 1))
	return cost.Add(cost, new(big.Rat).Mul(price(m.Price.OutputPer1M), big.NewRat(500, 1)))
}

// eligibleAiModels are the models that may do the task, the cheapest first; the same input
// gives the same order (AC-21). usable are the models of loadUsableAiModels.
func eligibleAiModels(usable []*aiModel, task dentalv1.AiTaskType) []*aiModel {
	var list []*aiModel
	for _, m := range usable {
		if aiModelCan(m, task) {
			list = append(list, m)
		}
	}
	slices.SortStableFunc(list, func(a, b *aiModel) int {
		if order := aiReferenceCost(a).Cmp(aiReferenceCost(b)); order != 0 {
			return order
		}
		if order := strings.Compare(a.providerKey, b.providerKey); order != 0 {
			return order
		}
		return strings.Compare(a.Key, b.Key)
	})
	return list
}

// effectiveAiModel is the model that the route uses now (nil: none), and a warning when that
// is not the one an administrator chose. The panel's report and every paid call (planCall)
// both ask here. A fixed model that the provider dropped is replaced automatically (AC-14).
// One that may not be used for another reason, such as being disabled, is replaced only by
// the fallback an administrator chose (AC-106).
func effectiveAiModel(route aiRoute, eligible []*aiModel, fixedListed bool) (*aiModel, string) {
	find := func(id pgtype.UUID) *aiModel {
		for _, m := range eligible {
			if id.Valid && m.id == id {
				return m
			}
		}
		return nil
	}
	var cheapest *aiModel
	if len(eligible) > 0 {
		cheapest = eligible[0]
	}
	if !route.fixed.Valid {
		return cheapest, ""
	}
	if m := find(route.fixed); m != nil {
		return m, ""
	}
	if !fixedListed {
		return cheapest, reasonAiModelNotListed
	}
	return find(route.fallback), reasonAiModelNotEligible
}

// anotherAiModel is the model that takes over when those in tried failed: the fallback an administrator
// chose, else the cheapest one. nil: there is no other.
func anotherAiModel(route aiRoute, eligible []*aiModel, tried []pgtype.UUID) *aiModel {
	var cheapest *aiModel
	for _, m := range eligible {
		if slices.Contains(tried, m.id) {
			continue
		}
		if m.id == route.fallback {
			return m
		}
		if cheapest == nil {
			cheapest = m
		}
	}
	return cheapest
}

// Why a call used its model, as stored in ai_provider_calls.routing (AC-26).
const (
	routedAutomatic         = "automatic"
	routedFixed             = "fixed"
	routedFixedNotListed    = "automatic_fixed_not_listed"
	routedFallbackForUnused = "fallback_fixed_not_eligible"
	routedAfterFailure      = "other_after_failure"
)

// aiRouteReason names the case in which effectiveAiModel found a model.
func aiRouteReason(route aiRoute, warning string) string {
	switch {
	case !route.fixed.Valid:
		return routedAutomatic
	case warning == reasonAiModelNotListed:
		return routedFixedNotListed
	case warning != "":
		return routedFallbackForUnused
	}
	return routedFixed
}

// loadAiRoute reads a task's route, and whether its fixed model is still in the provider's catalogue.
func loadAiRoute(ctx context.Context, q querier, name string) (route aiRoute, fixedListed bool, err error) {
	err = q.QueryRow(ctx, `
		SELECT r.fixed_model_id, r.fallback_model_id, m.id IS NOT NULL AND m.missing_since IS NULL
		FROM ai_routing_policies r LEFT JOIN ai_models m ON m.id = r.fixed_model_id
		WHERE r.task_type = $1`, name).Scan(&route.fixed, &route.fallback, &fixedListed)
	return route, fixedListed, err
}

// loadUsableAiModels returns the models that are enabled, listed and of an enabled and
// configured provider.
func loadUsableAiModels(ctx context.Context, q querier, d *Deps) ([]*aiModel, error) {
	var configured []string
	for _, p := range d.AIProviders {
		if p.Configured() {
			configured = append(configured, p.Key())
		}
	}
	return queryAiModels(ctx, q, ` JOIN ai_providers v ON v.key = m.provider_key
		WHERE m.enabled AND m.missing_since IS NULL AND v.enabled AND v.key = ANY($1)`, configured)
}

func aiRouteMessage(ctx context.Context, q querier, usable []*aiModel, task dentalv1.AiTaskType, name string) (*dentalv1.AiRoute, error) {
	route, fixedListed, err := loadAiRoute(ctx, q, name)
	if err != nil {
		return nil, err
	}
	res := &dentalv1.AiRoute{Task: task, Mode: dentalv1.AiRouteMode_AI_ROUTE_MODE_AUTOMATIC}
	if route.fixed.Valid {
		res.Mode, res.FixedModelId = dentalv1.AiRouteMode_AI_ROUTE_MODE_FIXED, uuidBytes(route.fixed)
	}
	if route.fallback.Valid {
		res.FallbackModelId = uuidBytes(route.fallback)
	}
	model, warning := effectiveAiModel(route, eligibleAiModels(usable, task), fixedListed)
	if model != nil {
		res.EffectiveModelId = uuidBytes(model.id)
	}
	res.Warning = warning
	return res, nil
}

func (s *AdminService) GetAiRouting(ctx context.Context, _ *dentalv1.GetAiRoutingRequest) (*dentalv1.GetAiRoutingResponse, error) {
	res := &dentalv1.GetAiRoutingResponse{}
	usable, err := loadUsableAiModels(ctx, s.d.DB, s.d)
	if err != nil {
		return nil, internal(err)
	}
	for _, t := range aiTasks {
		route, err := aiRouteMessage(ctx, s.d.DB, usable, t.task, t.name)
		if err != nil {
			return nil, internal(err)
		}
		res.Routes = append(res.Routes, route)
		if t.task == dentalv1.AiTaskType_AI_TASK_TYPE_DECISION {
			res.DecisionModelId = route.GetFixedModelId()
		}
	}
	if err := s.d.DB.QueryRow(ctx, `SELECT decision_engine_enabled FROM ai_settings`).Scan(&res.DecisionEngineEnabled); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// aiDecisionRow is the decision engine as in the audit.
type aiDecisionRow struct {
	Enabled bool   `json:"enabled"`
	Model   string `json:"model,omitempty"`
}

// UpdateAiDecisionEngine switches the topic filter (assistant_topic.go), the one use of the
// decision engine so far. Switching off always works and keeps the model for the next time.
func (s *AdminService) UpdateAiDecisionEngine(ctx context.Context, req *dentalv1.UpdateAiDecisionEngineRequest) (*dentalv1.UpdateAiDecisionEngineResponse, error) {
	chosen := optionalUUID(req.GetModelId())
	if req.GetEnabled() && !chosen.Valid {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		var old aiDecisionRow
		if err := tx.QueryRow(ctx, `SELECT decision_engine_enabled FROM ai_settings FOR UPDATE`).Scan(&old.Enabled); err != nil {
			return aiAudit{}, err
		}
		if err := tx.QueryRow(ctx, `
			SELECT coalesce((SELECT model_key FROM ai_models WHERE id = r.fixed_model_id), '')
			FROM ai_routing_policies r WHERE r.task_type = $1 FOR UPDATE`, taskDecision).Scan(&old.Model); err != nil {
			return aiAudit{}, err
		}
		next, action, admin := aiDecisionRow{Enabled: req.GetEnabled(), Model: old.Model}, "disable", adminSessionFrom(ctx).AdminID
		if req.GetEnabled() {
			action = "enable"
			usable, err := loadUsableAiModels(ctx, tx, s.d)
			if err != nil {
				return aiAudit{}, err
			}
			eligible := eligibleAiModels(usable, dentalv1.AiTaskType_AI_TASK_TYPE_DECISION)
			i := slices.IndexFunc(eligible, func(m *aiModel) bool { return m.id == chosen })
			if i < 0 {
				return aiAudit{}, fail(connect.CodeFailedPrecondition, reasonAiModelNotEligible)
			}
			next.Model = eligible[i].Key
			if _, err := tx.Exec(ctx, `
				UPDATE ai_routing_policies SET mode = 'fixed', fixed_model_id = $2, fallback_model_id = NULL, updated_at = $3, updated_by = $4
				WHERE task_type = $1`, taskDecision, chosen, now, admin); err != nil {
				return aiAudit{}, err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE ai_settings SET decision_engine_enabled = $1, updated_at = $2, updated_by = $3`, next.Enabled, now, admin)
		return aiAudit{action: action, objectType: "routing", objectID: taskDecision, old: old, new: next}, err
	})
	if err != nil {
		return nil, err
	}
	routing, err := s.GetAiRouting(ctx, &dentalv1.GetAiRoutingRequest{})
	if err != nil {
		return nil, err
	}
	return &dentalv1.UpdateAiDecisionEngineResponse{Routing: routing}, nil
}

// aiRouteRow is a route as in the audit.
type aiRouteRow struct {
	Mode          string `json:"mode"`
	FixedModel    string `json:"fixed_model,omitempty"`
	FallbackModel string `json:"fallback_model,omitempty"`
}

func (s *AdminService) UpdateAiRoute(ctx context.Context, req *dentalv1.UpdateAiRouteRequest) (*dentalv1.UpdateAiRouteResponse, error) {
	var name string
	for _, t := range aiTasks {
		// The decision model has its own RPC, with its switch.
		if t.task == req.GetTask() && t.task != dentalv1.AiTaskType_AI_TASK_TYPE_DECISION {
			name = t.name
		}
	}
	fixed, fallback := optionalUUID(req.GetFixedModelId()), optionalUUID(req.GetFallbackModelId())
	if name == "" || fixed.Valid && fixed == fallback {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.UpdateAiRouteResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		usable, err := loadUsableAiModels(ctx, tx, s.d)
		if err != nil {
			return aiAudit{}, err
		}
		eligible := eligibleAiModels(usable, req.GetTask())
		next := aiRouteRow{Mode: "auto"}
		if fixed.Valid {
			next.Mode = "fixed"
		}
		for _, choice := range []struct {
			id   pgtype.UUID
			name *string
		}{{fixed, &next.FixedModel}, {fallback, &next.FallbackModel}} {
			if !choice.id.Valid {
				continue
			}
			i := slices.IndexFunc(eligible, func(m *aiModel) bool { return m.id == choice.id })
			if i < 0 {
				return aiAudit{}, fail(connect.CodeFailedPrecondition, reasonAiModelNotEligible)
			}
			*choice.name = eligible[i].Key
		}
		var old aiRouteRow
		if err := tx.QueryRow(ctx, `
			SELECT r.mode, coalesce((SELECT model_key FROM ai_models WHERE id = r.fixed_model_id), ''),
				coalesce((SELECT model_key FROM ai_models WHERE id = r.fallback_model_id), '')
			FROM ai_routing_policies r WHERE r.task_type = $1 FOR UPDATE`, name).
			Scan(&old.Mode, &old.FixedModel, &old.FallbackModel); err != nil {
			return aiAudit{}, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ai_routing_policies SET mode = $2, fixed_model_id = $3, fallback_model_id = $4, updated_at = $5, updated_by = $6
			WHERE task_type = $1`, name, next.Mode, fixed, fallback, now, adminSessionFrom(ctx).AdminID); err != nil {
			return aiAudit{}, err
		}
		res.Route, err = aiRouteMessage(ctx, tx, usable, req.GetTask(), name)
		return aiAudit{action: "update", objectType: "routing", objectID: name, old: old, new: next}, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
