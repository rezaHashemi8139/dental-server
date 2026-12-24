package avalai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"

	"dental-server/internal/ai/provider"
)

var _ provider.Chatter = (*Client)(nil)

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Arguments   *string         `json:"arguments,omitempty"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatMessage struct {
	Role string `json:"role"`
	// The text, or a []chatPart when there are photos, or nil.
	Content    any        `json:"content"`
	ToolCalls  []chatCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type chatPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

// chatContent is the content of a message. A photo goes as a data URL made here of its own bytes:
// no address from outside is ever sent, since AvalAI would fetch it.
func chatContent(m provider.Message) any {
	if len(m.Images) == 0 {
		if len(m.ToolCalls) > 0 && m.Content == "" {
			return nil
		}
		return m.Content
	}
	var parts []chatPart
	if m.Content != "" {
		parts = append(parts, chatPart{Type: "text", Text: m.Content})
	}
	for _, image := range m.Images {
		parts = append(parts, chatPart{Type: "image_url", ImageURL: &chatImageURL{
			URL: "data:" + image.MimeType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)}})
	}
	return parts
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	// The same limit under two names, see openAIModel. Exactly one is sent.
	MaxTokens           int    `json:"max_tokens,omitempty"`
	MaxCompletionTokens int    `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	// Random for every request, so that a lost reply can be found again; not the user's id.
	SafetyIdentifier  string     `json:"safety_identifier"`
	Tools             []chatTool `json:"tools,omitempty"`
	ToolChoice        string     `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool      `json:"parallel_tool_calls,omitempty"`
}

// chatAnswer is what is read of the answer; the rest is ignored.
type chatAnswer struct {
	Choices []struct {
		Message struct {
			Content   *string    `json:"content"`
			ToolCalls []chatCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int32 `json:"prompt_tokens"`
		CompletionTokens int32 `json:"completion_tokens"`
		TotalTokens      int32 `json:"total_tokens"`
		PromptDetails    struct {
			CachedTokens int32 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails struct {
			ReasoningTokens int32 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// openAIModel: OpenAI replaced max_tokens by max_completion_tokens, and its reasoning models
// refuse the old name. Other companies' models know only the old one.
var openAIModel = regexp.MustCompile(`^(gpt-|o[0-9]|chatgpt-)`)

// effortNone: a model that reasons unless it is told not to, and that calls tools in chat
// completions only with "none". Other models may refuse the word, so it goes to no other.
var effortNone = regexp.MustCompile(`^gpt-6-luna(-[0-9]{4}-[0-9]{2}-[0-9]{2})?$`)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// Chat sends POST /v1/chat/completions.
func (c *Client) Chat(ctx context.Context, req provider.ChatRequest) (provider.ChatReply, error) {
	body, err := json.Marshal(chatBody(req))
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
	reply, ok := parseChat(res.body)
	reply.RequestID = requestID
	if !ok {
		return reply, &provider.Error{Category: provider.InvalidResponse, Status: 200}
	}
	return reply, nil
}

func chatBody(req provider.ChatRequest) chatRequest {
	body := chatRequest{Model: req.Model, MaxTokens: req.MaxTokens, SafetyIdentifier: req.RequestID}
	if openAIModel.MatchString(req.Model) {
		body.MaxTokens, body.MaxCompletionTokens = 0, req.MaxTokens
	}
	if effortNone.MatchString(req.Model) {
		body.ReasoningEffort = "none"
	}
	for _, m := range req.Messages {
		message := chatMessage{Role: m.Role, Content: chatContent(m), ToolCallID: m.ToolCallID}
		for _, call := range m.ToolCalls {
			message.ToolCalls = append(message.ToolCalls, chatCall{ID: call.ID, Type: "function",
				Function: chatFunction{Name: call.Name, Arguments: &call.Arguments}})
		}
		body.Messages = append(body.Messages, message)
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, chatTool{Type: "function",
			Function: chatFunction{Name: t.Name, Description: t.Description, Parameters: t.Parameters}})
	}
	if len(body.Tools) > 0 {
		body.ToolChoice, body.ParallelToolCalls = "auto", &req.ParallelTools
		if req.NoToolCalls {
			body.ToolChoice = "none"
		}
	}
	return body
}

// parseChat reads an answer. ok is false when it has no usable choice; what it says about
// usage is kept anyway.
func parseChat(body []byte) (reply provider.ChatReply, ok bool) {
	var in chatAnswer
	if err := json.Unmarshal(body, &in); err != nil {
		return reply, false
	}
	if u := in.Usage; u != nil && u.PromptTokens >= 0 && u.CompletionTokens >= 0 && u.TotalTokens >= 0 &&
		u.PromptDetails.CachedTokens >= 0 && u.PromptDetails.CachedTokens <= u.PromptTokens && u.CompletionDetails.ReasoningTokens >= 0 {
		reply.Usage = &provider.Usage{Input: u.PromptTokens, Cached: u.PromptDetails.CachedTokens, Output: u.CompletionTokens,
			Reasoning: u.CompletionDetails.ReasoningTokens, Total: u.TotalTokens}
	}
	if len(in.Choices) == 0 {
		return reply, false
	}
	choice := in.Choices[0]
	if choice.Message.Content != nil {
		reply.Text = *choice.Message.Content
	}
	for _, call := range choice.Message.ToolCalls {
		arguments := ""
		if call.Function.Arguments != nil {
			arguments = *call.Function.Arguments
		}
		reply.ToolCalls = append(reply.ToolCalls, provider.ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: arguments})
	}
	reply.Refused, reply.CutOff = choice.FinishReason == "content_filter", choice.FinishReason == "length"
	return reply, true
}
