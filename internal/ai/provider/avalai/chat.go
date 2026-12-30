package avalai

import (
	"context"
	"encoding/json"
	"regexp"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/openai"
)

var _ provider.Chatter = (*Client)(nil)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// Chat sends POST /v1/chat/completions.
func (c *Client) Chat(ctx context.Context, req provider.ChatRequest) (provider.ChatReply, error) {
	body, err := json.Marshal(openai.ChatBody(req))
	if err != nil {
		return provider.ChatReply{}, &provider.Error{Category: provider.BadRequest}
	}
	res, err := c.do(ctx, "POST", "/v1/chat/completions", nil, "application/json", body)
	requestID := ""
	if res != nil {
		requestID = requestIDOf(res.header)
	}
	if err != nil {
		return provider.ChatReply{RequestID: requestID}, err
	}
	reply, ok := openai.ParseChat(res.body)
	reply.RequestID = requestID
	if !ok {
		return reply, &provider.Error{Category: provider.InvalidResponse, Status: 200}
	}
	return reply, nil
}
