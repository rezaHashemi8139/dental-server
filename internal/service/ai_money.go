package service

import (
	"fmt"
	"math/big"
	"strings"
	"time"

	"dental-server/internal/ai/provider"
)

// AI amounts are exact fractions, never floating point. USD prices come from the provider's
// catalogue, rials from the exchange rate in force.

var million = big.NewRat(1_000_000, 1)

// rat reads a decimal that came from the database or the catalogue; "" is 0.
func rat(text string) *big.Rat {
	value, ok := new(big.Rat).SetString(text)
	if !ok {
		return new(big.Rat)
	}
	return value
}

// decimal writes an amount with up to 6 decimals, without zeros at the end.
func decimal(value *big.Rat) string {
	return strings.TrimSuffix(strings.TrimRight(value.FloatString(6), "0"), ".")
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

// audioCostUSD is what the transcription of a recording costs at a price.
func audioCostUSD(p provider.Price, seconds int64) *big.Rat {
	return new(big.Rat).Mul(big.NewRat(seconds, 60), rat(p.AudioPerMinute))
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
	rates      aiCustomRates
}

// aiCustomRates are the rials of the mode custom_rates, which does not follow the cost.
type aiCustomRates struct {
	input, cachedInput, output string // for 1M tokens
	audioMinute, image         string
}

// aiUse is what a call used. cached input tokens are part of input.
type aiUse struct {
	input, cached, output, audioSeconds, images int64
}

func (r aiCustomRates) charge(use aiUse) *big.Rat {
	part := func(amount, unit int64, rate string) *big.Rat {
		return new(big.Rat).Mul(big.NewRat(amount, unit), rat(rate))
	}
	sum := part(use.input-use.cached, 1_000_000, r.input)
	sum.Add(sum, part(use.cached, 1_000_000, r.cachedInput))
	sum.Add(sum, part(use.output, 1_000_000, r.output))
	sum.Add(sum, part(use.audioSeconds, 60, r.audioMinute))
	return sum.Add(sum, part(use.images, 1, r.image))
}

// charge is what the owner is charged for a call. ok is false for an unknown mode.
func (p aiPricing) charge(cost *big.Rat, use aiUse) (charge *big.Rat, ok bool) {
	switch p.mode {
	case "markup":
		factor := new(big.Rat).Quo(rat(p.markup), big.NewRat(100, 1))
		return factor.Mul(factor.Add(factor, big.NewRat(1, 1)), cost), true
	case "multiplier":
		return new(big.Rat).Mul(rat(p.multiplier), cost), true
	case "custom_rates":
		return p.rates.charge(use), true
	default:
		return nil, false
	}
}

// worstCharge is the most a call can be charged that costs at most cost: how much of the
// input will be cached is not known before.
func (p aiPricing) worstCharge(cost *big.Rat, use aiUse) (charge *big.Rat, ok bool) {
	charge, ok = p.charge(cost, use)
	use.cached = use.input
	if cached, _ := p.charge(cost, use); ok && cached.Cmp(charge) > 0 {
		charge = cached
	}
	return charge, ok
}

// tehran is Iran's time; there has been no daylight saving time since 2022.
var tehran = time.FixedZone("Asia/Tehran", 3*60*60+30*60)

// billingMonth is the start of the Persian month that contains t: midnight in Tehran.
func billingMonth(t time.Time) time.Time {
	_, _, start := persianMonth(t)
	return start
}

func persianMonth(t time.Time) (year, month int, start time.Time) {
	t = t.In(tehran)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, tehran)
	// 1 Farvardin 1400.
	year, start = 1400, time.Date(2021, time.March, 21, 0, 0, 0, 0, tehran)
	for day.Before(start) {
		year--
		start = start.AddDate(0, 0, -persianYearDays(year))
	}
	for next := start.AddDate(0, 0, persianYearDays(year)); !day.Before(next); next = start.AddDate(0, 0, persianYearDays(year)) {
		year, start = year+1, next
	}
	for month = 1; ; month++ {
		length := 31
		if month > 6 {
			length = 30 // Esfand can be shorter, but nothing follows it
		}
		next := start.AddDate(0, 0, length)
		if month == 12 || day.Before(next) {
			return year, month, start
		}
		start = next
	}
}

// persianDateTime is a time in Tehran with its Persian date, e.g. 1405-10-02 00:30. Whole days of
// 24 hours: Tehran has had no summer time since 1401, before the first statement.
func persianDateTime(t time.Time) string {
	year, month, start := persianMonth(t)
	return fmt.Sprintf("%04d-%02d-%02d %s", year, month, t.Sub(start)/(24*time.Hour)+1, t.In(tehran).Format("15:04"))
}

// persianMonthBounds is the start of a month and of the next one. year is 1400 or later.
func persianMonthBounds(year, month int) (start, end time.Time) {
	start = time.Date(2021, time.March, 21, 0, 0, 0, 0, tehran)
	for y := 1400; y < year; y++ {
		start = start.AddDate(0, 0, persianYearDays(y))
	}
	for m := 1; ; m++ {
		length := 31
		switch {
		case m == 12:
			length = persianYearDays(year) - 6*31 - 5*30
		case m > 6:
			length = 30
		}
		end = start.AddDate(0, 0, length)
		if m == month {
			return start, end
		}
		start = end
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
