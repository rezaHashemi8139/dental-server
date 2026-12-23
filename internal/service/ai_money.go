package service

import (
	"math/big"
	"time"

	"dental-server/internal/ai/provider"
)

// AI amounts are exact fractions, never floating point. USD prices come from the provider's
// catalogue, rials from the administrator's exchange rate.

var million = big.NewRat(1_000_000, 1)

// rat reads a decimal that came from the database or the catalogue; "" is 0.
func rat(text string) *big.Rat {
	value, ok := new(big.Rat).SetString(text)
	if !ok {
		return new(big.Rat)
	}
	return value
}

// chatCostUSD is what a chat costs at a price. cached input tokens are part of input; without
// a price of their own they cost as much as the others.
func chatCostUSD(p provider.Price, input, cached, output int64) *big.Rat {
	cachedPrice := p.CachedInputPer1M
	if cachedPrice == "" {
		cachedPrice = p.InputPer1M
	}
	part := func(tokens int64, price string) *big.Rat { return new(big.Rat).Mul(big.NewRat(tokens, 1), rat(price)) }
	sum := part(input-cached, p.InputPer1M)
	sum.Add(sum, part(cached, cachedPrice))
	sum.Add(sum, part(output, p.OutputPer1M))
	return sum.Quo(sum, million)
}

// roundUp rounds an amount of 0 or more up to 6 decimals, so that a reservation is never too small.
func roundUp(value *big.Rat) *big.Rat {
	scaled := new(big.Rat).Mul(value, million)
	whole, rest := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		whole.Add(whole, big.NewInt(1))
	}
	return new(big.Rat).SetFrac(whole, million.Num())
}

// aiPricing is the pricing version in force for an owner (ai_pricing_versions).
type aiPricing struct {
	mode       string
	markup     string // percent
	multiplier string
}

// charge is what the owner is charged for a cost. ok is false for a mode that is not built yet.
func (p aiPricing) charge(cost *big.Rat) (charge *big.Rat, ok bool) {
	switch p.mode {
	case "markup":
		factor := new(big.Rat).Quo(rat(p.markup), big.NewRat(100, 1))
		return factor.Mul(factor.Add(factor, big.NewRat(1, 1)), cost), true
	case "multiplier":
		return new(big.Rat).Mul(rat(p.multiplier), cost), true
	default:
		return nil, false
	}
}

// tehran is Iran's time; there has been no daylight saving time since 2022.
var tehran = time.FixedZone("Asia/Tehran", 3*60*60+30*60)

// billingMonth is the start of the Persian month that contains t: midnight in Tehran.
func billingMonth(t time.Time) time.Time {
	t = t.In(tehran)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, tehran)
	// 1 Farvardin 1400.
	year, start := 1400, time.Date(2021, time.March, 21, 0, 0, 0, 0, tehran)
	for day.Before(start) {
		year--
		start = start.AddDate(0, 0, -persianYearDays(year))
	}
	for next := start.AddDate(0, 0, persianYearDays(year)); !day.Before(next); next = start.AddDate(0, 0, persianYearDays(year)) {
		year, start = year+1, next
	}
	for month := 1; ; month++ {
		length := 31
		if month > 6 {
			length = 30 // Esfand can be shorter, but nothing follows it
		}
		next := start.AddDate(0, 0, length)
		if month == 12 || day.Before(next) {
			return start
		}
		start = next
	}
}

// persianYearDays uses the 33-year cycle, which agrees with the official calendar for 1343 to 1472.
func persianYearDays(year int) int {
	switch year % 33 {
	case 1, 5, 9, 13, 17, 22, 26, 30:
		return 366
	default:
		return 365
	}
}

// billingDay is the date in Tehran, for the daily cap.
func billingDay(t time.Time) string { return t.In(tehran).Format(time.DateOnly) }
