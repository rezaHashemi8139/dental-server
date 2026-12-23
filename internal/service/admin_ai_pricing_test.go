package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/provider"
)

func markup(percent string) *dentalv1.AiPricingTerms {
	return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_MARKUP, MarkupPercentDec: percent}
}

func multiplier(factor string) *dentalv1.AiPricingTerms {
	return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_MULTIPLIER, MultiplierDec: factor}
}

func customRates(input, cached, output string) *dentalv1.AiPricingTerms {
	return &dentalv1.AiPricingTerms{Mode: dentalv1.AiPricingMode_AI_PRICING_MODE_CUSTOM_RATES, CustomRates: &dentalv1.AiCustomRates{
		InputPerMtokDec: input, CachedInputPerMtokDec: cached, OutputPerMtokDec: output, AudioPerMinuteDec: "0", ImageDec: "0"}}
}

func TestAiPricingRanges(t *testing.T) {
	for _, test := range []struct {
		terms *dentalv1.AiPricingTerms
		ok    bool
	}{
		{markup("30"), true}, {markup("-99.9999"), true}, {markup("10000"), true}, {markup("-100"), false}, {markup("10000.0001"), false}, {markup(""), false},
		{multiplier("0.000001"), true}, {multiplier("1000"), true}, {multiplier("0"), false}, {multiplier("1000.000001"), false},
		{customRates("0", "0", "0"), true}, {customRates("0", "", "0"), false}, {customRates("-1", "0", "0"), false}, {nil, false},
	} {
		if _, ok := aiPricingFrom(test.terms); ok != test.ok {
			t.Errorf("%v: ok = %v", test.terms, ok)
		}
	}
}

func TestAiPricingBelowCost(t *testing.T) {
	// 1 and 4 dollars a million at 1000 rials; cached input has no price of its own.
	models := []*aiModel{{Model: provider.Model{Price: provider.Price{InputPer1M: "1", OutputPer1M: "4"}}}}
	for _, test := range []struct {
		terms *dentalv1.AiPricingTerms
		rate  string
		want  bool
	}{
		{markup("0"), "1000", false}, {markup("-0.0001"), "1000", true}, {multiplier("1"), "1000", false}, {multiplier("0.999999"), "1000", true},
		{customRates("1000", "1000", "4000"), "1000", false}, {customRates("999", "1000", "4000"), "1000", true},
		{customRates("1000", "999", "4000"), "1000", true}, {customRates("1000", "1000", "3999.999999"), "1000", true},
		{customRates("1000", "1000", "4000"), "", true}, {markup("0"), "", false},
	} {
		p, ok := aiPricingFrom(test.terms)
		if got := p.belowCost(models, test.rate); !ok || got != test.want {
			t.Errorf("%v at %q: below cost = %v", test.terms, test.rate, got)
		}
	}
	// Without an enabled model there is nothing to compare with.
	if p, _ := aiPricingFrom(customRates("9999999", "9999999", "9999999")); !p.belowCost(nil, "1000") {
		t.Error("custom rates without a model need no confirmation")
	}
	if p, _ := aiPricingFrom(markup("0")); p.belowCost(nil, "1000") {
		t.Error("a markup of 0 without a model counts as below cost")
	}
}

func TestDecimalText(t *testing.T) {
	for in, want := range map[string]string{"0": "0", "100": "100", "1.500": "1.5", "-0.0000001": "0", "-2.50": "-2.5", "0.1234567": "0.123457"} {
		if got := decimalText(rat(in), 6); got != want {
			t.Errorf("decimalText(%s) = %s, want %s", in, got, want)
		}
	}
}

