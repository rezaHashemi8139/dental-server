package fake

import (
	"context"
	"sync"

	"dental-server/internal/ai/provider"
)

// Chat is a Provider that also answers chats and hears recordings, from a script.
type Chat struct {
	Provider
	// Answer gives the reply to the n-th request (from 0). It may block, or return an error.
	Answer func(n int, req provider.ChatRequest) (provider.ChatReply, error)
	// Hear gives the reply to a recording. It may block, or return an error.
	Hear func(req provider.TranscriptionRequest) (provider.TranscriptionReply, error)
	// Costs gives the exact costs of requests. nil: none is known.
	Costs func(requestIDs []string) ([]provider.ExactCost, error)

	mu       sync.Mutex
	requests []provider.ChatRequest
	heard    []provider.TranscriptionRequest
}

var (
	_ provider.Chatter      = (*Chat)(nil)
	_ provider.CostReporter = (*Chat)(nil)
	_ provider.Transcriber  = (*Chat)(nil)
)

func (p *Chat) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatReply, error) {
	p.mu.Lock()
	n := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return p.Answer(n, req)
}

func (p *Chat) Transcribe(_ context.Context, req provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
	p.mu.Lock()
	p.heard = append(p.heard, req)
	p.mu.Unlock()
	return p.Hear(req)
}

// Heard are the recordings so far.
func (p *Chat) Heard() []provider.TranscriptionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.TranscriptionRequest(nil), p.heard...)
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
