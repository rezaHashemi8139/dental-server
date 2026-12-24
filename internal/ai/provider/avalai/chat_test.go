package avalai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"dental-server/internal/ai/provider"
)

func TestChat(t *testing.T) {
	var sent map[string]any
	server, calls := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+canary {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		w.Header().Set("avalai-request-id", "req-1")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"a","type":"function","function":{"name":"list_doctors","arguments":"{}"}}]}}],
			"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,
				"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":5}}}`)
	})
	reply, err := newTestClient(server.URL, on).Chat(t.Context(), provider.ChatRequest{
		Model: "m", MaxTokens: 300, RequestID: "id-1",
		Messages: []provider.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "u"},
			{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "list_doctors", Arguments: "{}"}}},
			{Role: "tool", ToolCallID: "c1", Content: "r"}},
		Tools: []provider.Tool{{Name: "list_doctors", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil || calls.Load() != 1 {
		t.Fatalf("error %v after %d calls", err, calls.Load())
	}
	want := provider.ChatReply{RequestID: "req-1", ToolCalls: []provider.ToolCall{{ID: "a", Name: "list_doctors", Arguments: "{}"}},
		Usage: &provider.Usage{Input: 100, Cached: 40, Output: 20, Reasoning: 5, Total: 120}}
	if !reflect.DeepEqual(reply, want) {
		t.Errorf("reply = %+v", reply)
	}
	var expected map[string]any
	if err := json.Unmarshal([]byte(`{"model":"m","max_tokens":300,"safety_identifier":"id-1","tool_choice":"auto","parallel_tool_calls":false,
		"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"list_doctors","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"c1","content":"r"}],
		"tools":[{"type":"function","function":{"name":"list_doctors","description":"d","parameters":{"type":"object"}}}]}`), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent, expected) {
		t.Errorf("sent %v", sent)
	}
}

// A photo goes as its bytes, after the text it belongs to; other messages stay plain text.
func TestChatWithPhotos(t *testing.T) {
	body := chatBody(provider.ChatRequest{Model: "m", MaxTokens: 1, Messages: []provider.Message{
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
		data, err := json.Marshal(chatBody(provider.ChatRequest{Model: model, MaxTokens: 2048}))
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
		if got := chatBody(provider.ChatRequest{Model: model, MaxTokens: 1}).ReasoningEffort; got != want {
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
		if reply, ok := parseChat([]byte(test.body)); ok != test.ok || !test.check(reply) {
			t.Errorf("%s: %+v, %v", test.name, reply, ok)
		}
	}
}

func TestChatErrors(t *testing.T) {
	const marker = "the user's words"
	server, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("avalai-request-id", "bad id!")
		_, _ = io.WriteString(w, `{"error":"`+marker+`"}`)
	})
	reply, err := newTestClient(server.URL, on).Chat(t.Context(), provider.ChatRequest{Model: "m"})
	wantError(t, err, provider.InvalidResponse, 200, marker)
	if reply.RequestID != "" {
		t.Errorf("request id %q", reply.RequestID)
	}

	// The id of an answer that failed, or that broke off, is kept: the call may have been paid.
	for _, status := range []int{502, 504, 408, 400, 200} {
		failing, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("avalai-request-id", "req-2")
			if status == 200 {
				w.Header().Set("Content-Length", "1000")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, marker)
		})
		reply, err := newTestClient(failing.URL, on).Chat(t.Context(), provider.ChatRequest{Model: "m"})
		if err == nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "req-2") || reply.RequestID != "req-2" {
			t.Errorf("status %d: %+v, %v", status, reply, err)
		}
	}

	// One attempt, whatever happens.
	broken, calls := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, marker)
	})
	_, err = newTestClient(broken.URL, on).Chat(t.Context(), provider.ChatRequest{Model: "m"})
	wantError(t, err, provider.Unavailable, 500, marker)
	if calls.Load() != 1 {
		t.Errorf("%d requests after an error, want 1", calls.Load())
	}

	// With the kill switch off nothing is sent.
	idle, calls := serve(t, func(http.ResponseWriter, *http.Request) {})
	_, err = newTestClient(idle.URL, func(context.Context) bool { return false }).Chat(t.Context(), provider.ChatRequest{Model: "m"})
	if !errors.Is(err, provider.ErrDisabled) || calls.Load() != 0 {
		t.Errorf("error %v after %d calls", err, calls.Load())
	}
}
