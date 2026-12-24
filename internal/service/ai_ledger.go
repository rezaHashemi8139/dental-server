package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/internal/ai/provider"
)

// The billing record: ai_ledger, the counters beside it, and the open statements its entries
// are on. An entry is only ever added. Each call is charged once and corrected at most once.
//
// Locks are always taken in the order: owner's month, balance, day, statement. Then no two of these
// transactions can wait for each other.

// errStatementClosed: the month's statement is final or void, so it takes no entry.
var errStatementClosed = errors.New("the month has no open statement")

// The names of the owner $1 as they are now; of a deleted one, as they were in his last turn.
const (
	aiOwnerNameSQL = `left(coalesce((SELECT full_name FROM users WHERE id = $1),
		(SELECT owner_name FROM ai_turns WHERE owner_user_id = $1 ORDER BY created_at DESC LIMIT 1), ''), 255)`
	aiOwnerUsernameSQL = `coalesce((SELECT username FROM users WHERE id = $1), '')`
)

// openAiStatement returns the owner's open statement of a month and keeps it open until the
// transaction ends. The first entry of a month creates its draft.
func openAiStatement(ctx context.Context, tx pgx.Tx, ownerID pgtype.UUID, month, now time.Time) (id pgtype.UUID, err error) {
	find := func() error {
		return tx.QueryRow(ctx, `
			SELECT id FROM ai_statements WHERE owner_user_id = $1 AND period_start = $2 AND status IN ('draft', 'provisional') FOR SHARE`,
			ownerID, month).Scan(&id)
	}
	if err = find(); !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	year, number, _ := persianMonth(month)
	start, end := persianMonthBounds(year, number)
	if _, err = tx.Exec(ctx, `
		INSERT INTO ai_statements (owner_user_id, owner_full_name, owner_username, jalali_year, jalali_month, period_start, period_end, status, created_at, updated_at)
		SELECT $1::uuid, `+aiOwnerNameSQL+`, `+aiOwnerUsernameSQL+`, $2::smallint, $3::smallint, $4::timestamptz, $5::timestamptz, 'draft', $6::timestamptz, $6::timestamptz
		WHERE NOT EXISTS (SELECT 1 FROM ai_statements WHERE owner_user_id = $1 AND period_start = $4)
		ON CONFLICT (owner_user_id, period_start) WHERE status <> 'void' DO NOTHING`,
		ownerID, year, number, start, end, now); err != nil {
		return id, err
	}
	if err = find(); errors.Is(err, pgx.ErrNoRows) {
		err = errStatementClosed
	}
	return id, err
}

// nextAiStatement returns the owner's oldest open statement of a month later than after, or
// else the one of the current month.
func nextAiStatement(ctx context.Context, tx pgx.Tx, ownerID pgtype.UUID, after, now time.Time) (id pgtype.UUID, month time.Time, err error) {
	err = tx.QueryRow(ctx, `
		SELECT id, period_start FROM ai_statements WHERE owner_user_id = $1 AND period_start > $2 AND status IN ('draft', 'provisional')
		ORDER BY period_start LIMIT 1 FOR SHARE`, ownerID, after).Scan(&id, &month)
	if !errors.Is(err, pgx.ErrNoRows) {
		return id, month, err
	}
	if month = billingMonth(now); !month.After(after) {
		return id, month, errStatementClosed
	}
	id, err = openAiStatement(ctx, tx, ownerID, month, now)
	return id, month, err
}

