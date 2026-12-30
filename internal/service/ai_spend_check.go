package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/internal/ai/provider"
)

// The spend check (AC-124): compares the balance and the transactions of the AI account with
// our own calls. Money that is missing, or a transaction we did not make, means that someone
// else has the key. Above the limit the check switches AI off. The provider's exchange rate comes
// with the balance (ai_account.go).

const (
	// How often the worker looks whether a check is due. The first one after AI was switched on
	// has to run within a minute.
	spendCheckTick = 30 * time.Second
	// For the provider's answers: up to 20 pages at 3 requests a minute, and the lookups.
	spendCheckTimeout = 15 * time.Minute
	// The provider lists a call up to 30 seconds late, and the clocks can differ (K-18).
	spendListDelay = 2 * time.Minute
	// The most the provider lists.
	maxSpendHours = 720
	maxSpendPages = 20
	// How far from the start of its call a transaction with our identifier may be.
	spendMatchBefore = time.Minute
	spendMatchAfter  = 5 * time.Minute
	// So many refused checks in a row switch AI off.
	maxBlockedChecks = 4

	spendRefused     = "refused"
	spendRateLimited = "rate_limited"
	spendUnavailable = "unavailable"
)

// RunAiSpendChecks makes the checks that are due until ctx is done. ready is asked first.
func RunAiSpendChecks(ctx context.Context, d *Deps, ready func() error) {
	ticker := time.NewTicker(spendCheckTick)
	defer ticker.Stop()
	for {
		if ready() == nil {
			if err := guarded("AI spend check", func() error { return d.runDueSpendCheck(ctx) }); err != nil && ctx.Err() == nil {
				slog.Error("AI spend check failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Deps) runDueSpendCheck(ctx context.Context) error {
	next, err := d.nextSpendCheck(ctx, d.DB)
	if err != nil || !next.Valid || next.Time.After(d.Now()) {
		return err
	}
	// Longer than the provider may take, for the database after it.
	ctx, cancel := context.WithTimeout(ctx, spendCheckTimeout+billingTimeout)
	defer cancel()
	_, err = d.checkSpend(ctx, pgtype.UUID{}, nil)
	if errors.Is(err, errTaskBusy) || errors.Is(err, provider.ErrDisabled) {
		return nil // an administrator's check is running, or AI was switched off meanwhile
	}
	return err
}

// nextSpendCheck is when the next check is due: at once when there was none since AI was
// switched on. Not valid while there is nothing to check.
func (d *Deps) nextSpendCheck(ctx context.Context, q querier) (next pgtype.Timestamptz, err error) {
	if p := d.accountReporter(); p == nil || !p.Configured() {
		return next, nil
	}
	var enabled bool
	var last pgtype.Timestamptz
	var minutes int64
	now := d.Now()
	// After the clock was set back, a check or the switch can seem to be in the future. Such a
	// check would hold up the next one, and such a switch would ask for a check every time.
	if err := q.QueryRow(ctx, `
		SELECT ai_enabled, spend_check_interval_minutes::bigint,
			(SELECT max(checked_at) FROM ai_spend_checks WHERE checked_at <= $1 AND (ai_switched_at > $1 OR checked_at >= coalesce(ai_switched_at, '-infinity')))
		FROM ai_settings`, now).Scan(&enabled, &minutes, &last); err != nil || !enabled {
		return next, err
	}
	if !last.Valid {
		return pgtype.Timestamptz{Time: now, Valid: true}, nil
	}
	return pgtype.Timestamptz{Time: last.Time.Add(time.Duration(minutes) * time.Minute), Valid: true}, nil
}

// accountReporter is the provider whose account is checked, or nil.
func (d *Deps) accountReporter() provider.AccountReporter {
	for _, p := range d.AIProviders {
		if reporter, ok := p.(provider.AccountReporter); ok {
			return reporter
		}
	}
	return nil
}

// spendCheck is a check while it is made.
type spendCheck struct {
	at                    time.Time // when the balance was read
	balance               provider.Balance
	errorCategory         string // why there is no balance
	listError             string // why there is no list
	previousAt            pgtype.Timestamptz
	previousBalance       string
	from, to              pgtype.Timestamptz // the window of the list
	capped                bool
	ours                  []matchedCall
	foreign               int
	foreignCost           *big.Rat
	unexplained, dayTotal *big.Rat
}

// matchedCall is a call of ours whose reply was lost, found in the provider's list.
type matchedCall struct {
	callID        pgtype.UUID
	transactionID string
}

// checkSpend makes a check, for an administrator or (admin not valid) for the worker, and
// returns its id. audit runs in the transaction that stores it. Nothing is stored when AI is
// off or the server stops.
func (d *Deps) checkSpend(ctx context.Context, admin pgtype.UUID, audit func(tx pgx.Tx, id pgtype.UUID, now time.Time) error) (id pgtype.UUID, err error) {
	p := d.accountReporter()
	if p == nil || !p.Configured() {
		return id, provider.ErrNotConfigured
	}
	if !d.AIGate.Open(ctx) {
		return id, provider.ErrDisabled
	}
	err = d.alone(ctx, "ai_spend_check", func() error {
		c := &spendCheck{foreignCost: new(big.Rat)}
		if err := d.DB.QueryRow(ctx, `
			SELECT (SELECT window_to FROM ai_spend_checks WHERE window_to IS NOT NULL AND checked_at <= $1 ORDER BY checked_at DESC, id DESC LIMIT 1), b.checked_at, coalesce(b.balance_rials::text, '')
			FROM (SELECT 1) one LEFT JOIN LATERAL (
				SELECT checked_at, balance_rials FROM ai_spend_checks WHERE balance_rials IS NOT NULL AND checked_at <= $1
				ORDER BY checked_at DESC, id DESC LIMIT 1) b ON true`, d.Now()).
			Scan(&c.from, &c.previousAt, &c.previousBalance); err != nil {
			return err
		}
		// Only for the provider: what is known when the time is over is still judged and stored.
		askCtx, cancel := context.WithTimeout(ctx, spendCheckTimeout)
		defer cancel()
		c.balance, err = p.Balance(askCtx)
		c.at = d.Now()
		if c.errorCategory, err = spendCheckProblem("balance", err); err != nil {
			return err
		}
		if c.errorCategory != "" {
			c.from = pgtype.Timestamptz{}
		} else {
			c.to = pgtype.Timestamptz{Time: c.at.Add(-spendListDelay), Valid: true}
			// Two checks close together, or a clock that was set back: nothing to list yet.
			if c.from.Valid && c.to.Time.Before(c.from.Time) {
				c.to = c.from
			}
			// The first check ever has nothing to compare with.
			if c.previousAt.Valid && c.from.Valid {
				if err := d.compareTransactions(ctx, askCtx, p, c); err != nil {
					return err
				}
			}
		}
		id, err = d.saveSpendCheck(ctx, p, c, admin, audit)
		return err
	})
	return id, err
}

// spendCheckProblem is the category as it is stored, "" for none. An error without one means
// that nothing was learned: AI was switched off, or the server stops.
func spendCheckProblem(what string, err error) (string, error) {
	if err == nil {
		return "", nil
	}
	failed, ok := errors.AsType[*provider.Error](err)
	if !ok || failed.Category == provider.Cancelled {
		return "", err
	}
	slog.Warn("AI account: the provider did not answer", "asked", what, "error", err)
	switch failed.Category {
	case provider.RateLimited:
		return spendRateLimited, nil
	case provider.Auth:
		return spendRefused, nil
	default:
		return spendUnavailable, nil
	}
}

// compareTransactions lists what the provider counted in the window, and finds what is not ours.
func (d *Deps) compareTransactions(ctx, askCtx context.Context, p provider.AccountReporter, c *spendCheck) error {
	// One hour more: the provider counts from its own now.
	hours := int(math.Ceil(c.at.Sub(c.from.Time).Hours())) + 1
	// Older transactions are not listed any more: the check must not look as if it had seen them.
	tooOld := hours > maxSpendHours
	hours = min(hours, maxSpendHours)
	seen := map[string]bool{}
	var list []provider.Transaction
	for page := 1; ; page++ {
		result, err := p.Transactions(askCtx, hours, page)
		if c.listError, err = spendCheckProblem("list", err); err != nil {
			return err
		}
		if c.listError != "" {
			c.to = pgtype.Timestamptz{}
			return nil
		}
		for _, t := range result.Transactions {
			// A new call moves the pages, and an entry comes again.
			if key := strings.ToLower(t.ID); !seen[key] && !t.At.Before(c.from.Time) && t.At.Before(c.to.Time) {
				seen[key] = true
				list = append(list, t)
			}
		}
		if !result.More || page == maxSpendPages {
			c.capped = result.More || tooOld
			break
		}
	}
	foreign, err := d.foreignTransactions(ctx, p.Key(), list, c)
	if err != nil || len(foreign) == 0 {
		return err
	}
	c.foreign = len(foreign)
	cost := new(big.Rat)
	var rate string
	if err := d.DB.QueryRow(ctx, `
		SELECT coalesce((SELECT rials_per_usd FROM ai_exchange_rates WHERE valid_from <= $1 ORDER BY valid_from DESC, id DESC LIMIT 1), 0)::text`, c.at).Scan(&rate); err != nil {
		return err
	}
	found := 0
	for ids := range slices.Chunk(foreign, provider.MaxCostLookup) {
		costs, err := p.TransactionCosts(askCtx, ids)
		if c.listError, err = spendCheckProblem("costs", err); err != nil {
			return err
		}
		if c.listError != "" {
			// The transactions are reported now; the next check covers this time again, for their cost.
			c.to = pgtype.Timestamptz{}
			return nil
		}
		for _, x := range costs {
			found++
			cost.Add(cost, foreignCostRials(x, rate))
		}
	}
	if found < len(foreign) {
		slog.Warn("AI spend check: the cost of some foreign transactions is not known", "foreign", len(foreign), "without_cost", len(foreign)-found)
	}
	if cost.Cmp(maxSpendRials) > 0 {
		cost = maxSpendRials
	}
	c.foreignCost = asStored(cost)
	return nil
}

// More rials than there are; the columns hold 10^22.
var maxSpendRials = rat("1e21")

// asStored rounds an amount as its column does. The database checks a trip against the stored
// amounts, so the decision must not see more digits than it.
func asStored(rials *big.Rat) *big.Rat { return rat(rials.FloatString(6)) }

// foreignCostRials is what a transaction took from the account: the toman paid, or else its
// dollar amount at the rate in force. Never below 0, so that nothing hides another one.
func foreignCostRials(cost provider.ExactCost, rate string) *big.Rat {
	paid := new(big.Rat).Add(rat(cost.PaidIRT), rat(cost.PaidGrantIRT))
	value := paid.Mul(paid, big.NewRat(10, 1))
	if value.Sign() == 0 {
		value = new(big.Rat).Mul(rat(cost.Unit), rat(rate))
	}
	if value.Sign() < 0 {
		return new(big.Rat)
	}
	return value
}

// foreignTransactions returns the ids in the list that belong to no call of ours. The
// provider's own id decides. Our identifier counts only for a call without that id, because its
// reply was lost: once, and near its start. Whoever has the key can read and copy it (SEC-018).
func (d *Deps) foreignTransactions(ctx context.Context, providerKey string, list []provider.Transaction, c *spendCheck) ([]string, error) {
	slices.SortFunc(list, func(a, b provider.Transaction) int { return a.At.Compare(b.At) })
	var ids []string
	var identifiers []pgtype.UUID
	for _, t := range list {
		ids = append(ids, t.ID, strings.ToLower(t.ID))
		var identifier pgtype.UUID
		if identifier.Scan(t.SafetyIdentifier) == nil {
			identifiers = append(identifiers, identifier)
		}
	}
	rows, err := d.DB.Query(ctx, `SELECT lower(provider_request_id) FROM ai_provider_calls WHERE provider_key = $1 AND provider_request_id = ANY ($2::text[])`, providerKey, ids)
	if err != nil {
		return nil, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, id := range known {
		ours[id] = true
	}
	type lostCall struct {
		id      pgtype.UUID
		started time.Time
	}
	lost := map[pgtype.UUID]lostCall{}
	if rows, err = d.DB.Query(ctx, `
		SELECT client_request_id, id, created_at FROM ai_provider_calls
		WHERE client_request_id = ANY ($2::uuid[]) AND provider_key = $1 AND provider_request_id IS NULL`, providerKey, identifiers); err != nil {
		return nil, err
	}
	var identifier pgtype.UUID
	var call lostCall
	if _, err := pgx.ForEachRow(rows, []any{&identifier, &call.id, &call.started}, func() error {
		lost[identifier] = call
		return nil
	}); err != nil {
		return nil, err
	}
	var foreign []string
	for _, t := range list {
		if ours[strings.ToLower(t.ID)] {
			continue
		}
		var identifier pgtype.UUID
		if identifier.Scan(t.SafetyIdentifier) == nil {
			if call, ok := lost[identifier]; ok && !t.At.Before(call.started.Add(-spendMatchBefore)) && !t.At.After(call.started.Add(spendMatchAfter)) {
				delete(lost, identifier)
				c.ours = append(c.ours, matchedCall{callID: call.id, transactionID: t.ID})
				continue
			}
		}
		foreign = append(foreign, t.ID)
	}
	return foreign, nil
}

// recordedCosts is what each of our calls cost that was completed after $1 and until $2. A cost
// that is held or was rejected counts as the provider stated it: that money left the account.
const recordedCosts = `
	SELECT c.completed_at, CASE WHEN x.cost_rials > 0 THEN x.cost_rials ELSE c.cost_rials END AS cost
	FROM ai_provider_calls c LEFT JOIN ai_provider_costs x ON x.provider_call_id = c.id
	WHERE c.created_at > $1::timestamptz - interval '1 day' AND c.created_at <= $2::timestamptz AND c.completed_at > $1 AND c.completed_at <= $2`

// saveSpendCheck judges a check and stores it. When it switches AI off, that and both audit
// records are one transaction with it.
func (d *Deps) saveSpendCheck(ctx context.Context, p provider.Provider, c *spendCheck, admin pgtype.UUID, audit func(tx pgx.Tx, id pgtype.UUID, now time.Time) error) (id pgtype.UUID, err error) {
	now := d.Now()
	tripReason, refusedRate := "", ""
	var alerts []string
	err = pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		var enabled bool
		var switched time.Time
		var margin, floor, trip *int64
		// Locked: an administrator may be using the switch.
		if err := tx.QueryRow(ctx, `
			SELECT ai_enabled, coalesce(ai_switched_at, '2000-01-01'), spend_alarm_margin_rials, balance_floor_rials, unexplained_spend_trip_rials
			FROM ai_settings FOR UPDATE`).Scan(&enabled, &switched, &margin, &floor, &trip); err != nil {
			return err
		}
		if err := keepMatchedCalls(ctx, tx, p.Key(), c.ours, now); err != nil {
			return err
		}
		if c.errorCategory == "" {
			var err error
			if refusedRate, err = keepExchangeRate(ctx, tx, p.Name(), c.balance.TomanPerUSD, c.at); err != nil {
				return err
			}
		}
		var balance, drop, recorded *string
		if c.errorCategory == "" {
			rials := asStored(new(big.Rat).Mul(rat(c.balance.IRT), big.NewRat(10, 1)))
			balance = new(rials.FloatString(6))
			c.unexplained, c.dayTotal = c.foreignCost, new(big.Rat)
			if c.previousAt.Valid {
				fall := new(big.Rat).Sub(rat(c.previousBalance), rials)
				drop = new(fall.FloatString(6))
				var cost string
				if err := tx.QueryRow(ctx, `SELECT coalesce(sum(cost), 0)::text FROM (`+recordedCosts+`) k`, c.previousAt, c.at).Scan(&cost); err != nil {
					return err
				}
				recorded = &cost
				gap := new(big.Rat).Sub(fall, rat(cost))
				if gap.Sub(gap, limitRat(margin)); gap.Cmp(c.unexplained) > 0 {
					c.unexplained = gap
				}
			}
			var err error
			if c.dayTotal, err = unexplainedInDay(ctx, tx, c, drop, switched, margin); err != nil {
				return err
			}
			if floor != nil && rials.Cmp(limitRat(floor)) < 0 {
				alerts = append(alerts, "balance_low")
			}
			if c.unexplained.Sign() > 0 || c.dayTotal.Sign() > 0 {
				alerts = append(alerts, "spend_unexplained")
			}
			if c.foreign > 0 {
				alerts = append(alerts, "foreign_transaction")
			}
			if c.listError != "" {
				alerts = append(alerts, "list_failed")
			}
			if c.capped {
				alerts = append(alerts, "list_capped")
			}
		} else {
			c.unexplained, c.dayTotal = new(big.Rat), new(big.Rat)
		}

		var err error
		if tripReason, err = spendTripReason(ctx, tx, c, switched, trip); err != nil {
			return err
		}
		outcome := "ok"
		switch {
		case tripReason != "":
			outcome = "tripped"
			alerts = append(alerts, "kill_switch_tripped")
		case c.errorCategory != "":
			outcome = "failed"
		case len(alerts) > 0:
			outcome = "alert"
		}
		runBy := "system"
		if admin.Valid {
			runBy = "admin"
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO ai_spend_checks (checked_at, outcome, run_by, run_by_id, balance_rials, balance_usd, balance_drop_rials, recorded_cost_rials, error_category,
				window_from, window_to, list_error, foreign_transactions, foreign_cost_rials, unexplained_rials, unexplained_24h_rials, margin_rials,
				balance_floor_rials, trip_rials, trip_reason, alerts)
			VALUES ($1, $2, $3, $4, $5::numeric, nullif($6::text, '')::numeric, $7::numeric, $8::numeric, nullif($9::text, ''), $10, $11,
				nullif($12::text, ''), $13, $14::numeric, $15::numeric, $16::numeric, $17, $18, $19, nullif($20::text, ''), coalesce($21::text[], '{}'))
			RETURNING id`,
			c.at, outcome, runBy, admin, balance, c.balance.USD, drop, recorded, c.errorCategory, c.from, c.to, c.listError, c.foreign, c.foreignCost.FloatString(6),
			c.unexplained.FloatString(6), c.dayTotal.FloatString(6), margin, floor, trip, tripReason, alerts).Scan(&id); err != nil {
			return err
		}
		if audit != nil {
			if err := audit(tx, id, now); err != nil {
				return err
			}
		}
		if tripReason == "" {
			return nil
		}
		return tripKillSwitch(ctx, tx, id, tripReason, enabled, now)
	})
	if err == nil && c.errorCategory == "" {
		d.aiAccount.note(newAccountReading(c.balance, refusedRate, c.at), now)
	}
	if tripReason != "" {
		// Also after an error: a commit whose answer was lost may still have happened.
		d.AIGate.Changed()
		slog.Error("AI spend check switched AI off", "check", id, "reason", tripReason, "error", err)
	} else if len(alerts) > 0 {
		slog.Warn("AI spend check", "check", id, "alerts", alerts)
	}
	return id, err
}

// limitRat reads a threshold. A margin that is not set is 0: every difference is reported.
func limitRat(value *int64) *big.Rat {
	if value == nil {
		return new(big.Rat)
	}
	return new(big.Rat).SetInt64(*value)
}

// keepMatchedCalls stores the provider's id on calls whose reply was lost, so that each is found
// only once, and lets their exact cost be asked for. They stay free for the owner.
func keepMatchedCalls(ctx context.Context, tx pgx.Tx, providerKey string, calls []matchedCall, now time.Time) error {
	for _, m := range calls {
		// Not a call that is still open: after a crash it is settled later, and keeps its worst case.
		if _, err := tx.Exec(ctx, `
			WITH matched AS (
				UPDATE ai_provider_calls SET provider_request_id = $2, cost_status = 'pending'
				WHERE id = $1 AND status <> 'in_flight' AND provider_request_id IS NULL AND cost_status = 'estimated' RETURNING id)
			INSERT INTO ai_cost_queue (provider_call_id, provider_key, provider_request_id, next_attempt_at, created_at)
			SELECT id, $3, $2, $4, $4 FROM matched`, m.callID, m.transactionID, providerKey, now); err != nil {
			return err
		}
	}
	return nil
}

// unexplainedInDay is what is missing over the last 24 hours since AI was switched on, this
// check included and the first one not (db-design, flow 9): a slow theft stays under the
// margin in each check. What our calls cost is read again, because the exact costs came later. They are read once
// for all checks, because ai_settings is locked meanwhile (DBA-032).
func unexplainedInDay(ctx context.Context, tx pgx.Tx, c *spendCheck, drop *string, switched time.Time, margin *int64) (*big.Rat, error) {
	since := c.at.Add(-24 * time.Hour)
	if switched.After(since) {
		since = switched
	}
	var total string
	err := tx.QueryRow(ctx, `
		WITH costs AS MATERIALIZED (`+recordedCosts+`
		), checks AS (
			SELECT checked_at, balance_drop_rials, foreign_cost_rials, lag(checked_at) OVER (ORDER BY checked_at) AS previous_at
			FROM (SELECT checked_at, balance_drop_rials, foreign_cost_rials FROM ai_spend_checks WHERE balance_rials IS NOT NULL AND checked_at BETWEEN $1 AND $2
				UNION ALL SELECT $2::timestamptz, $3::numeric, $4::numeric) k
			WHERE checked_at >= $1
		), gaps AS MATERIALIZED (
			SELECT foreign_cost_rials, balance_drop_rials - coalesce((SELECT sum(cost) FROM costs WHERE completed_at > k.previous_at AND completed_at <= k.checked_at), 0) AS gap
			FROM checks k WHERE previous_at IS NOT NULL
		)
		SELECT greatest(sum(foreign_cost_rials), sum(CASE WHEN gap < -$5::numeric THEN 0 ELSE gap END) - $5::numeric, 0)::text FROM gaps`,
		since, c.at, drop, c.foreignCost.FloatString(6), limitRat(margin).FloatString(0)).Scan(&total)
	return rat(total), err
}

// spendTripReason says why this check switches AI off: "" when it does not.
func spendTripReason(ctx context.Context, tx pgx.Tx, c *spendCheck, switched time.Time, trip *int64) (string, error) {
	if c.at.Before(switched) {
		return "", nil // switched off and on again during the check
	}
	// The first check that reads the balance also covers the time AI was off: it only alerts (K-19).
	var first bool
	var blocked int64
	if err := tx.QueryRow(ctx, `
		SELECT NOT EXISTS (SELECT 1 FROM ai_spend_checks WHERE checked_at >= $1 AND balance_rials IS NOT NULL),
			(SELECT count(*) FROM (SELECT coalesce(error_category, list_error) AS problem FROM ai_spend_checks WHERE checked_at >= $1
				ORDER BY checked_at DESC, id DESC LIMIT $2) k WHERE problem IN ('rate_limited', 'refused'))`, switched, maxBlockedChecks-1).Scan(&first, &blocked); err != nil {
		return "", err
	}
	if !first && trip != nil {
		if c.unexplained.Cmp(limitRat(trip)) > 0 {
			return "window", nil
		}
		if c.dayTotal.Cmp(limitRat(trip)) > 0 {
			return "day", nil
		}
	}
	// Whoever has the key can use the account's limit up, so that no check learns anything.
	if problem := c.errorCategory + c.listError; (problem == spendRateLimited || problem == spendRefused) && blocked == maxBlockedChecks-1 {
		return "blocked", nil
	}
	return "", nil
}

// aiTripRow is the automatic stop as in the audit.
type aiTripRow struct {
	aiSwitchRow
	SpendCheckID string `json:"spend_check_id"`
	TripReason   string `json:"trip_reason"`
}

var spendTripTexts = map[string]string{
	"window":  "Spend check: unexplained spend above the limit",
	"day":     "Spend check: unexplained spend of 24 hours above the limit",
	"blocked": "Spend check: refused 4 times in a row",
}

func tripKillSwitch(ctx context.Context, tx pgx.Tx, checkID pgtype.UUID, reason string, enabled bool, now time.Time) error {
	oldValue, err := json.Marshal(aiSwitchRow{AIEnabled: enabled})
	if err != nil {
		return err
	}
	newValue, err := json.Marshal(aiTripRow{SpendCheckID: checkID.String(), TripReason: reason})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE ai_settings SET ai_enabled = false, ai_switched_by = 'system', ai_switched_by_id = NULL, ai_switched_at = $1`, now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO ai_audit (occurred_at, actor_type, action, object_type, object_id, old_value, new_value, reason)
		VALUES ($1, 'system', 'trip_kill_switch', 'limits', 'ai_enabled', $2, $3, $4)`, now, oldValue, newValue, spendTripTexts[reason])
	return err
}
