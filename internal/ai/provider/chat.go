package provider

import (
	"context"
	"encoding/json"
)

// Chatter is a provider that can answer a chat.
type Chatter interface {
	Provider
	// Chat makes exactly one paid request and never repeats it. The reply's RequestID and
	// Usage are set whenever the provider gave them, also next to an error.
	Chat(ctx context.Context, req ChatRequest) (ChatReply, error)
}

// ChatRequest is one request to a chat model.
type ChatRequest struct {
	Model    string
	Messages []Message
	Tools    []Tool
	// Answer in words: the tools are only there to explain earlier calls.
	NoToolCalls bool
	// Several tool calls in one answer are allowed.
	ParallelTools bool
	MaxTokens     int
	// A new random id for this request alone. It says nothing about the user.
	RequestID string
}

// Message is one message of a chat. Role is "system", "user", "assistant" or "tool".
type Message struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"` // assistant only
	// The call that a tool message answers.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// The photos that belong to the text; user only.
	Images []Image `json:"images,omitempty"`
}

// Image is a photo in one of the formats of internal/ai/media.
type Image struct {
	MimeType string `json:"mime_type"`
	Data     []byte `json:"data"`
}

// Tool describes a tool to the model.
type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// ToolCall is a call the model asks for. Nothing in it has been checked.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatReply is the model's answer.
type ChatReply struct {
	RequestID string
	Text      string
	ToolCalls []ToolCall
	// The provider's safety filter stopped it.
	Refused bool
	// It was cut off at MaxTokens.
	CutOff bool
	Usage  *Usage // nil: not stated
}

// Usage counts tokens. Cached is a part of Input, Reasoning a part of Output.
type Usage struct {
	Input, Cached, Output, Reasoning, Total int32
}

// inputMargin covers what a provider adds around the messages and tools.
const inputMargin = 1000

// maxImageTokens is more than a photo of internal/ai/media counts for in any model known on
// 2026-12-24: gpt-4o-mini comes nearest, with 48,169 tokens for a photo of 8 tiles.
const maxImageTokens = 50_000

// Images counts the photos of the request.
func (r ChatRequest) Images() int {
	n := 0
	for _, m := range r.Messages {
		n += len(m.Images)
	}
	return n
}

// MaxInputTokens is more than the request can use in input tokens: a token stands for at
// least one byte of text.
func (r ChatRequest) MaxInputTokens() int {
	size := inputMargin + maxImageTokens*r.Images()
	for _, m := range r.Messages {
		size += len(m.Content) + 20
		for _, c := range m.ToolCalls {
			size += len(c.ID) + len(c.Name) + len(c.Arguments) + 20
		}
	}
	for _, t := range r.Tools {
		size += len(t.Name) + len(t.Description) + len(t.Parameters) + 50
	}
	return size
}
