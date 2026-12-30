package freemodel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

const (
	canary = "fm_canary0123456789canary0123456789"
	model  = "gpt-6-luna"
)

func on(context.Context) bool { return true }

// loopbackOnly keeps the tests on this computer, whatever address they are given.
func loopbackOnly(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return nil, fmt.Errorf("a test may not connect to %s", address)
	}
	return new(net.Dialer).DialContext(ctx, network, address)
}

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newClient(server.URL, secure.NewSecret(canary), on, loopbackOnly)
}

func chat(t *testing.T, c *Client) (provider.ChatReply, error) {
	t.Helper()
	return c.Chat(t.Context(), provider.ChatRequest{Model: model, MaxTokens: 10, Messages: []provider.Message{{Role: "user", Content: "hi"}}})
}

func TestChat(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+canary || !strings.Contains(string(body), `"model":"gpt-6-luna"`) {
			t.Errorf("request %s %s: %s", r.Method, r.URL, body)
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"hello"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	})
	reply, err := chat(t, c)
	if err != nil || reply.Text != "hello" || reply.RequestID != "" || reply.Usage == nil || reply.Usage.Total != 7 {
		t.Errorf("%+v, %v", reply, err)
	}
	if !c.Offers(model) || c.Offers("claude-opus-5-6") {
		t.Error("want exactly the models of the free plan")
	}
}

// After a failure nothing is asked for a while; a request that is itself wrong stops nothing.
func TestPauses(t *testing.T) {
	for _, test := range []struct {
		status   int
		body     string
		category provider.Category
		pause    time.Duration
	}{
		{402, "", provider.RateLimited, longPause},
		{401, "", provider.Auth, longPause},
		{403, "", provider.Auth, longPause},
		{404, "", provider.BadRequest, longPause},
		{429, "", provider.RateLimited, shortPause},
		{503, "", provider.Unavailable, troublePause},
		{200, "<html>", provider.InvalidResponse, troublePause},
		{302, "", provider.InvalidResponse, troublePause},
		{400, "", provider.BadRequest, 0},
		{413, "", provider.BadRequest, 0},
	} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body+"private text")
		})
		now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		c.now = func() time.Time { return now }
		_, err := chat(t, c)
		failed, ok := errors.AsType[*provider.Error](err)
		if !ok || failed.Category != test.category || failed.Status != test.status || strings.Contains(err.Error(), "private") {
			t.Errorf("%d: %v", test.status, err)
		}
		if c.Offers(model) != (test.pause == 0) {
			t.Errorf("%d: offered %v right after it", test.status, c.Offers(model))
		}
		if now = now.Add(test.pause - time.Second); test.pause > 0 && c.Offers(model) {
			t.Errorf("%d: offered too early", test.status)
		}
		if now = now.Add(time.Second); !c.Offers(model) {
			t.Errorf("%d: still not offered after %s", test.status, test.pause)
		}
	}
}

func TestNothingIsSentWhenOffOrWithoutKey(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") })
	c.allowed = func(context.Context) bool { return false }
	if _, err := chat(t, c); !errors.Is(err, provider.ErrDisabled) || !c.Offers(model) {
		t.Errorf("switched off: %v", err)
	}
	c.key = secure.Secret{}
	if _, err := chat(t, c); !errors.Is(err, provider.ErrNotConfigured) || c.Configured() {
		t.Errorf("no key: %v", err)
	}
	if text := fmt.Sprintf("%v %+v", New(secure.NewSecret(canary), on), *New(secure.NewSecret(canary), on).http); strings.Contains(text, canary) {
		t.Error("printing the client shows the key")
	}
}

// Only the free models, and none with a price: they cannot be chosen for a task by themselves.
func TestCatalogue(t *testing.T) {
	body := `{"data":[{"id":"gpt-6-luna","pricing":{"input_per_1k":0.1}},{"id":"gpt-6-luna"},{"id":"claude-opus-5-6"}]}`
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	catalogue, err := c.Catalogue(t.Context())
	if err != nil || len(catalogue.Models) != 1 || catalogue.Models[0].Key != model || catalogue.Models[0].Price != (provider.Price{}) {
		t.Errorf("%+v, %v", catalogue, err)
	}
	body = `{"data":[]}`
	if _, err := c.Catalogue(t.Context()); err == nil {
		t.Error("an empty list was accepted")
	}
}
