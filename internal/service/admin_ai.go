package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// The admin panel's AI settings. This file: what they share, and the providers.
// Models: admin_ai_model.go. Routing: admin_ai_route.go. Switches, limits, exchange
// rate, owners: admin_ai_limits.go. RPCs that do not exist yet: ai_later.go.
//
// Every change is written to ai_audit in its own transaction, with the administrator's reason.

// aiAudit is one row of ai_audit.
type aiAudit struct {
	action, objectType, objectID string
	old, new                     any // structs of plain settings, written as JSON; nil for none
	reason                       string
	unchanged                    bool // nothing was changed: no record
}

// auditAI records what the logged-in administrator did.
func (s *AdminService) auditAI(ctx context.Context, q querier, now time.Time, a aiAudit) error {
	values := [2][]byte{}
	for i, value := range []any{a.old, a.new} {
		if value == nil {
			continue
		}
		var err error
		if values[i], err = json.Marshal(value); err != nil {
			return err
		}
	}
	_, err := q.Exec(ctx, `
		INSERT INTO ai_audit (occurred_at, actor_type, actor_id, actor_name, action, object_type, object_id, old_value, new_value, reason)
		VALUES ($1, 'admin', $2, coalesce((SELECT full_name FROM admins WHERE id = $2), ''), $3, $4, $5, $6, $7, $8)`,
		now, adminSessionFrom(ctx).AdminID, a.action, a.objectType, a.objectID, values[0], values[1], a.reason)
	return err
}

// changeAI runs change in a transaction. change returns the audit record of what it did.
// Its own errors (made by fail) reach the client; any other error is internal.
func (s *AdminService) changeAI(ctx context.Context, reason string, change func(tx pgx.Tx, now time.Time) (aiAudit, error)) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	now := s.d.Now()
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		record, err := change(tx, now)
		if err != nil || record.unchanged {
			return err
		}
		record.reason = reason
		return s.auditAI(ctx, tx, now, record)
	})
	return clientError(err)
}

// clientError passes on an error made by fail and hides any other.
func clientError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return internal(err)
}

// ---- providers ----

// aiProvider returns the adapter with this key, or nil.
func (d *Deps) aiProvider(key string) provider.Provider {
	for _, p := range d.AIProviders {
		if p.Key() == key {
			return p
		}
	}
	return nil
}

// aiProviderRow is what an administrator can change of a provider, as in ai_providers and in the audit.
type aiProviderRow struct {
	Enabled   bool `json:"enabled"`
	IsDefault bool `json:"is_default"`
}

// aiProviderStatus is the status shown. A disabled provider can still be checked, and a
// failed check matters more than the switch.
func aiProviderStatus(configured, enabled bool, lastCheck string) dentalv1.AiProviderStatus {
	switch {
	case !configured:
		return dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_MISSING_CREDENTIALS
	case lastCheck == "connection_error":
		return dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONNECTION_ERROR
	case !enabled:
		return dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_DISABLED
	default:
		return dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONFIGURED
	}
}

func aiProviderMessage(ctx context.Context, q querier, p provider.Provider) (*dentalv1.AiProvider, error) {
	res := &dentalv1.AiProvider{Id: p.Key(), Name: p.Name(), KeyConfigured: p.Configured()}
	var lastCheck string
	var checkedAt pgtype.Timestamptz
	if err := q.QueryRow(ctx, `SELECT enabled, is_default, last_check_status, last_check_at FROM ai_providers WHERE key = $1`, p.Key()).
		Scan(&res.Enabled, &res.IsDefault, &lastCheck, &checkedAt); err != nil {
		return nil, err
	}
	res.Status = aiProviderStatus(res.KeyConfigured, res.Enabled, lastCheck)
	res.CheckedAt = optionalTimestamp(checkedAt)
	return res, nil
}

func optionalTimestamp(t pgtype.Timestamptz) *timestamppb.Timestamp {
	if !t.Valid {
		return nil
	}
	return timestamppb.New(t.Time)
}