// creditAiBalance adds whole rials to one of the owner's balances: that of a clinic, or the
// shared one if there is none. Below 0 it takes them away.
func creditAiBalance(ctx context.Context, tx pgx.Tx, ownerID, clinicID pgtype.UUID, rials int64, now time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO ai_balances AS b (owner_user_id, clinic_id, credited_rials, updated_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (owner_user_id, clinic_id) DO UPDATE SET credited_rials = b.credited_rials + excluded.credited_rials, updated_at = excluded.updated_at`,
		ownerID, clinicID, rials, now)
	return err
}

// reserveAiBalance sets the worst case of a call aside: on the clinic's own balance if that
// covers it, or else on the shared one. It returns the clinic whose balance pays; not valid: the
// shared one.
func reserveAiBalance(ctx context.Context, tx pgx.Tx, ownerID, clinicID pgtype.UUID, charge string, now time.Time) (paidBy pgtype.UUID, err error) {
	for _, paidBy = range []pgtype.UUID{clinicID, {}} {
		tag, err := tx.Exec(ctx, `
			UPDATE ai_balances SET reserved_rials = reserved_rials + $3::numeric, updated_at = $4
			WHERE owner_user_id = $1 AND clinic_id IS NOT DISTINCT FROM $2::uuid AND credited_rials - charged_rials - reserved_rials >= $3::numeric`,
			ownerID, paidBy, charge, now)
		if err != nil || tag.RowsAffected() > 0 {
			return paidBy, err
		}
	}
	return pgtype.UUID{}, refuse(reasonAiBalanceEmpty)
}

// ledgerCredit is a top-up, credit or debit of an administrator.
type ledgerCredit struct {
	ownerID   pgtype.UUID
	clinicID  pgtype.UUID // whose own balance changes; not valid: the shared one
	kind      string      // the entry type
	amount    int64       // above 0: the owner owes more
	reason    string
	admin     pgtype.UUID
	requestID pgtype.UUID // booked once
}

// book puts the entry on the owner's oldest open statement and changes the balance.
func (c ledgerCredit) book(ctx context.Context, tx pgx.Tx, now time.Time) (id, statement pgtype.UUID, month time.Time, err error) {
	if err = creditAiBalance(ctx, tx, c.ownerID, c.clinicID, -c.amount, now); err != nil {
		return id, statement, month, err
	}
	if statement, month, err = nextAiStatement(ctx, tx, c.ownerID, time.Time{}, now); err != nil {
		return id, statement, month, err
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO ai_ledger (owner_user_id, period_start, entry_type, charge_rials, reason, created_by, occurred_at, created_at, request_id, balance_clinic_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9) RETURNING id`, c.ownerID, month, c.kind, c.amount, c.reason, c.admin, now, c.requestID, c.clinicID).Scan(&id)
	return id, statement, month, err
}

// billedCall is a finished call whose charge is in the ledger.
type billedCall struct {
	id, ownerID  pgtype.UUID
	createdAt    time.Time
	status       string
	costStatus   string
	cost, charge string // rials, as they count now
	pricing      aiPricing
}

// billCall puts a finished call into the ledger and moves the counters from its worst case to
// what it cost, unless that was done before. It locks the call's counters, so that everything
// about the call's money happens one after the other.
func billCall(ctx context.Context, tx pgx.Tx, id pgtype.UUID, now time.Time) (*billedCall, error) {
	c := &billedCall{id: id}
	if err := tx.QueryRow(ctx, `SELECT owner_user_id, created_at FROM ai_provider_calls WHERE id = $1`, id).Scan(&c.ownerID, &c.createdAt); err != nil {
		return nil, err
	}
	month, day := billingMonth(c.createdAt), billingDay(c.createdAt)
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO ai_owner_month_spend (owner_user_id, period_start, updated_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, []any{c.ownerID, month, now}},
		{`SELECT 1 FROM ai_owner_month_spend WHERE owner_user_id = $1 AND period_start = $2 FOR UPDATE`, []any{c.ownerID, month}},
		{`INSERT INTO ai_balances (owner_user_id, clinic_id, updated_at) SELECT owner_user_id, balance_clinic_id, $2::timestamptz FROM ai_provider_calls WHERE id = $1
			ON CONFLICT DO NOTHING`, []any{id, now}},
		{`SELECT 1 FROM ai_balances b JOIN ai_provider_calls c ON c.owner_user_id = b.owner_user_id AND c.balance_clinic_id IS NOT DISTINCT FROM b.clinic_id
			WHERE c.id = $1 FOR UPDATE OF b`, []any{id}},
		{`INSERT INTO ai_daily_spend (day, updated_at) VALUES ($1::date, $2) ON CONFLICT DO NOTHING`, []any{day, now}},
		{`SELECT 1 FROM ai_daily_spend WHERE day = $1::date FOR UPDATE`, []any{day}},
	} {
		if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
			return nil, err
		}
	}
	version := new(aiPricingVersion)
	var billed bool
	if err := tx.QueryRow(ctx, `
		SELECT c.status, coalesce(c.cost_status, ''), coalesce(c.cost_rials, 0)::text, coalesce(c.charge_rials, 0)::text,
			EXISTS (SELECT 1 FROM ai_ledger l WHERE l.provider_call_id = c.id AND l.entry_type = 'charge'), `+aiPricingFields+`
		FROM ai_provider_calls c JOIN ai_pricing_versions v ON v.id = c.pricing_version_id WHERE c.id = $1`, id).
		Scan(append([]any{&c.status, &c.costStatus, &c.cost, &c.charge, &billed}, version.fields()...)...); err != nil {
		return nil, err
	}
	c.pricing = version.pricing
	if c.status == "in_flight" {
		return nil, fmt.Errorf("call %s is still running", id)
	}
	if billed {
		return c, nil
	}
	// Every reservation was added in full. Never below 0 all the same: a counter that refuses
	// its update would keep the call out of the ledger for good.
	if _, err := tx.Exec(ctx, `
		UPDATE ai_owner_month_spend s SET reserved_charge_rials = greatest(s.reserved_charge_rials - c.reserved_charge_rials, 0),
			charge_rials = s.charge_rials + c.charge_rials, cost_rials = s.cost_rials + c.cost_rials, updated_at = $3
		FROM ai_provider_calls c WHERE c.id = $1 AND s.owner_user_id = c.owner_user_id AND s.period_start = $2`, id, month, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ai_balances b SET reserved_rials = greatest(b.reserved_rials - c.reserved_charge_rials, 0),
			charged_rials = b.charged_rials + c.charge_rials, updated_at = $2
		FROM ai_provider_calls c WHERE c.id = $1 AND b.owner_user_id = c.owner_user_id AND b.clinic_id IS NOT DISTINCT FROM c.balance_clinic_id`, id, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ai_daily_spend s SET reserved_cost_rials = greatest(s.reserved_cost_rials - c.reserved_cost_rials, 0),
			cost_rials = s.cost_rials + c.cost_rials, updated_at = $3
		FROM ai_provider_calls c WHERE c.id = $1 AND s.day = $2::date`, id, day, now); err != nil {
		return nil, err
	}
	if _, err := openAiStatement(ctx, tx, c.ownerID, month, now); err != nil {
		return nil, fmt.Errorf("charge of call %s: %w", id, err)
	}
	return c, c.addEntry(ctx, tx, "charge", month, pgtype.Timestamptz{}, c.charge, c.cost, now)
}

