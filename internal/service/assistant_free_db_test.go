package service

import (
	"testing"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// The free company is asked only when it is switched on and the owner accepted a text that covers
// every AI server. Its call is charged in the books, but cost nothing.
func TestFreeCompanyInDatabase(t *testing.T) {
	usage := &provider.Usage{Input: 1000, Output: 200, Total: 1200}
	answer := func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return provider.ChatReply{Text: "Done", Usage: usage}, nil
	}
	e := newAssistantDB(t, answer)
	free := &fake.Substitute{Script: fake.Script{Provider: fake.Provider{ID: "freemodel"}, Answer: answer}, Free: map[string]bool{"m": true}}
	e.deps.AIProviders = append(e.deps.AIProviders, free)

	turn := byte(0)
	ask := func(name string, wantFree, wantPaid int) {
		t.Helper()
		turn++
		if got := e.start(startRequest(turn, "Hello")); got.GetAssistantMessage() != "Done" {
			t.Fatalf("%s: %v", name, got)
		}
		if len(free.Requests()) != wantFree || len(e.ai.Requests()) != wantPaid {
			t.Errorf("%s: %d free and %d paid requests, want %d and %d", name, len(free.Requests()), len(e.ai.Requests()), wantFree, wantPaid)
		}
	}
	ask("the text names a company", 0, 1)
	e.deps.AIDisclosure.AnyServer = true
	e.exec(`UPDATE ai_providers SET enabled = false WHERE key = 'freemodel'`)
	ask("switched off", 0, 2)
	e.exec(`UPDATE ai_providers SET enabled = true WHERE key = 'freemodel'`)
	ask("switched on", 1, 2)

	if n := e.count(`ai_provider_calls f JOIN ai_provider_calls p ON p.provider_key = 'avalai' AND p.charge_rials = f.charge_rials AND p.reserved_charge_rials = f.reserved_charge_rials
		WHERE f.provider_key = 'freemodel' AND f.charge_rials > 0 AND f.cost_rials = 0 AND f.reserved_cost_rials = 0 AND f.est_cost_usd = 0 AND f.cost_status = 'estimated' AND p.cost_rials > 0`); n != 2 {
		t.Errorf("the free call matches the price of %d of 2 paid calls", n)
	}
	if n := e.count(`ai_cost_queue WHERE provider_key = 'freemodel'`); n != 0 {
		t.Errorf("%d costs of free calls are looked up", n)
	}

	free.Answer = func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return provider.ChatReply{}, &provider.Error{Category: provider.RateLimited, Status: 402}
	}
	ask("tokens used up", 2, 3)
	if n := e.count(`ai_provider_calls WHERE provider_key = 'freemodel' AND status = 'failed' AND http_status = 402 AND charge_rials = 0 AND cost_rials = 0`); n != 1 {
		t.Errorf("%d records of the refused call, want 1", n)
	}
	e.wantBooks("free company")
}
