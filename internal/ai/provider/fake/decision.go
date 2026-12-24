package fake

import (
	"context"
	"sync"

	"dental-server/internal/ai/provider"
)

// chat has another name than Chat only so that the method Chat is not hidden by the field.
type chat = Chat

// Decisions is a Chat that also answers yes-or-no questions, from a script.
type Decisions struct {
	*chat
	// Judge gives the reply to a question. It may block, or return an error.
	Judge func(req provider.DecisionRequest) (provider.DecisionReply, error)

	mu    sync.Mutex
	asked []provider.DecisionRequest
}

var (
	_ provider.Chatter = (*Decisions)(nil)
	_ provider.Decider = (*Decisions)(nil)
)

func NewDecisions(chats *Chat, judge func(provider.DecisionRequest) (provider.DecisionReply, error)) *Decisions {
	return &Decisions{chat: chats, Judge: judge}
}

func (p *Decisions) Decide(_ context.Context, req provider.DecisionRequest) (provider.DecisionReply, error) {
	p.mu.Lock()
	p.asked = append(p.asked, req)
	p.mu.Unlock()
	return p.Judge(req)
}

// Asked are the questions so far.
func (p *Decisions) Asked() []provider.DecisionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.DecisionRequest(nil), p.asked...)
}