// aiAdmin is an administrator whose session survives a moved clock, on a server with one
// enabled model (1 and 4 dollars a million) and 1,000,000 rials for a dollar.
func (e *testEnv) aiAdmin() (dentalv1connect.AdminServiceClient, []byte) {
	e.t.Helper()
	ctx := context.Background()
	e.deps.AdminSessionTTL = 10_000 * time.Hour
	admin := e.admin(e.newAdmin("root"))
	yes := true
	model := chatModel("chat-1", "1", "4")
	model.FunctionCalling = &yes
	e.aiProvider.Models = provider.Catalogue{Models: []provider.Model{model}}
	must := func(_ any, err error) {
		e.t.Helper()
		if err != nil {
			e.t.Fatal(err)
		}
	}
	must(admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test"}))
	must(admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"}))
	list, err := admin.ListAiModels(ctx, &dentalv1.ListAiModelsRequest{})
	must(list, err)
	id := list.GetModels()[0].GetId()
	must(admin.UpdateAiModel(ctx, &dentalv1.UpdateAiModelRequest{Id: id, Enabled: true, Reason: "test"}))
	must(admin.UpdateAiProvider(ctx, &dentalv1.UpdateAiProviderRequest{Id: "avalai", Enabled: true, IsDefault: true, Reason: "test"}))
	must(admin.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{UsdToRialDec: "1000000", Reason: "test"}))
	return admin, id
}

func TestGlobalAiPricing(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin, _ := e.aiAdmin()
	now := time.Now()
	e.deps.Now = func() time.Time { return now }

	empty, err := admin.GetAiPricing(ctx, &dentalv1.GetAiPricingRequest{})
	if err != nil || empty.Current != nil || empty.Scheduled != nil || len(empty.GetHistory()) != 0 {
		t.Fatalf("pricing at the start = %v, %v", empty, err)
	}
	create := func(terms *dentalv1.AiPricingTerms, at *timestamppb.Timestamp, confirm bool) error {
		_, err := admin.CreateAiPricingPolicy(ctx, &dentalv1.CreateAiPricingPolicyRequest{Terms: terms, EffectiveAt: at, ConfirmBelowCost: confirm, Reason: " raise "})
		return err
	}
	wantReason(t, "out of range", create(markup("-100"), nil, true), "ai_value_out_of_range")
	wantReason(t, "past", create(markup("20"), timestamppb.New(now.Add(-2*time.Minute)), true), "ai_effective_at_past")
	wantReason(t, "below cost", create(markup("-1"), nil, false), "ai_price_below_cost")
	wantReason(t, "rates below cost", create(customRates("1000000", "1000000", "3999999"), nil, false), "ai_price_below_cost")
	// Values of two modes at once are refused by the rules of the message.
	both := markup("20")
	both.MultiplierDec = "2"
	if err := create(both, nil, true); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("two modes: %v", err)
	}
	if n := e.count(`ai_pricing_versions`); n != 0 {
		t.Fatalf("%d versions after refusals", n)
	}

	for _, err := range []error{
		create(markup("30.50"), timestamppb.New(now.Add(-time.Second)), false), // version 1, now
		create(markup("40"), timestamppb.New(now.Add(48*time.Hour)), false),    // 2, in two days
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := admin.GetAiPricing(ctx, &dentalv1.GetAiPricingRequest{})
	if err != nil || got.GetCurrent().GetVersion() != 1 || got.GetCurrent().GetTerms().GetMarkupPercentDec() != "30.5" || got.GetCurrent().GetReason() != "raise" ||
		got.GetCurrent().GetCreatedByName() == "" || got.GetScheduled().GetVersion() != 2 || len(got.GetHistory()) != 2 || got.GetHistory()[0].GetVersion() != 2 {
		t.Fatalf("pricing = %v, %v", got, err)
	}

	// A later save cancels the scheduled one, also when it takes effect after it.
	now = now.Add(time.Hour)
	if err := create(customRates("1500000", "750000", "6000000"), timestamppb.New(now.Add(72*time.Hour)), true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(50 * time.Hour)
	missing := func() []dentalv1.AiSetupItem {
		t.Helper()
		limits, err := admin.GetAiLimits(ctx, &dentalv1.GetAiLimitsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return limits.GetLimits().GetMissing()
	}
	if slices.Contains(missing(), dentalv1.AiSetupItem_AI_SETUP_ITEM_PRICING_POLICY) {
		t.Error("the limits page misses a price that is in force")
	}
	if got, err = admin.GetAiPricing(ctx, &dentalv1.GetAiPricingRequest{}); err != nil || got.GetCurrent().GetVersion() != 1 || got.GetScheduled().GetVersion() != 3 {
		t.Errorf("after the cancelled version's time: %v, %v", got, err)
	}
	now = now.Add(24 * time.Hour)
	if got, err = admin.GetAiPricing(ctx, &dentalv1.GetAiPricingRequest{}); err != nil || got.GetCurrent().GetVersion() != 3 || got.Scheduled != nil ||
		got.GetCurrent().GetTerms().GetCustomRates().GetCachedInputPerMtokDec() != "750000" {
		t.Errorf("after the last version's time: %v, %v", got, err)
	}
	if n := e.count(`ai_audit WHERE object_type = 'pricing' AND new_value->>'version' = '3' AND new_value->>'cancels_version' = '2'`); n != 1 || e.count(`ai_audit WHERE new_value ? 'cancels_version'`) != 1 {
		t.Error("the audit does not name the version that was cancelled")
	}
	if n := e.count(`ai_pricing_versions WHERE below_cost_confirmed`); n != 1 { // cached input is cheaper than the model's input
		t.Errorf("%d versions confirmed below cost, want 1", n)
	}
	if n := e.count(`ai_audit WHERE object_type = 'pricing' AND action = 'set' AND reason = 'raise' AND new_value->>'version' = '2' AND old_value->>'markup_percent' = '30.5'`); n != 1 || e.aiAudits("set", "pricing") != 3 {
		t.Errorf("audit of the second version: %d, of all: %d", n, e.aiAudits("set", "pricing"))
	}
}

// A version that was cancelled before its time never was a price (N-5).
func TestLimitsWithCancelledPricing(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin, _ := e.aiAdmin()
	now := time.Now()
	e.deps.Now = func() time.Time { return now }
	for _, days := range []time.Duration{1, 30} {
		if _, err := admin.CreateAiPricingPolicy(ctx, &dentalv1.CreateAiPricingPolicyRequest{Terms: markup("20"), EffectiveAt: timestamppb.New(now.Add(days * 24 * time.Hour)), Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	for days, want := range map[time.Duration]bool{2: true, 31: false} {
		at := now
		now = now.Add(days * 24 * time.Hour)
		limits, err := admin.GetAiLimits(ctx, &dentalv1.GetAiLimitsRequest{})
		if err != nil || slices.Contains(limits.GetLimits().GetMissing(), dentalv1.AiSetupItem_AI_SETUP_ITEM_PRICING_POLICY) != want {
			t.Errorf("after %d days: missing %v (%v), want the price in it: %v", days, limits.GetLimits().GetMissing(), err, want)
		}
		now = at
	}
}

func TestOwnerAiPricing(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin, model := e.aiAdmin()
	now := time.Now()
	e.deps.Now = func() time.Time { return now }
	first, second := e.signUp("owner1"), e.signUp("owner2")
	for _, u := range []*dentalv1.User{first, second} {
		if _, err := admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: u.GetId(), AiEnabled: true, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.CreateAiPricingPolicy(ctx, &dentalv1.CreateAiPricingPolicyRequest{Terms: markup("30"), Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	set := func(owner []byte, terms *dentalv1.AiPricingTerms, at *timestamppb.Timestamp) error {
		_, err := admin.SetAiOwnerPricing(ctx, &dentalv1.SetAiOwnerPricingRequest{OwnerId: owner, Terms: terms, EffectiveAt: at, Reason: "test"})
		return err
	}
	end := func(owner []byte) error {
		_, err := admin.DeleteAiOwnerPricing(ctx, &dentalv1.DeleteAiOwnerPricingRequest{OwnerId: owner, Reason: "test"})
		return err
	}
	list := func(query string) *dentalv1.ListAiOwnerPricingResponse {
		t.Helper()
		res, err := admin.ListAiOwnerPricing(ctx, &dentalv1.ListAiOwnerPricingRequest{Query: query})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// 1,000,000 tokens in, 250,000 out: 2 dollars.
	preview := func(owner []byte, terms *dentalv1.AiPricingTerms, at *timestamppb.Timestamp) *dentalv1.PreviewAiPricingResponse {
		t.Helper()
		res, err := admin.PreviewAiPricing(ctx, &dentalv1.PreviewAiPricingRequest{Terms: terms, ModelId: model, OwnerId: owner, EffectiveAt: at,
			Tokens: &dentalv1.AiTokens{Input: 1_000_000, Output: 250_000}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	wantReason(t, "end without an override", end(first.GetId()), "ai_override_not_found")
	wantReason(t, "unknown owner", set(make([]byte, 16), markup("10"), nil), "user_not_found")
	wantReason(t, "below cost", set(first.GetId(), multiplier("0.9"), nil), "ai_price_below_cost")

	if p := preview(nil, multiplier("1.5"), nil); p.GetProviderCostUsdDec() != "2" || p.GetProviderCostRialsDec() != "2000000" ||
		p.GetChargeRialsDec() != "3000000" || p.GetCurrentChargeRialsDec() != "2600000" || p.GetAffectedOwners() != 2 || p.GetBelowCost() {
		t.Errorf("preview = %v", p)
	}

	// One override now, one from tomorrow.
	tomorrow := timestamppb.New(now.Add(24 * time.Hour))
	if err := set(first.GetId(), markup("10"), nil); err != nil {
		t.Fatal(err)
	}
	if err := set(second.GetId(), markup("20"), tomorrow); err != nil {
		t.Fatal(err)
	}
	if all := list(""); all.GetTotalCount() != 2 || len(all.GetItems()) != 2 {
		t.Errorf("overrides = %v", all)
	}
	if one := list("OWNER2"); one.GetTotalCount() != 1 || one.GetItems()[0].GetVersion().GetTerms().GetMarkupPercentDec() != "20" ||
		one.GetItems()[0].GetOwnerName() == "" || string(one.GetItems()[0].GetOwnerId()) != string(second.GetId()) {
		t.Errorf("search = %v", one)
	}
	// What a new save would cancel: only beside a price in force.
	if one := list("OWNER2").GetItems()[0]; one.Scheduled != nil {
		t.Errorf("a price scheduled behind itself: %v", one)
	}
	if err := set(first.GetId(), markup("15"), tomorrow); err != nil {
		t.Fatal(err)
	}
	if one := list("OWNER1").GetItems()[0]; one.GetVersion().GetTerms().GetMarkupPercentDec() != "10" || one.GetScheduled().GetTerms().GetMarkupPercentDec() != "15" {
		t.Errorf("price in force with one behind it: %v", one)
	}
	if now, later := preview(nil, markup("50"), nil), preview(nil, markup("50"), tomorrow); now.GetAffectedOwners() != 1 || later.GetAffectedOwners() != 0 {
		t.Errorf("affected owners now %d, tomorrow %d", now.GetAffectedOwners(), later.GetAffectedOwners())
	}
	if p := preview(first.GetId(), markup("-5"), nil); p.GetAffectedOwners() != 1 || p.GetCurrentChargeRialsDec() != "2200000" || p.GetChargeRialsDec() != "1900000" || !p.GetBelowCost() {
		t.Errorf("preview for an owner = %v", p)
	}

	// What a call would really be charged by.
	charged := func(owner []byte) string {
		t.Helper()
		id, _ := toUUID(owner)
		v, err := aiPricingFor(ctx, e.deps.DB, id, now)
		if err != nil || v == nil {
			t.Fatalf("no price: %v", err)
		}
		return v.pricing.markup
	}
	if a, b := charged(first.GetId()), charged(second.GetId()); a != "10" || b != "30" {
		t.Errorf("charged by %s and %s", a, b)
	}
	now = now.Add(25 * time.Hour)
	if got := charged(second.GetId()); got != "20" {
		t.Errorf("after its time: %s", got)
	}
	if err := end(second.GetId()); err != nil {
		t.Fatal(err)
	}
	if got := charged(second.GetId()); got != "30" || list("").GetTotalCount() != 1 {
		t.Errorf("after the end of the override: %s", got)
	}
	wantReason(t, "end twice", end(second.GetId()), "ai_override_not_found")
	// The owner's prices are not in the history of the global policy.
	if got, err := admin.GetAiPricing(ctx, &dentalv1.GetAiPricingRequest{}); err != nil || len(got.GetHistory()) != 1 {
		t.Errorf("history = %v, %v", got, err)
	}
	if set, deleted := e.aiAudits("set", "pricing"), e.aiAudits("delete", "pricing"); set != 4 || deleted != 1 {
		t.Errorf("audits: %d set, %d deleted", set, deleted)
	}
}

func TestPreviewAiPricingRefusals(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin, model := e.aiAdmin()
	for name, test := range map[string]struct {
		change func(*dentalv1.PreviewAiPricingRequest)
		reason string
	}{
		"unknown model":     {func(r *dentalv1.PreviewAiPricingRequest) { r.ModelId = make([]byte, 16) }, "ai_model_not_found"},
		"no price for it":   {func(r *dentalv1.PreviewAiPricingRequest) { r.AudioSeconds = 60 }, "ai_model_not_eligible"},
		"more cached input": {func(r *dentalv1.PreviewAiPricingRequest) { r.Tokens.CachedInput = 11 }, "invalid_argument"},
		"too many tokens":   {func(r *dentalv1.PreviewAiPricingRequest) { r.Tokens.Input = 1 << 63 }, "invalid_argument"},
	} {
		req := &dentalv1.PreviewAiPricingRequest{Terms: markup("30"), ModelId: model, Tokens: &dentalv1.AiTokens{Input: 10}}
		test.change(req)
		_, err := admin.PreviewAiPricing(ctx, req)
		wantReason(t, name, err, test.reason)
	}
	// Nothing to compare with yet.
	res, err := admin.PreviewAiPricing(ctx, &dentalv1.PreviewAiPricingRequest{Terms: markup("30"), ModelId: model, Tokens: &dentalv1.AiTokens{Input: 10}})
	if err != nil || res.GetCurrentChargeRialsDec() != "" || res.GetChargeRialsDec() != "13" {
		t.Errorf("preview without a policy = %v, %v", res, err)
	}
}
