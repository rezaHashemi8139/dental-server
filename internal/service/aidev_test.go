//go:build aidev

package service

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/internal/ai/provider"
)

func aiDevTestOptions(change func(*AIDevOptions)) AIDevOptions {
	o := AIDevOptions{Admin: "root", Model: "tools-1", DailyCapRials: 1_000_000, TomanPerUSD: 115_000, MarkupPercent: 20,
		MaxCallsPerTurn: 4, MaxOutputTokensPerCall: 2048, UserTurnsPerMinute: 6}
	if change != nil {
		change(&o)
	}
	return o
}

// Every value must be given, and none above the limits of the trial.
func TestAIDevOptions(t *testing.T) {
	if err := aiDevTestOptions(nil).check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*AIDevOptions){
		"no admin":         func(o *AIDevOptions) { o.Admin = "" },
		"no model":         func(o *AIDevOptions) { o.Model = "" },
		"no cap":           func(o *AIDevOptions) { o.DailyCapRials = 0 },
		"negative cap":     func(o *AIDevOptions) { o.DailyCapRials = -1 },
		"no rate":          func(o *AIDevOptions) { o.TomanPerUSD = 0 },
		"no markup":        func(o *AIDevOptions) { o.MarkupPercent = -1 },
		"no calls":         func(o *AIDevOptions) { o.MaxCallsPerTurn = 0 },
		"5 calls":          func(o *AIDevOptions) { o.MaxCallsPerTurn = 5 },
		"no tokens":        func(o *AIDevOptions) { o.MaxOutputTokensPerCall = 0 },
		"2049 tokens":      func(o *AIDevOptions) { o.MaxOutputTokensPerCall = 2049 },
		"no turns":         func(o *AIDevOptions) { o.UserTurnsPerMinute = 0 },
		"7 turns a minute": func(o *AIDevOptions) { o.UserTurnsPerMinute = 7 },
	} {
		if err := aiDevTestOptions(change).check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// 31 days at the cap, charged with the markup, stay below the monthly budget.
	for _, cap := range []int64{1, 1_000_000, 100_000_000} {
		for _, markup := range []int64{0, 20, 33, 1000} {
			if budget := aiDevBudget(cap, markup); budget*100 <= cap*31*(100+markup) || budget < 10_000_000 {
				t.Errorf("cap %d, markup %d: budget %d", cap, markup, budget)
			}
		}
	}
	if err := aiDevTestOptions(func(o *AIDevOptions) { o.DailyCapRials = 1 }).check(); err != nil {
		t.Errorf("a cap of 1 rial: %v", err)
	}
	if !strings.HasPrefix(aiDevReason, "aidev:") || !strings.Contains(aiDevDisclosureText, "LOCAL TEST, INVENTED DATA ONLY") {
		t.Error("the marks of the trial are missing")
	}
}

func TestSealedReplyOverhead(t *testing.T) {
	sealed, err := (&AssistantService{keys: mustTurnKeys(t)}).seal(&turnState{Text: "Hello"}, make([]byte, 16), Session{})
	if err != nil || len(sealed)-sealedReplyOverhead != len("Hello") {
		t.Errorf("length %d, %v", len(sealed)-sealedReplyOverhead, err)
	}
	if reasoningText(0) == "0" || reasoningText(12) != "12" {
		t.Error("0 reasoning tokens shown as a fact")
	}
}

