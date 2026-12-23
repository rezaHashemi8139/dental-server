package fake

import (
	"context"
	"sync"

	"dental-server/internal/ai/provider"
)

// Chat is a Provider that also answers chats, from a script.
type Chat struct {
	Provider
	// Answer gives the reply to the n-th request (from 0). It may block, or return an error.
	Answer func(n int, req provider.ChatRequest) (provider.ChatReply, error)
	// Costs gives the exact costs of requests. nil: none is known.
	Costs func(requestIDs []string) ([]provider.ExactCost, error)

	mu       sync.Mutex
	requests []provider.ChatRequest
}

var (
	_ provider.Chatter      = (*Chat)(nil)
	_ provider.CostReporter = (*Chat)(nil)
)

func (p *Chat) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatReply, error) {
	p.mu.Lock()
	n := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return p.Answer(n, req)
}

func (p *Chat) ExactCosts(_ context.Context, requestIDs []string) ([]provider.ExactCost, error) {
	if p.Costs == nil {
		return nil, nil
	}
	return p.Costs(requestIDs)
}

// Requests are the requests so far.
func (p *Chat) Requests() []provider.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.ChatRequest(nil), p.requests...)
}
