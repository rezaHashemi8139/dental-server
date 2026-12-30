// Package freemodel talks to FreeModel, a gateway whose free plan answers chats for nothing.
// The account has a number of free tokens for 30 days; the company refuses requests after that.
package freemodel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/openai"
	"dental-server/internal/secure"
)

// baseURL is the only address the key is ever sent to.
const baseURL = "https://freemodel.in"

// freeModels are the models of the free plan on 2026-12-30. The others need a paid one.
var freeModels = []string{"gpt-6.2-astra", "gpt-6-luna", "grok-4.7", "claude-haiku-5.5", "glm-5.3-flash", "deepseek-v4.1-flash-1017"}

const (
	requestTimeout = 60 * time.Second
	maxAnswer      = 2 << 20
)

// How long nothing is asked after a failure.
const (
	// The tokens are used up, or the key or the model is refused: that takes someone to change it.
	longPause = time.Hour
	// Too many requests in a minute, or at once.
	shortPause = time.Minute
	// It does not answer, or not usefully.
	troublePause = 2 * time.Minute
)

// Client is the only code that sends the key.
type Client struct {
	baseURL string
	key     secure.Secret
	allowed func(context.Context) bool
	http    *http.Client
	now     func() time.Time

	mu     sync.Mutex
	paused time.Time // nothing is asked before
}

var _ provider.Substitute = (*Client)(nil)

// New returns a client. allowed is the kill switch, asked before every request.
func New(key secure.Secret, allowed func(context.Context) bool) *Client {
	return newClient(baseURL, key, allowed, openai.Dialer())
}

func newClient(baseURL string, key secure.Secret, allowed func(context.Context) bool, dial openai.Dial) *Client {
	return &Client{baseURL: baseURL, key: key, allowed: allowed, http: openai.HTTPClient(dial), now: time.Now}
}

func (c *Client) Key() string      { return "freemodel" }
func (c *Client) Name() string     { return "FreeModel" }
func (c *Client) Configured() bool { return c.key.IsSet() }

// Offers is false for a model outside the free plan, and during a pause.
func (c *Client) Offers(model string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(freeModels, model) && !c.now().Before(c.paused)
}

// Chat sends POST /v1/chat/completions. The reply has no RequestID: there is no cost to look up.
func (c *Client) Chat(ctx context.Context, req provider.ChatRequest) (provider.ChatReply, error) {
	body, err := json.Marshal(openai.ChatBody(req))
	if err != nil {
		return provider.ChatReply{}, &provider.Error{Category: provider.BadRequest}
	}
	answer, err := c.do(ctx, "POST", "/v1/chat/completions", body)
	var reply provider.ChatReply
	if err == nil {
		var ok bool
		if reply, ok = openai.ParseChat(answer); !ok {
			err = &provider.Error{Category: provider.InvalidResponse, Status: http.StatusOK}
		}
	}
	if pause := pauseAfter(err); pause > 0 {
		c.mu.Lock()
		c.paused = c.now().Add(pause)
		c.mu.Unlock()
	}
	return reply, err
}

// pauseAfter is how long to ask nothing after a chat ended with err.
func pauseAfter(err error) time.Duration {
	failed, ok := errors.AsType[*provider.Error](err)
	if !ok || failed.Category == provider.Cancelled {
		return 0
	}
	switch failed.Status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return longPause
	case http.StatusTooManyRequests:
		return shortPause
	}
	if failed.Category == provider.BadRequest {
		return 0 // this request only, such as one that is too long
	}
	return troublePause
}

// Catalogue fetches GET /v1/models, which is free, and returns the models of the free plan. They
// have no price, so none can be chosen for a task: a chat comes here through the model of the
// other company with the same name, at that company's price.
func (c *Client) Catalogue(ctx context.Context) (provider.Catalogue, error) {
	answer, err := c.do(ctx, "GET", "/v1/models", nil)
	if err != nil {
		return provider.Catalogue{}, err
	}
	var list struct {
		Data []struct{ ID string }
	}
	var catalogue provider.Catalogue
	if json.Unmarshal(answer, &list) == nil {
		for _, m := range list.Data {
			listed := func(known provider.Model) bool { return known.Key == m.ID }
			if slices.Contains(freeModels, m.ID) && !slices.ContainsFunc(catalogue.Models, listed) {
				catalogue.Models = append(catalogue.Models, provider.Model{Key: m.ID, Mode: "chat"})
			}
		}
	}
	if len(catalogue.Models) == 0 {
		return provider.Catalogue{}, &provider.Error{Category: provider.InvalidResponse, Status: http.StatusOK}
	}
	return catalogue, nil
}

// do sends one request. Its errors are provider.ErrNotConfigured, provider.ErrDisabled or a
// *provider.Error; none contains the request or the answer.
func (c *Client) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if !c.key.IsSet() {
		return nil, provider.ErrNotConfigured
	}
	if !c.allowed(ctx) {
		return nil, provider.ErrDisabled
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, &provider.Error{Category: provider.BadRequest}
	}
	req.Header.Set("Authorization", "Bearer "+c.key.Reveal())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, openai.TransportError(err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		category := openai.CategoryOf(res.StatusCode)
		if res.StatusCode == http.StatusPaymentRequired {
			category = provider.RateLimited // the free tokens are used up
		}
		return nil, &provider.Error{Category: category, Status: res.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, openai.TransportError(err)
	}
	if len(data) > maxAnswer {
		return nil, &provider.Error{Category: provider.InvalidResponse, Status: res.StatusCode}
	}
	return data, nil
}