// addEntry adds a ledger entry about the call, with the exchange rate that the call has now.
func (c *billedCall) addEntry(ctx context.Context, tx pgx.Tx, kind string, month time.Time, from pgtype.Timestamptz, charge, cost string, now time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO ai_ledger (owner_user_id, period_start, entry_type, charge_rials, provider_cost_rials, provider_call_id, turn_id, subscription_id, clinic_id,
			installation_id, user_id, model_id, task_type, pricing_version_id, model_price_id, rials_per_usd, rate_source, from_period_start, occurred_at, created_at)
		SELECT owner_user_id, $2::timestamptz, $3::text, $4::numeric, $5::numeric, id, turn_id, subscription_id, clinic_id,
			installation_id, user_id, model_id, task_type, pricing_version_id, model_price_id, rials_per_usd, rate_source, $6::timestamptz, created_at, $7::timestamptz
		FROM ai_provider_calls WHERE id = $1`, c.id, month, kind, charge, cost, from, now)
	return err
}

// exactCharge is what the owner is charged once the exact cost is known. current is the
// charge so far: a failed call is free, and custom rates do not follow the cost.
func (p aiPricing) exactCharge(cost *big.Rat, succeeded bool, current string) *big.Rat {
	if !succeeded || p.mode == "custom_rates" {
		return rat(current)
	}
	charge, _ := p.charge(cost, aiUse{})
	return charge
}

// storeExactCost keeps the provider's figures of a call as they are and returns why they may
// not count before an administrator agrees; none: they may (contract 6.4). The amounts get
// the types of their columns first, so that the database finds the same rate.
func storeExactCost(ctx context.Context, tx pgx.Tx, id pgtype.UUID, cost provider.ExactCost, now time.Time) (reasons []string, err error) {
	err = tx.QueryRow(ctx, `
		WITH given AS (
			SELECT c.id, c.est_cost_rials AS estimate, r.rials_per_usd AS admin_rate, $2::numeric(28,12) AS amount, nullif($3::text, '')::numeric(28,12) AS paid_unit,
				$4::numeric(28,6) AS irt, $5::numeric(28,6) AS grant_irt, $6::text AS currency,
				CASE WHEN $7::text ~ '^[a-z_]{0,32}$' THEN $7::text ELSE 'other' END AS source
			FROM ai_provider_calls c JOIN ai_exchange_rates r ON r.id = c.admin_rate_id WHERE c.id = $1
		), sourced AS (
			SELECT *, least(amount, irt, grant_irt) >= 0 AND amount > 0 AND irt + grant_irt >= 20 AND source <> 'credit' AS own_rate FROM given
		), costed AS (
			SELECT *, (CASE WHEN own_rate THEN (irt + grant_irt) * 10 ELSE round(amount * admin_rate, 6) END)::numeric(28,6) AS cost FROM sourced
		), rated AS (
			SELECT *, CASE WHEN own_rate THEN round(cost / amount, 6) ELSE admin_rate END AS rate FROM costed
		)
		INSERT INTO ai_provider_costs (provider_call_id, amount_usd, currency, paid_unit, paid_irt, paid_grant_irt, paid_source, rate_source, rials_per_usd, cost_rials,
			hold_reasons, fetched_at)
		SELECT id, amount, currency, paid_unit, irt, grant_irt, source, CASE WHEN own_rate THEN 'provider' ELSE 'admin' END, rate, cost,
			array_remove(ARRAY[
				CASE WHEN least(amount, irt, grant_irt) < 0 THEN 'negative' END,
				CASE WHEN cost > 10 * estimate THEN 'over_estimate' END,
				CASE WHEN own_rate AND abs(rate - admin_rate) * 100 > admin_rate * (SELECT provider_rate_band_percent FROM ai_settings) THEN 'rate_outside_band' END,
				CASE WHEN source = 'credit' AND irt + grant_irt > 0 THEN 'mixed_payment' END,
				CASE WHEN amount = 0 AND irt + grant_irt > 0 THEN 'no_unit' END,
				CASE WHEN source NOT IN ('credit', 'credit_package', 'grant', 'balance') THEN 'unknown_source' END], NULL), $8
		FROM rated
		RETURNING hold_reasons`,
		id, cost.Unit, cost.PaidUnit, cost.PaidIRT, cost.PaidGrantIRT, cost.Currency, cost.Source, now).Scan(&reasons)
	return reasons, err
}

// acceptExactCost makes the stored exact cost of a call count: on the call, on the counters of
// its own month and day, and as one correction in the ledger. A month that is closed keeps
// its statement; the difference goes to the owner's next one (AC-84).
func acceptExactCost(ctx context.Context, tx pgx.Tx, c *billedCall, now time.Time) error {
	var cost string
	if err := tx.QueryRow(ctx, `SELECT cost_rials::text FROM ai_provider_costs WHERE provider_call_id = $1`, c.id).Scan(&cost); err != nil {
		return err
	}
	charge := c.pricing.exactCharge(rat(cost), c.status == "succeeded", c.charge).FloatString(6)
	if _, err := tx.Exec(ctx, `
		UPDATE ai_provider_calls c SET cost_status = 'exact', cost_rials = x.cost_rials, charge_rials = $2::numeric, rials_per_usd = x.rials_per_usd, rate_source = x.rate_source
		FROM ai_provider_costs x WHERE c.id = $1 AND x.provider_call_id = c.id`, c.id, charge); err != nil {
		return err
	}
	moreCost, moreCharge := new(big.Rat).Sub(rat(cost), rat(c.cost)), new(big.Rat).Sub(rat(charge), rat(c.charge))
	c.costStatus, c.cost, c.charge = "exact", cost, charge
	if moreCost.Sign() == 0 && moreCharge.Sign() == 0 {
		return nil
	}
	month := billingMonth(c.createdAt)
	if _, err := tx.Exec(ctx, `
		UPDATE ai_owner_month_spend SET charge_rials = charge_rials + $3::numeric, cost_rials = cost_rials + $4::numeric, updated_at = $5
		WHERE owner_user_id = $1 AND period_start = $2`, c.ownerID, month, moreCharge.FloatString(6), moreCost.FloatString(6), now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ai_balances b SET charged_rials = b.charged_rials + $2::numeric, updated_at = $3
		FROM ai_provider_calls c WHERE c.id = $1 AND b.owner_user_id = c.owner_user_id AND b.clinic_id IS NOT DISTINCT FROM c.balance_clinic_id`,
		c.id, moreCharge.FloatString(6), now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_daily_spend SET cost_rials = cost_rials + $2::numeric, updated_at = $3 WHERE day = $1::date`,
		billingDay(c.createdAt), moreCost.FloatString(6), now); err != nil {
		return err
	}
	_, err := openAiStatement(ctx, tx, c.ownerID, month, now)
	if err == nil {
		return c.addEntry(ctx, tx, "cost_correction", month, pgtype.Timestamptz{}, moreCharge.FloatString(6), moreCost.FloatString(6), now)
	}
	if !errors.Is(err, errStatementClosed) {
		return err
	}
	if moreCharge.Sign() == 0 {
		return nil // nothing to bill; the call shows its exact cost
	}
	_, next, err := nextAiStatement(ctx, tx, c.ownerID, month, now)
	if err != nil {
		return err
	}
	return c.addEntry(ctx, tx, "late_correction", next, pgtype.Timestamptz{Time: month, Valid: true}, moreCharge.FloatString(6), moreCost.FloatString(6), now)
}
