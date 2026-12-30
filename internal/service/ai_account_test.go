package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// Without a stated rate nothing is stored, so this needs no database.
func TestReadAccount(t *testing.T) {
	clock, open, asked := time.Now(), true, 0
	balance, failure := provider.Balance{IRT: "1520000.55", USD: "13.2"}, error(nil)
	account := &fake.Account{Chat: fake.Chat{Provider: fake.Provider{ID: "avalai"}}}
	account.Credit = func() (provider.Balance, error) { asked++; return balance, failure }
	now := func() time.Time { return clock }
	d := &Deps{Now: now, AIGate: &AIGate{now: now, read: func(context.Context) (bool, error) { return open, nil }}}
	read := func(what, wantRials, wantProblem string, wantAsked int) {
		t.Helper()
		r, problem, err := d.readAccount(t.Context())
		if err != nil || r.balanceRials != wantRials || problem != wantProblem || asked != wantAsked {
			t.Errorf("%s: %+v, %q, %v, asked %d times", what, r, problem, err, asked)
		}
	}
	read("no provider", "", accountNotConfigured, 0)
	d.AIProviders = []provider.Provider{account}
	read("first", "15200005.5", "", 1)
	balance.IRT = "7"
	clock = clock.Add(accountMaxAge - time.Second)
	read("remembered", "15200005.5", "", 1)
	clock = clock.Add(time.Second)
	read("a minute later", "70", "", 2)

	failure = &provider.Error{Category: provider.RateLimited}
	clock = clock.Add(accountMaxAge)
	read("refused", "70", spendRateLimited, 3)
	read("the refusal is remembered", "70", spendRateLimited, 3)
	failure = nil
	clock = clock.Add(accountMaxAge)
	read("answers again", "70", "", 4)

	open = false
	clock = clock.Add(accountMaxAge)
	read("AI is off", "70", accountDisabled, 4)
	open = true
	d.AIGate.Changed()
	read("AI is on", "70", "", 5)
	clock = clock.Add(-time.Hour)
	read("the clock was set back", "70", "", 6)

	d.aiAccount.note(accountReading{at: clock.Add(-time.Minute), balanceRials: "1"}, clock)
	read("an earlier reading comes late", "70", "", 6)
	failure = &provider.Error{Category: provider.Cancelled}
	clock = clock.Add(accountMaxAge)
	if _, _, err := d.readAccount(t.Context()); err == nil {
		t.Error("the administrator left: no error")
	}
}

// providerRates are the stored rates that the provider stated, oldest first.
func (s *spendTest) providerRates(what, want string) {
	s.t.Helper()
	var got string
	if err := s.deps.DB.QueryRow(context.Background(), `
		SELECT coalesce(string_agg(trim_scale(rials_per_usd)::text || ' ' || created_by_name, ', ' ORDER BY valid_from), '') FROM ai_exchange_rates
		WHERE created_by IS NULL`).Scan(&got); err != nil {
		s.t.Fatal(err)
	}
	if got != want {
		s.t.Errorf("%s: %q, want %q", what, got, want)
	}
}

// The provider's rate is in force from the check on; the test's own is 1000000 rials.
func TestSpendCheckKeepsExchangeRate(t *testing.T) {
	s := newSpendTest(t)
	const name = " Fake avalai"
	stored := ""
	for _, step := range []struct{ what, rate, added string }{
		{"not stated", "", ""}, {"first", "115250.5", "1152505" + name}, {"unchanged", "115250.5", ""},
		{"rials for toman", "1152505", ""}, {"more than double", "230501.1", ""}, {"less than half", "57625.2", ""}, {"zero", "0", ""}, {"negative", "-115250", ""},
		{"changed", "120000", ", 1200000" + name}, {"double", "240000", ", 2400000" + name}, {"half", "120000", ", 1200000" + name},
	} {
		s.rate = step.rate
		s.after(15 * time.Minute)
		if _, err := s.deps.checkSpend(context.Background(), pgtype.UUID{}, nil); err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		stored += step.added
		s.providerRates(step.what, stored)
	}
	s.after(maxRateAge)
	if _, err := s.deps.checkSpend(context.Background(), pgtype.UUID{}, nil); err != nil {
		t.Fatal(err)
	}
	s.providerRates("a day old", stored+", 1200000"+name)
}

func TestGetAiProviderAccount(t *testing.T) {
	s := newSpendTest(t)
	ctx := context.Background()
	admin := s.usageAdmin()
	get := func(what, wantBalance, wantProblem, wantRate, wantRefused string, wantProvider bool) *dentalv1.GetAiProviderAccountResponse {
		t.Helper()
		res, err := admin.GetAiProviderAccount(ctx, &dentalv1.GetAiProviderAccountRequest{})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if rate := res.GetRateInForce(); res.GetBalanceRialsDec() != wantBalance || res.GetErrorCategory() != wantProblem || rate.GetUsdToRialDec() != wantRate ||
			rate.GetFromProvider() != wantProvider || res.GetRefusedUsdToRialDec() != wantRefused || (res.GetReadAt() == nil) != (wantBalance == "") {
			t.Errorf("%s: %v", what, res)
		}
		return res
	}
	s.err = &provider.Error{Category: provider.Unavailable}
	get("never read", "", spendUnavailable, "1000000", "", false)

	s.err, s.toman, s.rate = nil, "5000.5", "110000"
	s.after(time.Minute)
	if res := get("read", "50005", "", "1100000", "", true); res.GetRateInForce().GetSetByName() != "Fake avalai" || res.GetBalanceUsdDec() != "1.5" {
		t.Errorf("read: %v", res)
	}

	// An administrator's rate is in force until the provider states a usable one.
	s.after(time.Second)
	if _, err := admin.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{UsdToRialDec: "3000000", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	get("set by an administrator", "50005", "", "3000000", "", false)
	s.after(time.Minute)
	get("too far from it", "50005", "", "3000000", "1100000", false)
	s.rate = "150000"
	s.after(time.Minute)
	get("usable again", "50005", "", "1500000", "", true)

	// What a spend check read counts too, and is there after a restart.
	s.toman = "4000"
	s.after(time.Minute)
	if _, err := s.deps.checkSpend(ctx, pgtype.UUID{}, nil); err != nil {
		t.Fatal(err)
	}
	s.toman = "3000"
	get("after a spend check", "40000", "", "1500000", "", true)
	s.exec(`UPDATE ai_settings SET ai_enabled = false`)
	s.deps.AIGate.Changed()
	s.deps.aiAccount.last, s.deps.aiAccount.tried = accountReading{}, time.Time{}
	get("after a restart, AI off", "40000", accountDisabled, "1500000", "", true)
}
