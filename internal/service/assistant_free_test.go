package service

import (
	"testing"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// newFreeEnv is newAssistantEnv with a free company that is asked first.
func newFreeEnv(t *testing.T, free, paid func(n int, req provider.ChatRequest) (provider.ChatReply, error)) (*assistantEnv, *fake.Substitute) {
	t.Helper()
	e := newAssistantEnv(t, paid)
	substitute := &fake.Substitute{Script: fake.Script{Provider: fake.Provider{ID: "freemodel"}, Answer: free}, Free: map[string]bool{assistantModel: true}}
	e.service.d.AIProviders = append(e.service.d.AIProviders, substitute)
	e.store.standing.free = substitute
	return e, substitute
}

func answersWith(usage provider.Usage) func(int, provider.ChatRequest) (provider.ChatReply, error) {
	return func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return provider.ChatReply{Text: "Hello", Usage: &usage}, nil
	}
}

// The owner pays the same whoever answers; what a free company answers costs us nothing.
func TestFreeAnswerHasTheSamePrice(t *testing.T) {
	usage := provider.Usage{Input: 1000, Cached: 100, Output: 200, Total: 1200}
	paid := newAssistantEnv(t, answersWith(usage))
	paid.start(startRequest(1, "Hello"))
	want := paid.store.results[0]

	e, free := newFreeEnv(t, answersWith(usage), answersWith(usage))
	if turn := e.start(startRequest(1, "Hello")); turn.GetAssistantMessage() != "Hello" {
		t.Fatalf("turn = %v", turn)
	}
	if len(free.Requests()) != 1 || len(e.ai.Requests()) != 0 {
		t.Fatalf("%d free and %d paid requests, want 1 and 0", len(free.Requests()), len(e.ai.Requests()))
	}
	got, call := e.store.results[0], e.store.calls[0]
	if want.chargeRials.Sign() <= 0 || got.chargeRials.Cmp(want.chargeRials) != 0 {
		t.Errorf("charge %s, want %s", got.chargeRials.FloatString(6), want.chargeRials.FloatString(6))
	}
	if got.costRials.Sign() != 0 || got.costUSD.Sign() != 0 || call.reservedCost.Sign() != 0 || call.providerKey != "freemodel" {
		t.Errorf("cost %s, reserved %s, company %s", got.costRials.FloatString(6), call.reservedCost.FloatString(6), call.providerKey)
	}
	if call.reservedCharge.Cmp(paid.store.calls[0].reservedCharge) != 0 {
		t.Errorf("reserved charge %s, want %s", call.reservedCharge.FloatString(6), paid.store.calls[0].reservedCharge.FloatString(6))
	}

	// A count of tokens that is too high is not charged beyond the worst case.
	e, _ = newFreeEnv(t, answersWith(provider.Usage{Input: 1 << 30, Output: 1, Total: 1<<30 + 1}), nil)
	e.start(startRequest(1, "Hello"))
	if got := e.store.results[0].chargeRials; got.Cmp(e.store.calls[0].reservedCharge) != 0 {
		t.Errorf("charge %s, want the worst case %s", got.FloatString(6), e.store.calls[0].reservedCharge.FloatString(6))
	}
}

// Whatever goes wrong at the free company, the other one answers, and only its answer is charged.
func TestFreeFailureGoesToTheOtherCompany(t *testing.T) {
	for name, failure := range map[string]*provider.Error{
		"tokens used up": {Category: provider.RateLimited, Status: 402},
		"too many":       {Category: provider.RateLimited, Status: 429},
		"down":           {Category: provider.Unavailable, Status: 503},
		"no answer":      {Category: provider.Timeout},
		"refused":        {Category: provider.BadRequest, Status: 400},
	} {
		e, free := newFreeEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return provider.ChatReply{}, failure },
			answersWith(provider.Usage{Input: 1000, Output: 200, Total: 1200}))
		if turn := e.start(startRequest(1, "Hello")); turn.GetAssistantMessage() != "Hello" {
			t.Errorf("%s: %v", name, turn)
			continue
		}
		if len(free.Requests()) != 1 || len(e.ai.Requests()) != 1 {
			t.Errorf("%s: %d free and %d paid requests", name, len(free.Requests()), len(e.ai.Requests()))
		}
		first, second := e.store.results[0], e.store.results[1]
		if first.chargeRials.Sign() != 0 || first.costRials.Sign() != 0 || second.chargeRials.Sign() <= 0 || second.costRials.Sign() <= 0 {
			t.Errorf("%s: records %+v and %+v", name, first, second)
		}
	}

	// The kill switch stops both.
	e, _ := newFreeEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return provider.ChatReply{}, provider.ErrDisabled
	}, nil)
	if turn := e.start(startRequest(1, "Hello")); turn.GetFailureReason() != reasonAiDisabled || len(e.ai.Requests()) != 0 {
		t.Errorf("switched off: %v after %d paid requests", turn, len(e.ai.Requests()))
	}
	// Both fail: one attempt each.
	down := func(int, provider.ChatRequest) (provider.ChatReply, error) {
		return provider.ChatReply{}, &provider.Error{Category: provider.Unavailable, Status: 503}
	}
	e, free := newFreeEnv(t, down, down)
	if turn := e.start(startRequest(1, "Hello")); turn.GetFailureReason() != reasonAiUnavailable || len(free.Requests()) != 1 || len(e.ai.Requests()) != 1 {
		t.Errorf("both down: %v", turn)
	}
}

func TestWhenTheFreeCompanyIsNotAsked(t *testing.T) {
	answer := answersWith(provider.Usage{Input: 10, Output: 2, Total: 12})
	for name, change := range map[string]func(e *assistantEnv, free *fake.Substitute){
		"not allowed":         func(e *assistantEnv, _ *fake.Substitute) { e.store.standing.free = nil },
		"another model":       func(_ *assistantEnv, free *fake.Substitute) { free.Free = nil },
		"last call of a turn": func(e *assistantEnv, _ *fake.Substitute) { e.store.standing.limits.TurnMaxProviderCalls = 1 },
	} {
		e, free := newFreeEnv(t, answer, answer)
		change(e, free)
		if turn := e.start(startRequest(1, "Hello")); turn.GetAssistantMessage() != "Hello" || len(free.Requests()) != 0 || len(e.ai.Requests()) != 1 {
			t.Errorf("%s: %v, %d free and %d paid requests", name, turn, len(free.Requests()), len(e.ai.Requests()))
		}
	}
}
