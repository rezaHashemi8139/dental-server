package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// These tests need the test database, as every test that calls newTestEnv.

func wantReason(t *testing.T, what string, err error, reason string) {
	t.Helper()
	if !isReason(err, reason) {
		t.Errorf("%s: error = %v, want %s", what, err, reason)
	}
}

func (e *testEnv) aiAudits(action, object string) int {
	return e.count(`ai_audit WHERE action = $1 AND object_type = $2`, action, object)
}

// chatModel is a catalogue entry that can be used for text.
func chatModel(key, input, output string) provider.Model {
	return provider.Model{Key: key, OwnedBy: "vendor", Mode: "chat", Price: provider.Price{InputPer1M: input, OutputPer1M: output}}
}

// From nothing to a model that text requests would go to, as an administrator does it.
func TestSwitchAIOn(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	yes := true
	text := chatModel("text-1", "1.5", "6")
	tools := chatModel("tools-1", "3", "12")
	tools.FunctionCalling = &yes
	e.aiProvider.Models = provider.Catalogue{Models: []provider.Model{text, tools}, Skipped: 1}

	// Off, and nothing is sent: not even the free calls.
	limits, err := admin.GetAiLimits(ctx, &dentalv1.GetAiLimitsRequest{})
	if err != nil || limits.GetLimits().GetAiEnabled() || len(limits.GetLimits().GetMissing()) != 3 {
		t.Fatalf("limits = %v, %v", limits, err)
	}
	_, err = admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"})
	wantReason(t, "refresh while off", err, "ai_disabled")
	_, err = admin.CheckAiProvider(ctx, &dentalv1.CheckAiProviderRequest{Id: "avalai"})
	wantReason(t, "check while off", err, "ai_disabled")
	if e.aiProvider.Calls != 0 {
		t.Fatal("the provider was called while AI was off")
	}

	on, err := admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test"})
	if err != nil || !on.GetLimits().GetAiEnabled() || on.GetLimits().GetAiSwitchedBy() != dentalv1.AiSwitchActor_AI_SWITCH_ACTOR_ADMIN {
		t.Fatalf("switch on = %v, %v", on, err)
	}
	refreshed, err := admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"})
	if err != nil || refreshed.GetAdded() != 2 || refreshed.GetSkippedInvalid() != 1 || refreshed.GetChanged() != 0 {
		t.Fatalf("refresh = %v, %v", refreshed, err)
	}
	list, err := admin.ListAiModels(ctx, &dentalv1.ListAiModelsRequest{Query: "TEXT"})
	if err != nil || len(list.GetModels()) != 1 || list.GetTotalCount() != 1 || !slices.Equal(list.GetOwnedByValues(), []string{"vendor"}) {
		t.Fatalf("models = %v, %v", list, err)
	}
	model := list.GetModels()[0]
	if model.GetEnabled() || !model.GetListed() || model.GetPrice().GetInputUsdPerMtokDec() != "1.5" || model.GetPrice().GetValidFrom() == nil ||
		model.GetCapabilities().GetVision() != dentalv1.AiSupport_AI_SUPPORT_UNKNOWN {
		t.Errorf("new model = %v", model)
	}

	// Eligible only when the model and its provider are both enabled.
	route := &dentalv1.UpdateAiRouteRequest{Task: dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT,
		Mode: dentalv1.AiRouteMode_AI_ROUTE_MODE_FIXED, FixedModelId: model.GetId(), Reason: "test"}
	_, err = admin.UpdateAiRoute(ctx, route)
	wantReason(t, "route to a disabled model", err, "ai_model_not_eligible")
	enabled, err := admin.UpdateAiModel(ctx, &dentalv1.UpdateAiModelRequest{Id: model.GetId(), Enabled: true, Reason: "test"})
	if err != nil || !enabled.GetModel().GetEnabled() {
		t.Fatalf("enable = %v, %v", enabled, err)
	}
	_, err = admin.UpdateAiRoute(ctx, route)
	wantReason(t, "route to a disabled provider", err, "ai_model_not_eligible")
	updated, err := admin.UpdateAiProvider(ctx, &dentalv1.UpdateAiProviderRequest{Id: "avalai", Enabled: true, IsDefault: true, Reason: "test"})
	if err != nil || !updated.GetProvider().GetIsDefault() || updated.GetProvider().GetStatus() != dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONFIGURED {
		t.Fatalf("provider = %v, %v", updated, err)
	}
	routed, err := admin.UpdateAiRoute(ctx, route)
	if err != nil || !slices.Equal(routed.GetRoute().GetEffectiveModelId(), model.GetId()) || routed.GetRoute().GetWarning() != "" {
		t.Fatalf("route = %v, %v", routed, err)
	}
	// The other tasks have no model: this one cannot call tools, and the other one is disabled.
	routing, err := admin.GetAiRouting(ctx, &dentalv1.GetAiRoutingRequest{})
	if err != nil || len(routing.GetRoutes()) != 6 || routing.GetDecisionEngineEnabled() {
		t.Fatalf("routing = %v, %v", routing, err)
	}
	for _, r := range routing.GetRoutes()[1:] {
		if len(r.GetEffectiveModelId()) != 0 || r.GetMode() != dentalv1.AiRouteMode_AI_ROUTE_MODE_AUTOMATIC {
			t.Errorf("route = %v, want none", r)
		}
	}

	// The next catalogue: a new price, and one model is gone. What the administrator chose stays.
	text.Price.OutputPer1M = "7"
	e.aiProvider.Models = provider.Catalogue{Models: []provider.Model{text}}
	refreshed, err = admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"})
	if err != nil || refreshed.GetChanged() != 1 || refreshed.GetRemoved() != 1 || len(refreshed.GetPriceChanges()) != 1 ||
		refreshed.GetPriceChanges()[0].GetOld().GetOutputUsdPerMtokDec() != "6" || refreshed.GetPriceChanges()[0].GetNew().GetOutputUsdPerMtokDec() != "7" {
		t.Fatalf("second refresh = %v, %v", refreshed, err)
	}
	if n := e.count(`ai_model_prices`); n != 3 {
		t.Errorf("%d prices stored, want 3", n)
	}
	if n := e.count(`ai_models WHERE enabled AND missing_since IS NULL`); n != 1 {
		t.Errorf("%d models enabled, want 1", n)
	}
	gone, err := admin.ListAiModels(ctx, &dentalv1.ListAiModelsRequest{Filter: dentalv1.AiModelFilter_AI_MODEL_FILTER_NOT_LISTED})
	if err != nil || len(gone.GetModels()) != 1 {
		t.Fatalf("not listed = %v, %v", gone, err)
	}
	_, err = admin.UpdateAiModel(ctx, &dentalv1.UpdateAiModelRequest{Id: gone.GetModels()[0].GetId(), Enabled: true, Reason: "test"})
	wantReason(t, "enable a model that is gone", err, "ai_model_not_listed")

	// A failed refresh changes no model and says only that it failed.
	e.aiProvider.Err = &provider.Error{Category: provider.Auth, Status: 401}
	_, err = admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"})
	wantReason(t, "failed refresh", err, "ai_unavailable")
	checked, err := admin.CheckAiProvider(ctx, &dentalv1.CheckAiProviderRequest{Id: "avalai"})
	if err != nil || checked.GetProvider().GetStatus() != dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONNECTION_ERROR {
		t.Errorf("failed check = %v, %v", checked, err)
	}
	if n := e.count(`ai_models WHERE missing_since IS NULL`); n != 1 {
		t.Errorf("%d models listed after a failed refresh, want 1", n)
	}

	// Off again: at once.
	if _, err := admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	calls := e.aiProvider.Calls
	_, err = admin.CheckAiProvider(ctx, &dentalv1.CheckAiProviderRequest{Id: "avalai"})
	wantReason(t, "check after switching off", err, "ai_disabled")
	if e.aiProvider.Calls != calls {
		t.Error("the provider was called after the switch went off")
	}

	for _, want := range []struct {
		action, object string
		n              int
	}{{"enable", "limits", 1}, {"disable", "limits", 1}, {"refresh", "provider", 3}, {"check", "provider", 1},
		{"update", "provider", 1}, {"update", "model", 1}, {"update", "routing", 1}} {
		if n := e.aiAudits(want.action, want.object); n != want.n {
			t.Errorf("%d audit rows for %s %s, want %d", n, want.action, want.object, want.n)
		}
	}
}

