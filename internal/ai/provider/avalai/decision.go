package avalai

import (
	"context"
	"encoding/json"

	"dental-server/internal/ai/provider"
)

var _ provider.Decider = (*Client)(nil)

type decisionQuestion struct {
	Type         string `json:"type"`
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
}

type decisionRequest struct {
	Model     string             `json:"model"`
	Input     string             `json:"input"`
	Questions []decisionQuestion `json:"questions"`
}

type decisionAnswer struct {
	Name        string   `json:"name"`
	Probability *float64 `json:"probability"`
}

// Decide sends POST /v1/decisions with one question of the type "predicate".
func (c *Client) Decide(ctx context.Context, req provider.DecisionRequest) (provider.DecisionReply, error) {
	body, err := json.Marshal(decisionRequest{Model: req.Model, Input: req.Input,
		Questions: []decisionQuestion{{Type: "predicate", Name: req.Name, Instructions: req.Instructions}}})
	if err != nil {
		return provider.DecisionReply{}, &provider.Error{Category: provider.BadRequest}
	}
	res, err := c.do(ctx, "POST", "/v1/decisions", nil, "application/json", body)
	reply := provider.DecisionReply{}
	// Also an answer that failed can have been paid: its id finds the exact cost.
	if res != nil && requestIDPattern.MatchString(res.header.Get("avalai-request-id")) {
		reply.RequestID = res.header.Get("avalai-request-id")
	}
	if err != nil {
		return reply, err
	}
	if !parseDecision(res.body, req.Name, &reply) {
		return reply, &provider.Error{Category: provider.InvalidResponse, Status: 200}
	}
	return reply, nil
}

// parseDecision reads the answer to the question called name. It returns false when there is no
// usable one; what is said about usage is kept anyway.
func parseDecision(body []byte, name string, reply *provider.DecisionReply) bool {
	var in struct {
		Answers json.RawMessage `json:"answers"`
		Usage   *struct {
			Input  int32 `json:"input_tokens"`
			Output int32 `json:"output_tokens"`
			Total  int32 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &in) != nil {
		return false
	}
	if u := in.Usage; u != nil && u.Input >= 0 && u.Output >= 0 && u.Total >= 0 {
		reply.Usage = &provider.Usage{Input: u.Input, Output: u.Output, Total: u.Total}
	}
	// The documentation we have does not say whether the answers are a list or an object with the
	// questions' names as keys, so both are read. Remove one after the first real call.
	var list []decisionAnswer
	if json.Unmarshal(in.Answers, &list) != nil {
		var named map[string]decisionAnswer
		if json.Unmarshal(in.Answers, &named) != nil {
			return false
		}
		answer, ok := named[name]
		if !ok {
			return false
		}
		answer.Name = name
		list = []decisionAnswer{answer}
	}
	for _, answer := range list {
		if answer.Name == name && answer.Probability != nil && *answer.Probability >= 0 && *answer.Probability <= 1 {
			reply.Probability = *answer.Probability
			return true
		}
	}
	return false
}
