package provider

import "context"

// Decider is a provider with a model that answers a yes-or-no question about a text.
type Decider interface {
	Provider
	// Decide makes exactly one paid request and never repeats it. The reply's RequestID and
	// Usage are set whenever the provider gave them, also next to an error.
	Decide(ctx context.Context, req DecisionRequest) (DecisionReply, error)
}

// DecisionRequest asks one question about Input.
type DecisionRequest struct {
	Model string
	Input string
	// The question's name, and what it asks.
	Name         string
	Instructions string
}

// DecisionReply is the model's answer.
type DecisionReply struct {
	RequestID string
	// How likely the answer is yes, from 0 to 1.
	Probability float64
	Usage       *Usage // nil: not stated
}

// MaxInputTokens is more than the request can use in input tokens, as in ChatRequest.
func (r DecisionRequest) MaxInputTokens() int {
	return inputMargin + len(r.Input) + len(r.Name) + len(r.Instructions)
}
