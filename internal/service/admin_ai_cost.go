package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	dentalv1 "dental-server/gen/dental/v1"
)

const (
	reasonAiUsageNotFound = "ai_usage_not_found"
	reasonAiCostNotHeld   = "ai_cost_not_held"
	reasonAiCostNegative  = "ai_cost_negative"
)

// aiCostAudit is a call's cost as in the audit.
type aiCostAudit struct {
	CostStatus  string   `json:"cost_status"`
	CostRials   string   `json:"provider_cost_rials"`
	ChargeRials string   `json:"charge_rials"`
	HeldRials   string   `json:"held_cost_rials,omitempty"`
	HeldFor     []string `json:"held_for,omitempty"`
}

func (c *billedCall) auditRow() aiCostAudit {
	return aiCostAudit{CostStatus: c.costStatus, CostRials: decimalText(rat(c.cost), 6), ChargeRials: decimalText(rat(c.charge), 6)}
}

// ResolveAiHeldCost lets a held exact cost count, or keeps the estimate.
func (s *AdminService) ResolveAiHeldCost(ctx context.Context, req *dentalv1.ResolveAiHeldCostRequest) (*dentalv1.ResolveAiHeldCostResponse, error) {
	id, ok := toUUID(req.GetUsageId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	res := &dentalv1.ResolveAiHeldCostResponse{}
	err := s.changeAI(ctx, req.GetReason(), func(tx pgx.Tx, now time.Time) (aiAudit, error) {
		record := aiAudit{action: "keep_estimate", objectType: "usage", objectID: id.String()}
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM ai_provider_calls WHERE id = $1`, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return record, fail(connect.CodeNotFound, reasonAiUsageNotFound)
		}
		if err != nil {
			return record, err
		}
		if status == "in_flight" {
			return record, fail(connect.CodeFailedPrecondition, reasonAiCostNotHeld)
		}
		c, err := billCall(ctx, tx, id, now) // locks it: the first of two decisions counts
		if err != nil {
			return record, err
		}
		if c.costStatus != "held" {
			return record, fail(connect.CodeFailedPrecondition, reasonAiCostNotHeld)
		}
		old := c.auditRow()
		if err := tx.QueryRow(ctx, `SELECT trim_scale(cost_rials)::text, hold_reasons FROM ai_provider_costs WHERE provider_call_id = $1`, id).
			Scan(&old.HeldRials, &old.HeldFor); err != nil {
			return record, err
		}
		if req.GetAccept() {
			if slices.Contains(old.HeldFor, "negative") {
				return record, fail(connect.CodeFailedPrecondition, reasonAiCostNegative)
			}
			record.action = "accept"
			err = acceptExactCost(ctx, tx, c, now)
		} else {
			c.costStatus = "estimated"
			_, err = tx.Exec(ctx, `UPDATE ai_provider_calls SET cost_status = 'estimated' WHERE id = $1`, id)
		}
		if err != nil {
			return record, err
		}
		record.old, record.new = old, c.auditRow()
		records, _, err := queryAiRecords(ctx, tx, ` AND c.id = $1`, id)
		if err == nil {
			res.Record = records[0]
		}
		return record, err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
