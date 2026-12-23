package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/internal/ai/provider"
	"dental-server/internal/logging"
)

// The billing worker: puts the calls into the ledger that are not there yet, fetches their
// exact costs, and closes the month's drafts.

const (
	billingInterval = 30 * time.Second
	// Longer than a lookup, and than storing its results.
	billingTimeout  = 5 * time.Minute
	billingLookBack = 24 * time.Hour
	// The last turns of a month end within this time (D-101).
	statementDelay = 5 * time.Minute
)

// RunAiBilling works now and every 30 seconds until ctx is done. ready is asked first.
func RunAiBilling(ctx context.Context, d *Deps, ready func() error) {
	defer logging.LogPanic("AI billing")
	ticker := time.NewTicker(billingInterval)
	defer ticker.Stop()
	// Which calls are looked through for one without a ledger entry: all of them once, then
	// only new ones, because their number grows.
	var since time.Time
	for {
		if ready() == nil {
			started := d.Now()
			runCtx, cancel := context.WithTimeout(ctx, billingTimeout)
			err := d.runAiBilling(runCtx, since)
			cancel()
			if err == nil {
				since = started.Add(-billingLookBack)
			} else if ctx.Err() == nil {
				slog.Error("AI billing failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runAiBilling does what is due. It fails while another server process is doing it. One part that
// fails does not stop the others.
func (d *Deps) runAiBilling(ctx context.Context, since time.Time) error {
	conn, err := d.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	const lock = `hashtextextended('ai_billing', 0)`
	var mine bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+lock+`)`).Scan(&mine); err != nil {
		return err
	}
	if !mine {
		return errors.New("another process holds the billing lock")
	}
	defer func() {
		// Also when the time is over. A connection that cannot give the lock back is closed.
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(`+lock+`)`); err != nil {
			slog.Error("AI billing lock not returned", "error", err)
			_ = conn.Conn().Close(unlockCtx)
		}
	}()
	return errors.Join(d.billOpenCalls(ctx, since), d.fetchExactCosts(ctx), d.closeAiMonths(ctx))
}

// billOpenCalls puts finished calls into the ledger that are not in it: those whose server
// stopped in the middle, and those from before there was a ledger.
func (d *Deps) billOpenCalls(ctx context.Context, since time.Time) error {
	ids, err := unbilledCalls(ctx, d.DB, ` AND c.created_at >= $1 ORDER BY c.created_at`, since)
	if err != nil {
		return err
	}
	now := d.Now()
	var failed error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
			_, err := billCall(ctx, tx, id, now)
			return err
		}); err != nil {
			failed = errors.Join(failed, fmt.Errorf("bill call %s: %w", id, err))
		}
	}
	return failed
}

func unbilledCalls(ctx context.Context, q querier, rest string, args ...any) ([]pgtype.UUID, error) {
	rows, err := q.Query(ctx, `
		SELECT c.id FROM ai_provider_calls c WHERE c.status <> 'in_flight'
			AND NOT EXISTS (SELECT 1 FROM ai_ledger l WHERE l.provider_call_id = c.id AND l.entry_type = 'charge')`+rest, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
}

// ---- exact costs ----

// costBackoff is how long to wait after the n-th lookup of a call that gave nothing.
var costBackoff = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

const (
	// A cost is given up only after this many lookups, so that a time without lookups (AI
	// switched off, server stopped) loses none (AC-79).
	minCostLookups = 5
	// How long a claimed call is left alone, should the server stop in the middle.
	costLease = 2 * time.Minute
)

// queuedCost is a call that waits for its exact cost.
type queuedCost struct {
	callID    pgtype.UUID
	requestID string
	attempts  int
	createdAt time.Time
}

// fetchExactCosts asks each provider for the costs that are due, in one lookup.
func (d *Deps) fetchExactCosts(ctx context.Context) error {
	var failed error
	for _, p := range d.AIProviders {
		reporter, ok := p.(provider.CostReporter)
		if !ok || !p.Configured() || !d.AIGate.Open(ctx) {
			continue
		}
		failed = errors.Join(failed, d.fetchExactCostsOf(ctx, reporter))
	}
	return failed
}

func (d *Deps) fetchExactCostsOf(ctx context.Context, p provider.CostReporter) error {
	now := d.Now()
	rows, err := d.DB.Query(ctx, `
		UPDATE ai_cost_queue SET lease_until = $2, attempts = least(attempts + 1, 1000)
		WHERE provider_call_id IN (
			SELECT provider_call_id FROM ai_cost_queue
			WHERE provider_key = $1 AND next_attempt_at <= $3 AND (lease_until IS NULL OR lease_until < $3)
			ORDER BY next_attempt_at LIMIT $4 FOR UPDATE SKIP LOCKED)
		RETURNING provider_call_id, provider_request_id, attempts::bigint, created_at`, p.Key(), now.Add(costLease), now, provider.MaxCostLookup)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (c queuedCost, err error) {
		err = row.Scan(&c.callID, &c.requestID, &c.attempts, &c.createdAt)
		return c, err
	})
	if err != nil || len(due) == 0 {
		return err
	}
	ids := make([]string, len(due))
	for i, c := range due {
		ids[i] = c.requestID
	}
	costs, lookupErr := p.ExactCosts(ctx, ids)
	problem := costLookupProblem(lookupErr)
	if lookupErr != nil {
		slog.Warn("AI cost lookup failed", "provider", p.Key(), "calls", len(due), "error", lookupErr)
	}
	if problem == "" { // nothing was asked: it does not count
		_, err := d.DB.Exec(ctx, `UPDATE ai_cost_queue SET lease_until = NULL, attempts = greatest(attempts - 1, 0) WHERE provider_call_id = ANY ($1::uuid[])`, callIDs(due))
		return err
	}
	found := map[string]provider.ExactCost{}
	for _, cost := range costs {
		found[cost.RequestID] = cost
	}
	var giveUpSeconds int64
	if err := d.DB.QueryRow(ctx, `SELECT extract(epoch FROM reconcile_give_up_after)::bigint FROM ai_settings`).Scan(&giveUpSeconds); err != nil {
		return err
	}
	for _, c := range due {
		reason := problem
		if cost, ok := found[c.requestID]; ok {
			err := d.saveExactCost(ctx, c.callID, cost, now)
			if err == nil {
				continue
			}
			slog.Error("exact AI cost not stored", "call", c.callID, "error", err)
			reason = "invalid_response"
		}
		giveUp := c.attempts >= minCostLookups && now.Sub(c.createdAt) >= time.Duration(giveUpSeconds)*time.Second
		if err := d.postponeCost(ctx, c, reason, giveUp, now); err != nil {
			return err
		}
	}
	return nil
}

func callIDs(costs []queuedCost) []pgtype.UUID {
	ids := make([]pgtype.UUID, len(costs))
	for i, c := range costs {
		ids[i] = c.callID
	}
	return ids
}

// costLookupProblem is ai_cost_queue.last_error for the calls that the lookup did not answer.
// "": nothing was sent, because of the kill switch, the rate limit or the end of the server.
func costLookupProblem(err error) string {
	if err == nil {
		return "not_found"
	}
	failed, ok := errors.AsType[*provider.Error](err)
	if !ok {
		return ""
	}
	switch failed.Category {
	case provider.Cancelled:
		return ""
	case provider.RateLimited:
		if failed.Status == 0 {
			return ""
		}
		return "rate_limited"
	case provider.Unavailable, provider.Timeout, provider.Auth:
		return string(failed.Category)
	default:
		return "invalid_response"
	}
}

// saveExactCost stores what a call cost and lets it count, or holds it for an administrator.
func (d *Deps) saveExactCost(ctx context.Context, callID pgtype.UUID, cost provider.ExactCost, now time.Time) error {
	return pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		c, err := billCall(ctx, tx, callID, now)
		if err != nil {
			return err
		}
		if c.costStatus == "pending" {
			reasons, err := storeExactCost(ctx, tx, callID, cost, now)
			if err != nil {
				return err
			}
			if len(reasons) == 0 {
				err = acceptExactCost(ctx, tx, c, now)
			} else {
				_, err = tx.Exec(ctx, `UPDATE ai_provider_calls SET cost_status = 'held' WHERE id = $1`, callID)
			}
			if err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM ai_cost_queue WHERE provider_call_id = $1`, callID)
		return err
	})
}

// postponeCost plans the next lookup, or gives up: the estimate stays, marked as failed.
func (d *Deps) postponeCost(ctx context.Context, c queuedCost, reason string, giveUp bool, now time.Time) error {
	if !giveUp {
		wait := costBackoff[min(max(c.attempts, 1), len(costBackoff))-1]
		_, err := d.DB.Exec(ctx, `UPDATE ai_cost_queue SET next_attempt_at = $2, lease_until = NULL, last_error = $3 WHERE provider_call_id = $1`, c.callID, now.Add(wait), reason)
		return err
	}
	slog.Error("exact AI cost given up", "call", c.callID, "lookups", c.attempts, "last", reason)
	return pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE ai_provider_calls SET cost_status = 'failed' WHERE id = $1 AND cost_status = 'pending'`, c.callID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM ai_cost_queue WHERE provider_call_id = $1`, c.callID)
		return err
	})
}

// ---- months ----

// closeAiMonths makes the drafts of months that are over provisional: an administrator can
// finalize them then. Not while the clocks differ, because one of them may close a month
// too early (C-4).
func (d *Deps) closeAiMonths(ctx context.Context) error {
	agree, err := d.clocksAgree(ctx, d.DB)
	if err != nil {
		return err
	}
	if !agree {
		slog.Warn("AI statements are not closed: the clocks of the server and the database differ by more than a minute")
		return nil
	}
	now := d.Now()
	_, err = d.DB.Exec(ctx, `UPDATE ai_statements SET status = 'provisional', updated_at = $1 WHERE status = 'draft' AND period_end <= $2`, now, now.Add(-statementDelay))
	return err
}