// From an empty database to a clinic that may use AI, and off again. Needs the test database.
func TestAIDevOnAndOff(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	yes := true
	model := chatModel("tools-1", "0.1", "0.5")
	model.FunctionCalling = &yes
	e.aiProvider.Models = provider.Catalogue{Models: []provider.Model{model, chatModel("text-1", "0.01", "0.01")}}
	e.register(1, "owner")
	e.newAdmin("root")
	var clinicID pgtype.UUID
	if err := e.deps.DB.QueryRow(ctx, `SELECT id FROM clinics`).Scan(&clinicID); err != nil {
		t.Fatal(err)
	}
	if _, err := AIDevOn(ctx, e.deps, aiDevTestOptions(nil)); err == nil || !strings.Contains(err.Error(), "AI_ALLOWED_CLINICS") {
		t.Errorf("a clinic that is not allowed: %v", err)
	}
	e.deps.AIAllowedClinics = map[[16]byte]bool{clinicID.Bytes: true}
	if n := e.count(`subscriptions WHERE canceled_at IS NULL AND ends_at > now()`); n == 0 {
		e.subscribe("owner", 1, 1, 30)
	}
	on := func() bool { return e.count(`ai_settings WHERE ai_enabled`) == 1 }

	// Someone who is not an administrator changes nothing.
	if _, err := AIDevOn(ctx, e.deps, aiDevTestOptions(func(o *AIDevOptions) { o.Admin = "nobody" })); err == nil || e.count(`ai_audit`) != 0 {
		t.Errorf("unknown administrator: %v, %d audit rows", err, e.count(`ai_audit`))
	}
	// A model that cannot call tools: refused with the ones that can, and off again.
	_, err := AIDevOn(ctx, e.deps, aiDevTestOptions(func(o *AIDevOptions) { o.Model = "text-1" }))
	if err == nil || !strings.Contains(err.Error(), "tools-1  0.1  0.5") || on() {
		t.Errorf("model without tools: %v, on %v", err, on())
	}

	// First with a cap of 1 rial, then the real one.
	if _, err := AIDevCap(ctx, e.deps, "nobody", 1); err == nil {
		t.Error("cap by an unknown administrator")
	}
	summary, err := AIDevOn(ctx, e.deps, aiDevTestOptions(func(o *AIDevOptions) { o.DailyCapRials = 1 }))
	if err != nil || !on() || strings.Count(summary, "tools-1, USD 0.1 in and 0.5 out") != 2 || !strings.Contains(summary, "Daily cap: 0.10 toman") ||
		!strings.Contains(summary, "4 calls per turn, 2048 output tokens per call, 6 turns per minute") {
		t.Fatalf("on = %q, %v", summary, err)
	}
	summary, err = AIDevCap(ctx, e.deps, "root", 1_000_000)
	if err != nil || !on() || !strings.Contains(summary, "Daily cap: 100000.00 toman, of which 0.00 are counted today") {
		t.Fatalf("cap = %q, %v", summary, err)
	}
	if cost, err := AIDevCost(ctx, e.deps); err != nil || !strings.Contains(cost, "No paid call") {
		t.Errorf("cost = %q, %v", cost, err)
	}
	standing, err := loadAiStanding(ctx, e.deps, e.deps.DB, clinicID, e.deps.Now())
	if err != nil || standing.refusal(pgtype.UUID{}) != "" {
		t.Fatalf("standing = %+v, %v", standing, err)
	}
	if l := standing.limits; *l.DailyCostCapRials != 1_000_000 || *standing.budget() != 38_400_000 || l.TurnMaxProviderCalls != 4 ||
		l.CallMaxOutputTokens != 2048 || l.UserTurnsPerMinute != 6 || standing.rate != "1150000.000000" {
		t.Errorf("limits = %+v, rate %s", l, standing.rate)
	}
	if n := e.count(`ai_routing_policies r JOIN ai_models m ON m.id = r.fixed_model_id WHERE m.model_key = 'tools-1'`); n != 2 {
		t.Errorf("%d routes to the model, want 2", n)
	}
	if n := e.count(`ai_audit a WHERE a.actor_type <> 'admin' OR a.actor_name <> 'root' OR (a.reason NOT LIKE 'aidev:%' AND a.action <> 'refresh')`); n != 0 {
		t.Errorf("%d audit rows that do not say who and why", n)
	}
	if n := e.count(`ai_clinic_settings WHERE changed_by_name LIKE 'aidev:%' AND disclosure_version = 4294967295`); n != 1 {
		t.Error("the opt-in is not marked as a test")
	}

	if err := AIDevOff(ctx, e.deps, "root"); err != nil || on() {
		t.Errorf("off: %v, on %v", err, on())
	}
}
