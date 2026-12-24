package service

import (
	"testing"
	"time"

	"dental-server/internal/ai/provider"
)

func TestChatCost(t *testing.T) {
	price := provider.Price{InputPer1M: "0.15", CachedInputPer1M: "0.075", OutputPer1M: "0.6"}
	if got := chatCostUSD(price, 1_000_000, 400_000, 500_000).FloatString(12); got != "0.420000000000" {
		t.Errorf("cost = %s", got)
	}
	price.CachedInputPer1M = ""
	if got := chatCostUSD(price, 1_000_000, 400_000, 0).FloatString(12); got != "0.150000000000" {
		t.Errorf("cost without a cached price = %s", got)
	}
	for in, want := range map[string]string{"0": "0.000000", "1.0000001": "1.000001", "1.000001": "1.000001", "2.5": "2.500000"} {
		if got := roundUp(rat(in)).FloatString(6); got != want {
			t.Errorf("roundUp(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestAiCharge(t *testing.T) {
	for _, test := range []struct {
		pricing aiPricing
		want    string
	}{
		{aiPricing{mode: "markup", markup: "25"}, "125.000000"},
		{aiPricing{mode: "markup", markup: "0"}, "100.000000"},
		{aiPricing{mode: "multiplier", multiplier: "1.5"}, "150.000000"},
	} {
		if got, ok := test.pricing.charge(rat("100"), aiUse{}); !ok || got.FloatString(6) != test.want {
			t.Errorf("%+v: %v, %v", test.pricing, got, ok)
		}
	}
	if _, ok := (aiPricing{mode: "inherit"}).charge(rat("100"), aiUse{}); ok {
		t.Error("an unknown pricing mode was used")
	}

	// Custom rates do not follow the cost: 0.6M x 2000 + 0.4M x 3000 + 0.1M x 10000, 90 seconds, 2 images.
	custom := aiPricing{mode: "custom_rates", rates: aiCustomRates{input: "2000", cachedInput: "3000", output: "10000", audioMinute: "100", image: "7.5"}}
	use := aiUse{input: 1_000_000, cached: 400_000, output: 100_000, audioSeconds: 90, images: 2}
	if got, ok := custom.charge(rat("1"), use); !ok || got.FloatString(6) != "3565.000000" {
		t.Errorf("custom rates: %v, %v", got, ok)
	}
	// Here cached input is the dearer one, so the worst case takes all of it as cached.
	if got, ok := custom.worstCharge(rat("1"), aiUse{input: 1_000_000, output: 100_000}); !ok || got.FloatString(6) != "4000.000000" {
		t.Errorf("worst case: %v, %v", got, ok)
	}
	if got, ok := (aiPricing{mode: "markup", markup: "25"}).worstCharge(rat("100"), aiUse{input: 1, output: 1}); !ok || got.FloatString(6) != "125.000000" {
		t.Errorf("worst case with a markup: %v, %v", got, ok)
	}
	if _, ok := (aiPricing{}).worstCharge(rat("100"), aiUse{input: 1, output: 1}); ok {
		t.Error("a worst case without a price")
	}
}

func TestBillingMonth(t *testing.T) {
	for at, want := range map[string]string{
		"2026-12-23T10:00:00+03:30": "2026-12-22", // 2 Dey 1405
		"2026-12-21T20:29:59Z":      "2026-11-22", // the last second of Azar
		"2026-12-21T20:30:00Z":      "2026-12-22", // midnight in Tehran
		"2026-03-21T00:00:00+03:30": "2026-03-21", // 1 Farvardin 1405
		"2026-03-20T23:59:59+03:30": "2026-02-20", // 29 Esfand 1404
		"2025-03-20T12:00:00+03:30": "2025-02-19", // 30 Esfand 1403, a leap year
		"2025-03-21T12:00:00+03:30": "2025-03-21",
		"2030-03-21T12:00:00+03:30": "2030-03-21", // after the leap year 1408
		"2020-03-20T12:00:00+03:30": "2020-03-20",
		"2026-09-23T12:00:00+03:30": "2026-09-23", // 1 Mehr
		"2026-09-22T12:00:00+03:30": "2026-08-23",
	} {
		moment, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		got := billingMonth(moment)
		if got.Format(time.DateOnly) != want || got.Hour() != 0 {
			t.Errorf("billingMonth(%s) = %s, want %s", at, got, want)
		}
	}
	// The months follow each other without a gap, and each is found again from its first and last moment.
	next := time.Date(2021, 3, 21, 0, 0, 0, 0, tehran)
	for year := 1400; year <= 1500; year++ {
		for month := 1; month <= 12; month++ {
			start, end := persianMonthBounds(year, month)
			if !start.Equal(next) {
				t.Fatalf("%d/%d starts at %s, want %s", year, month, start, next)
			}
			for _, moment := range []time.Time{start, end.Add(-time.Nanosecond)} {
				if y, m, found := persianMonth(moment); y != year || m != month || !found.Equal(start) {
					t.Fatalf("persianMonth(%s) = %d/%d from %s, want %d/%d", moment, y, m, found, year, month)
				}
			}
			next = end
		}
	}
	if start, _ := persianMonthBounds(1405, 10); start.Format(time.DateOnly) != "2026-12-22" {
		t.Errorf("Dey 1405 starts on %s", start)
	}
	if got := billingDay(time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)); got != "2026-12-23" {
		t.Errorf("billingDay = %s", got)
	}
}
