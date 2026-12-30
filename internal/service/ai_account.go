package service

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"dental-server/internal/ai/provider"
)

// The account at the AI provider: its balance for the administrators, and its exchange rate,
// which new costs are computed with. Both are read by the spend check, and when an administrator
// looks at the account.

const (
	// How long an answer, or the lack of one, is not asked for again.
	accountMaxAge = time.Minute
	// Longer than the pause that the provider needs after another question.
	accountTimeout = 25 * time.Second
	// An unchanged exchange rate is stored again after this time, so that its age tells whether
	// the provider still states one.
	maxRateAge = 24 * time.Hour

	accountDisabled      = "ai_disabled"
	accountNotConfigured = "not_configured"
)

// accountReading is what the provider said about the account. at is zero: nothing yet.
type accountReading struct {
	at           time.Time
	balanceRials string
	balanceUSD   string // "": not stated
	refusedRate  string // rials for a dollar that were stated and not put in force
}

func newAccountReading(balance provider.Balance, refusedRate string, at time.Time) accountReading {
	return accountReading{at: at, balanceRials: decimal(tomanAsRials(balance.IRT)), balanceUSD: balance.USD, refusedRate: refusedRate}
}

// aiAccount remembers the last reading. Its zero value is ready.
type aiAccount struct {
	asking sync.Mutex // one question at a time; taken before mu

	mu      sync.Mutex
	last    accountReading
	tried   time.Time // when an answer last came, or did not
	problem string    // why it did not, as in ai_spend_checks.error_category
}

// note keeps r, unless there is a later one: a spend check can store its reading minutes after it.
func (a *aiAccount) note(r accountReading, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.at.Before(a.last.at) && !a.last.at.After(now) {
		return
	}
	a.last, a.tried, a.problem = r, r.at, ""
}

func (a *aiAccount) fail(problem string, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tried, a.problem = at, problem
}

// recent returns the last reading, and whether it is too early to ask again.
func (a *aiAccount) recent(now time.Time) (r accountReading, problem string, fresh bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	age := now.Sub(a.tried) // below 0 after the clock was set back
	return a.last, a.problem, age >= 0 && age < accountMaxAge
}

// readAccount asks the provider for the account, unless that was done within the last minute.
// Without an answer it returns the last one and why there is no newer one.
func (d *Deps) readAccount(ctx context.Context) (r accountReading, problem string, err error) {
	d.aiAccount.asking.Lock()
	defer d.aiAccount.asking.Unlock()
	last, problem, fresh := d.aiAccount.recent(d.Now())
	p := d.accountReporter()
	switch {
	case p == nil || !p.Configured():
		return last, accountNotConfigured, nil
	case !d.AIGate.Open(ctx):
		return last, accountDisabled, nil
	case fresh:
		return last, problem, nil
	}
	askCtx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	balance, err := p.Balance(askCtx)
	at := d.Now()
	problem, err = spendCheckProblem("balance", err)
	if errors.Is(err, provider.ErrDisabled) {
		return last, accountDisabled, nil
	}
	if err != nil {
		return last, "", err
	}
	if problem != "" {
		d.aiAccount.fail(problem, at)
		return last, problem, nil
	}
	refused, err := keepExchangeRate(ctx, d.DB, p.Name(), balance.TomanPerUSD, at)
	if err != nil {
		return last, "", err
	}
	r = newAccountReading(balance, refused, at)
	d.aiAccount.note(r, at)
	return r, "", nil
}

// tomanAsRials is an amount of the provider in rials, as numeric(…,6) keeps it.
func tomanAsRials(toman string) *big.Rat {
	return asStored(new(big.Rat).Mul(rat(toman), big.NewRat(10, 1)))
}

// The column holds less than this.
var maxRialsPerUSD = rat("1e14")

// keepExchangeRate puts the provider's own rate in force from at on; "" is none. One of 0 or
// less, or of less than half or more than double the present rate, is a mistake, such as rials for
// toman: the present one stays, and the other is returned.
func keepExchangeRate(ctx context.Context, q querier, providerName, tomanPerUSD string, at time.Time) (refused string, err error) {
	if tomanPerUSD == "" {
		return "", nil
	}
	rials := tomanAsRials(tomanPerUSD)
	var stored string
	var since time.Time
	err = q.QueryRow(ctx, `SELECT rials_per_usd::text, valid_from FROM ai_exchange_rates WHERE valid_from <= $1 ORDER BY valid_from DESC LIMIT 1`, at).Scan(&stored, &since)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	first, present := err != nil, rat(stored)
	usable := rials.Sign() > 0 && rials.Cmp(maxRialsPerUSD) < 0
	if usable && !first {
		double := big.NewRat(2, 1)
		usable = rials.Cmp(new(big.Rat).Mul(present, double)) <= 0 && rials.Cmp(new(big.Rat).Quo(present, double)) >= 0
	}
	if !usable {
		slog.Warn("AI account: the provider's exchange rate is not used", "rials_per_usd", decimal(rials), "present", stored)
		return decimal(rials), nil
	}
	if !first && rials.Cmp(present) == 0 && at.Sub(since) < maxRateAge {
		return "", nil
	}
	_, err = q.Exec(ctx, `
		INSERT INTO ai_exchange_rates (valid_from, rials_per_usd, created_by_name) VALUES ($1, $2::text::numeric, $3)
		ON CONFLICT (valid_from) DO NOTHING`, at, rials.FloatString(6), providerName)
	return "", err
}
