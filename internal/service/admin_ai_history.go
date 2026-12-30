package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// What was set before, for administrators: exchange rates, a model's prices, and the audit.

// aiRateFields are read by scanAiRate.
const aiRateFields = `trim_scale(rials_per_usd)::text, valid_from, created_by_name, created_by IS NULL`

func scanAiRate(row pgx.Row) (*dentalv1.AiExchangeRate, error) {
	rate := &dentalv1.AiExchangeRate{}
	var validFrom time.Time
	err := row.Scan(&rate.UsdToRialDec, &validFrom, &rate.SetByName, &rate.FromProvider)
	rate.ValidFrom = timestamppb.New(validFrom)
	return rate, err
}

func (s *AdminService) ListAiExchangeRates(ctx context.Context, req *dentalv1.ListAiExchangeRatesRequest) (*dentalv1.ListAiExchangeRatesResponse, error) {
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM ai_exchange_rates`).Scan(&total); err != nil {
		return nil, internal(err)
	}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	rows, err := s.d.DB.Query(ctx, `
		SELECT `+aiRateFields+` FROM ai_exchange_rates
		ORDER BY valid_from DESC, id DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, internal(err)
	}
	rates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiExchangeRate, error) { return scanAiRate(row) })
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ListAiExchangeRatesResponse{Rates: rates, TotalCount: uint32(total)}, nil
}

func (s *AdminService) GetAiModel(ctx context.Context, req *dentalv1.GetAiModelRequest) (*dentalv1.GetAiModelResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	model, err := scanAiModel(s.d.DB.QueryRow(ctx, `SELECT `+aiModelFields+aiModelsFrom+` WHERE m.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonAiModelNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	// All of them: a price is added only when it changed.
	rows, err := s.d.DB.Query(ctx, `SELECT p.valid_from, `+aiPriceFields+` FROM ai_model_prices p WHERE p.model_id = $1 ORDER BY p.valid_from DESC, p.id DESC`, id)
	if err != nil {
		return nil, internal(err)
	}
	history, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiModelPrice, error) {
		var validFrom pgtype.Timestamptz
		var p provider.Price
		err := row.Scan(&validFrom, &p.InputPer1M, &p.CachedInputPer1M, &p.OutputPer1M, &p.AudioInputPer1M, &p.AudioPerMinute, &p.ImageInputPer1M, &p.PerImage)
		return aiPriceMessage(p, validFrom), err
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.GetAiModelResponse{Model: model.message(), PriceHistory: history}, nil
}

// aiAuditObjects are the names in ai_audit.object_type.
var aiAuditObjects = map[string]dentalv1.AiAuditObject{
	"provider":      dentalv1.AiAuditObject_AI_AUDIT_OBJECT_PROVIDER,
	"model":         dentalv1.AiAuditObject_AI_AUDIT_OBJECT_MODEL,
	"routing":       dentalv1.AiAuditObject_AI_AUDIT_OBJECT_ROUTING,
	"limits":        dentalv1.AiAuditObject_AI_AUDIT_OBJECT_LIMITS,
	"owner":         dentalv1.AiAuditObject_AI_AUDIT_OBJECT_OWNER,
	"clinic":        dentalv1.AiAuditObject_AI_AUDIT_OBJECT_CLINIC,
	"exchange_rate": dentalv1.AiAuditObject_AI_AUDIT_OBJECT_EXCHANGE_RATE,
	"usage":         dentalv1.AiAuditObject_AI_AUDIT_OBJECT_USAGE,
	"export":        dentalv1.AiAuditObject_AI_AUDIT_OBJECT_EXPORT,
	"pricing":       dentalv1.AiAuditObject_AI_AUDIT_OBJECT_PRICING,
	"statement":     dentalv1.AiAuditObject_AI_AUDIT_OBJECT_STATEMENT,
	"adjustment":    dentalv1.AiAuditObject_AI_AUDIT_OBJECT_ADJUSTMENT,
	"spend_check":   dentalv1.AiAuditObject_AI_AUDIT_OBJECT_SPEND_CHECK,
	"payment_block": dentalv1.AiAuditObject_AI_AUDIT_OBJECT_PAYMENT_BLOCK,
}

var aiAuditActors = map[string]dentalv1.AiAuditActor{
	"admin":  dentalv1.AiAuditActor_AI_AUDIT_ACTOR_ADMIN,
	"owner":  dentalv1.AiAuditActor_AI_AUDIT_ACTOR_OWNER,
	"system": dentalv1.AiAuditActor_AI_AUDIT_ACTOR_SYSTEM,
}

// aiAuditNameSQL is what the record was about, as it was called then.
const aiAuditNameSQL = `coalesce(new_value ->> 'name', new_value ->> 'clinic_name', new_value ->> 'owner_name',
	old_value ->> 'name', old_value ->> 'clinic_name', old_value ->> 'owner_name', '')`

func (s *AdminService) ListAiAuditRecords(ctx context.Context, req *dentalv1.ListAiAuditRecordsRequest) (*dentalv1.ListAiAuditRecordsResponse, error) {
	invalid := fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	var where []string
	var args []any
	add := func(condition string, arg any) {
		args = append(args, arg)
		where = append(where, fmt.Sprintf(condition, len(args)))
	}
	from, to := req.GetFrom(), req.GetTo()
	if from != nil {
		if from.CheckValid() != nil {
			return nil, invalid
		}
		add("occurred_at >= $%d", from.AsTime())
	}
	if to != nil {
		if to.CheckValid() != nil || (from != nil && !from.AsTime().Before(to.AsTime())) {
			return nil, invalid
		}
		add("occurred_at < $%d", to.AsTime())
	}
	if len(req.GetActorId()) > 0 {
		id, ok := toUUID(req.GetActorId())
		if !ok {
			return nil, invalid
		}
		add("actor_id = $%d", id)
	}
	if req.GetObject() != dentalv1.AiAuditObject_AI_AUDIT_OBJECT_UNSPECIFIED {
		name := ""
		for key, object := range aiAuditObjects {
			if object == req.GetObject() {
				name = key
			}
		}
		if name == "" {
			return nil, invalid
		}
		add("object_type = $%d", name)
	}
	filter := ""
	if len(where) > 0 {
		filter = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM ai_audit`+filter, args...).Scan(&total); err != nil {
		return nil, internal(err)
	}
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())
	rows, err := s.d.DB.Query(ctx, fmt.Sprintf(`
		SELECT id, occurred_at, actor_type, actor_id, actor_name, action, object_type, object_id, `+aiAuditNameSQL+`,
			coalesce(old_value::text, ''), coalesce(new_value::text, ''), reason
		FROM ai_audit%s ORDER BY occurred_at DESC, id DESC LIMIT $%d OFFSET $%d`, filter, len(args)+1, len(args)+2), append(args, limit, offset)...)
	if err != nil {
		return nil, internal(err)
	}
	records, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.AiAuditRecord, error) {
		r := &dentalv1.AiAuditRecord{}
		var id, actorID pgtype.UUID
		var at time.Time
		var actor, object string
		err := row.Scan(&id, &at, &actor, &actorID, &r.ActorName, &r.Action, &object, &r.ObjectId, &r.ObjectName, &r.OldValueJson, &r.NewValueJson, &r.Reason)
		r.Id, r.ActorId, r.At, r.Actor, r.Object = uuidBytes(id), idBytes(actorID), timestamppb.New(at), aiAuditActors[actor], aiAuditObjects[object]
		return r, err
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ListAiAuditRecordsResponse{Records: records, TotalCount: uint32(total)}, nil
}