// Without a key the server works, and the provider cannot be used (AC-4).
func TestAiProviderWithoutKey(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	e.aiProvider.NotConfigured = true
	if _, err := admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	for _, req := range []*dentalv1.UpdateAiProviderRequest{
		{Id: "avalai", Enabled: true, Reason: "test"}, {Id: "avalai", IsDefault: true, Reason: "test"},
	} {
		_, err := admin.UpdateAiProvider(ctx, req)
		wantReason(t, "enable or default", err, "ai_provider_not_configured")
	}
	_, err := admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"})
	wantReason(t, "refresh", err, "ai_provider_not_configured")
	res, err := admin.CheckAiProvider(ctx, &dentalv1.CheckAiProviderRequest{Id: "avalai"})
	if err != nil || res.GetProvider().GetStatus() != dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_MISSING_CREDENTIALS || res.GetProvider().GetKeyConfigured() {
		t.Errorf("check = %v, %v", res, err)
	}
	if e.aiProvider.Calls != 0 {
		t.Error("the provider was called without a key")
	}
	_, err = admin.UpdateAiProvider(ctx, &dentalv1.UpdateAiProviderRequest{Id: "unknown", Reason: "test"})
	wantReason(t, "unknown provider", err, "invalid_argument")
}

func TestAiLimitsAndRate(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))

	wrong := aiTestLimits(func(l *dentalv1.AiLimits) { l.MaxImagesPerTurn = 5 })
	_, err := admin.UpdateAiLimits(ctx, &dentalv1.UpdateAiLimitsRequest{Limits: wrong, Reason: "test"})
	wantReason(t, "out of range", err, "ai_value_out_of_range")

	limits := aiTestLimits(func(l *dentalv1.AiLimits) {
		l.AiEnabled = true // ignored
		l.TurnTimeLimit.Seconds = 60
		l.DefaultMonthlyBudgetRials, l.DailyCostCapRials = proto.Int64(1_000_000), proto.Int64(2_000_000)
		l.SpendAlarmMarginRials, l.BalanceFloorRials, l.UnexplainedSpendTripRials = proto.Int64(10), proto.Int64(20), proto.Int64(30)
	})
	res, err := admin.UpdateAiLimits(ctx, &dentalv1.UpdateAiLimitsRequest{Limits: limits, Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	got := res.GetLimits()
	if got.GetAiEnabled() || got.GetTurnTimeLimit().AsDuration() != time.Minute || got.GetDefaultMonthlyBudgetRials() != 1_000_000 ||
		!slices.Equal(got.GetMissing(), []dentalv1.AiSetupItem{dentalv1.AiSetupItem_AI_SETUP_ITEM_EXCHANGE_RATE, dentalv1.AiSetupItem_AI_SETUP_ITEM_PRICING_POLICY}) {
		t.Errorf("limits = %v", got)
	}

	_, err = admin.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{UsdToRialDec: "0.0", Reason: "test"})
	wantReason(t, "rate 0", err, "ai_value_out_of_range")
	for _, rate := range []string{"900000", "912345.500000"} {
		if _, err := admin.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{UsdToRialDec: rate, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(`ai_audit WHERE object_type = 'exchange_rate' AND old_value->>'rials_per_usd' = '900000' AND new_value->>'rials_per_usd' = '912345.5'`); n != 1 {
		t.Errorf("%d audit rows with the old and the new rate, want 1", n)
	}

	// After an automatic stop the administrator says whether the key was replaced.
	if _, err := e.deps.DB.Exec(ctx, `UPDATE ai_settings SET ai_switched_by = 'system', ai_switched_by_id = NULL`); err != nil {
		t.Fatal(err)
	}
	_, err = admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test"})
	wantReason(t, "on after an automatic stop", err, "invalid_argument")
	if _, err := admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test", KeyReplaced: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
}

func TestAiOwner(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	e.register(1, "alice")
	alice := e.userID("alice")

	before, err := admin.GetAiOwner(ctx, &dentalv1.GetAiOwnerRequest{UserId: alice})
	if err != nil || !before.GetOwner().GetAiEnabled() || before.GetOwner().GetBalanceRials() != 0 || before.GetOwner().MonthlyBudgetRials != nil || len(before.GetOwner().GetClinics()) != 1 ||
		before.GetOwner().GetClinics()[0].GetEnabled() {
		t.Fatalf("owner = %v, %v", before, err)
	}
	after, err := admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: alice, AiEnabled: true, MonthlyBudgetRials: proto.Int64(500), Reason: "test"})
	if err != nil || !after.GetOwner().GetAiEnabled() || after.GetOwner().GetEffectiveBudgetRials() != 500 {
		t.Fatalf("owner = %v, %v", after, err)
	}
	after, err = admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: alice, Reason: "test"})
	if err != nil || after.GetOwner().GetAiEnabled() || after.GetOwner().MonthlyBudgetRials != nil {
		t.Errorf("owner off = %v, %v", after, err)
	}
	if n := e.aiAudits("update", "owner"); n != 2 {
		t.Errorf("%d audit rows, want 2", n)
	}
	_, err = admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: make([]byte, 16), Reason: "test"})
	wantReason(t, "unknown owner", err, "user_not_found")
}