func (s *AdminService) ListAiProviders(ctx context.Context, _ *dentalv1.ListAiProvidersRequest) (*dentalv1.ListAiProvidersResponse, error) {
	res := &dentalv1.ListAiProvidersResponse{}
	for _, p := range s.d.AIProviders {
		message, err := aiProviderMessage(ctx, s.d.DB, p)
		if err != nil {
			return nil, internal(err)
		}
		res.Providers = append(res.Providers, message)
	}
	return res, nil
}

func (s *AdminService) UpdateAiProvider(ctx context.Context, req *dentalv1.UpdateAiProviderRequest) (*dentalv1.UpdateAiProviderResponse, error) {
	p := s.d.aiProvider(req.GetId())
	if p == nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.UpdateAiProviderResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		next := aiProviderRow{Enabled: req.GetEnabled(), IsDefault: req.GetIsDefault()}
		if (next.Enabled || next.IsDefault) && !p.Configured() {
			return aiAudit{}, fail(connect.CodeFailedPrecondition, reasonAiProviderNotConfigured)
		}
		// All rows, in one order: two changes of the default cannot meet halfway.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM ai_providers ORDER BY key FOR UPDATE`); err != nil {
			return aiAudit{}, err
		}
		var old aiProviderRow
		if err := tx.QueryRow(ctx, `SELECT enabled, is_default FROM ai_providers WHERE key = $1`, p.Key()).
			Scan(&old.Enabled, &old.IsDefault); err != nil {
			return aiAudit{}, err
		}
		adminID := adminSessionFrom(ctx).AdminID
		if next.IsDefault {
			if _, err := tx.Exec(ctx, `UPDATE ai_providers SET is_default = false, updated_at = $2, updated_by = $3 WHERE is_default AND key <> $1`,
				p.Key(), now, adminID); err != nil {
				return aiAudit{}, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_providers SET enabled = $2, is_default = $3, updated_at = $4, updated_by = $5 WHERE key = $1`,
			p.Key(), next.Enabled, next.IsDefault, now, adminID); err != nil {
			return aiAudit{}, err
		}
		var err error
		res.Provider, err = aiProviderMessage(ctx, tx, p)
		return aiAudit{action: "update", objectType: "provider", objectID: p.Key(), old: old, new: next}, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *AdminService) CheckAiProvider(ctx context.Context, req *dentalv1.CheckAiProviderRequest) (*dentalv1.CheckAiProviderResponse, error) {
	p := s.d.aiProvider(req.GetId())
	if p == nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	if !s.d.AIGate.Open(ctx) {
		return nil, fail(connect.CodeFailedPrecondition, reasonAiDisabled)
	}
	if p.Configured() {
		_, err := p.Catalogue(ctx)
		if errors.Is(err, provider.ErrDisabled) {
			return nil, fail(connect.CodeFailedPrecondition, reasonAiDisabled)
		}
		if err := s.saveAiCheck(ctx, p, "check", err); err != nil {
			return nil, internal(err)
		}
	}
	message, err := aiProviderMessage(ctx, s.d.DB, p)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.CheckAiProviderResponse{Provider: message}, nil
}

// aiCheckResult is the audit's record of a connection check, or of a refresh that failed.
type aiCheckResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"` // provider.Category
}

// saveAiCheck stores how a call of the free catalogue endpoint ended (callErr nil: well).
func (s *AdminService) saveAiCheck(ctx context.Context, p provider.Provider, action string, callErr error) error {
	status, result := "configured", aiCheckResult{OK: true}
	if callErr != nil {
		slog.Warn("AI provider check failed", "provider", p.Key(), "error", callErr)
		status, result = "connection_error", aiCheckResult{Error: string(provider.Unavailable)}
		if failed, ok := errors.AsType[*provider.Error](callErr); ok {
			result.Error = string(failed.Category)
		}
	}
	now := s.d.Now()
	return pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE ai_providers SET last_check_status = $2, last_check_at = $3 WHERE key = $1`, p.Key(), status, now); err != nil {
			return err
		}
		return s.auditAI(ctx, tx, now, aiAudit{action: action, objectType: "provider", objectID: p.Key(), new: result})
	})
}
