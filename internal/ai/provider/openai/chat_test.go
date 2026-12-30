package openai

import (
	"encoding/json"
	"testing"

	"dental-server/internal/ai/provider"
)

// A photo goes as its bytes, after the text it belongs to; other messages stay plain text.
func TestChatWithPhotos(t *testing.T) {
	body := ChatBody(provider.ChatRequest{Model: "m", MaxTokens: 1, Messages: []provider.Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "u", Images: []provider.Image{{MimeType: "image/jpeg", Data: []byte("one")}, {MimeType: "image/webp", Data: []byte{0xFB, 0xFF}}}},
		{Role: "user", Images: []provider.Image{{MimeType: "image/png", Data: []byte("x")}}}}})
	got, err := json.Marshal(body.Messages)
	const want = `[{"role":"system","content":"s"},` +
		`{"role":"user","content":[{"type":"text","text":"u"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,b25l"}},` +
		`{"type":"image_url","image_url":{"url":"data:image/webp;base64,+/8="}}]},` +
		`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}}]}]`
	if err != nil || string(got) != want {
		t.Errorf("%s, %v", got, err)
	}
}

// Every request carries the output limit, under the one name its model knows.
func TestChatOutputLimit(t *testing.T) {
	for model, name := range map[string]string{"gpt-6-luna": "max_completion_tokens", "o4-mini": "max_completion_tokens",
		"gemini-3.1-flash-lite": "max_tokens", "openchat": "max_tokens"} {
		data, err := json.Marshal(ChatBody(provider.ChatRequest{Model: model, MaxTokens: 2048}))
		var body map[string]any
		if err != nil || json.Unmarshal(data, &body) != nil {
			t.Fatal(err)
		}
		_, old := body["max_tokens"]
		_, renamed := body["max_completion_tokens"]
		if body[name] != 2048.0 || old == renamed {
			t.Errorf("%s: %s", model, data)
		}
	}
}

func TestChatReasoning(t *testing.T) {
	for model, want := range map[string]string{"gpt-6-luna": "none", "gpt-6-luna-2026-10-01": "none", "gpt-6-luna-fast": "", "gpt-6.2-sol": "",
		"gemini-3.1-flash-lite": ""} {
		if got := ChatBody(provider.ChatRequest{Model: model, MaxTokens: 1}).ReasoningEffort; got != want {
			t.Errorf("%s: reasoning effort %q, want %q", model, got, want)
		}
	}
}

func TestChatAnswers(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}`
	for _, test := range []struct {
		name, body string
		ok         bool
		check      func(provider.ChatReply) bool
	}{
		{"text", `{"choices":[{"finish_reason":"stop","message":{"content":"hi"}}],` + usage + `}`, true,
			func(r provider.ChatReply) bool { return r.Text == "hi" && r.Usage.Total == 3 }},
		{"filtered", `{"choices":[{"finish_reason":"content_filter","message":{"content":""}}]}`, true,
			func(r provider.ChatReply) bool { return r.Refused && r.Usage == nil }},
		{"cut off", `{"choices":[{"finish_reason":"length","message":{"content":"h"}}]}`, true,
			func(r provider.ChatReply) bool { return r.CutOff }},
		{"no choice", `{"choices":[],` + usage + `}`, false, func(r provider.ChatReply) bool { return r.Usage != nil }},
		{"negative usage", `{"choices":[],"usage":{"prompt_tokens":-1}}`, false, func(r provider.ChatReply) bool { return r.Usage == nil }},
		{"cached above input", `{"choices":[],"usage":{"prompt_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}`, false,
			func(r provider.ChatReply) bool { return r.Usage == nil }},
		{"not JSON", `<html>`, false, func(provider.ChatReply) bool { return true }},
	} {
		if reply, ok := ParseChat([]byte(test.body)); ok != test.ok || !test.check(reply) {
			t.Errorf("%s: %+v, %v", test.name, reply, ok)
		}
	}
}
