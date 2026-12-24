// Package avalai talks to AvalAI, the one AI company of this server.
package avalai

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

// BaseURL is the only address the key is ever sent to.
const BaseURL = "https://api.avalai.ir"

// endpoint is a method and path the key may be used for.
type endpoint struct {
	method, path string
	timeout      time.Duration
	// Largest answer that is read, in bytes.
	maxAnswer int64
	// The only names allowed in the query string.
	query []string
}

// endpoints is the whole list. Everything else is refused before anything is sent: no key,
// project, wallet or account management.
var endpoints = []endpoint{
	{method: "POST", path: "/v1/chat/completions", timeout: 60 * time.Second, maxAnswer: 2 << 20},
	{method: "POST", path: transcriptionsPath, timeout: 60 * time.Second, maxAnswer: 2 << 20},
	{method: "POST", path: "/v1/decisions", timeout: 15 * time.Second, maxAnswer: 1 << 20},
	{method: "GET", path: "/v1/models", timeout: 30 * time.Second, maxAnswer: 8 << 20},
	{method: "POST", path: "/user/v1/transactions/lookup", timeout: 20 * time.Second, maxAnswer: 8 << 20},
	{method: "GET", path: "/user/v1/credit", timeout: 20 * time.Second, maxAnswer: 8 << 20},
	{method: "GET", path: "/user/v1/transactions", timeout: 20 * time.Second, maxAnswer: 8 << 20,
		query: []string{"hours_ago", "page", "page_size"}},
}

var errNotAllowed = errors.New("avalai: this method, path or query is not on the list of allowed calls")

// Client is the only code that sends the key.
type Client struct {
	baseURL string
	key     secure.Secret
	allowed func(context.Context) bool
	http    *http.Client
	account *accountLimit
}

var _ provider.Provider = (*Client)(nil)

// New returns a client for BaseURL; any other address is refused. allowed is the kill
// switch, asked before every request.
func New(baseURL string, key secure.Secret, allowed func(context.Context) bool) (*Client, error) {
	if baseURL != BaseURL {
		return nil, errors.New("avalai: the address must be " + BaseURL)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return newClient(baseURL, key, allowed, dialer.DialContext), nil
}

func newClient(baseURL string, key secure.Secret, allowed func(context.Context) bool, dial func(context.Context, string, string) (net.Conn, error)) *Client {
	return &Client{
		baseURL: baseURL, key: key, allowed: allowed, account: &accountLimit{now: time.Now},
		http: &http.Client{
			// A redirect is an answer like any other, and not a good one: see categoryOf.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			// Not http.DefaultTransport: that one takes a proxy from the environment.
			Transport: &http.Transport{
				DialContext:            dial,
				TLSHandshakeTimeout:    10 * time.Second,
				TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
				ForceAttemptHTTP2:      true,
				MaxResponseHeaderBytes: 64 << 10,
				MaxIdleConns:           10,
				IdleConnTimeout:        90 * time.Second,
			},
		},
	}
}

func (c *Client) Key() string      { return "avalai" }
func (c *Client) Name() string     { return "AvalAI" }
func (c *Client) Configured() bool { return c.key.IsSet() }

// answer is a successful (2xx) reply. Beside an error it has only the header, if one arrived.
type answer struct {
	header http.Header
	body   []byte
}

// do sends one request. Its errors are errNotAllowed, provider.ErrNotConfigured,
// provider.ErrDisabled or a *provider.Error; none contains the request or the answer. Why a recording was
// refused goes to the log (logRefusal).
func (c *Client) do(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*answer, error) {
	i := slices.IndexFunc(endpoints, func(e endpoint) bool { return e.method == method && e.path == path })
	if i < 0 {
		return nil, errNotAllowed
	}
	e := endpoints[i]
	for name := range query {
		if !slices.Contains(e.query, name) {
			return nil, errNotAllowed
		}
	}
	if !c.key.IsSet() {
		return nil, provider.ErrNotConfigured
	}
	if !c.allowed(ctx) {
		return nil, provider.ErrDisabled
	}

	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	target := c.baseURL + e.path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, e.method, target, bytes.NewReader(body))
	if err != nil {
		return nil, &provider.Error{Category: provider.BadRequest}
	}
	req.Header.Set("Authorization", "Bearer "+c.key.Reveal())
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	res, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if e.path == transcriptionsPath {
			logRefusal(res)
		}
		return &answer{header: res.Header}, &provider.Error{Category: categoryOf(res.StatusCode), Status: res.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, e.maxAnswer+1))
	if err != nil {
		return &answer{header: res.Header}, transportError(err)
	}
	if int64(len(data)) > e.maxAnswer {
		return &answer{header: res.Header}, &provider.Error{Category: provider.InvalidResponse, Status: res.StatusCode}
	}
	return &answer{header: res.Header, body: data}, nil
}

// transportError keeps only the kind of err, which can hold the URL and the request.
func transportError(err error) *provider.Error {
	switch {
	case errors.Is(err, context.Canceled):
		return &provider.Error{Category: provider.Cancelled}
	case errors.Is(err, context.DeadlineExceeded):
		return &provider.Error{Category: provider.Timeout}
	}
	result := &provider.Error{Category: provider.Unavailable}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		result.Category = provider.Timeout
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		result.Stage = "dns"
	} else if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		result.Stage = "tls"
	} else if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		result.Stage = "connect"
	}
	return result
}

func categoryOf(status int) provider.Category {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return provider.Auth
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return provider.Timeout
	case status == http.StatusTooManyRequests:
		return provider.RateLimited
	case status >= 500:
		return provider.Unavailable
	case status >= 400:
		return provider.BadRequest
	default: // a redirect, which is never followed
		return provider.InvalidResponse
	}
}

// Catalogue fetches GET /v1/models, which is free.
func (c *Client) Catalogue(ctx context.Context) (provider.Catalogue, error) {
	res, err := c.do(ctx, "GET", "/v1/models", nil, "", nil)
	if err != nil {
		return provider.Catalogue{}, err
	}
	catalogue, err := parseCatalogue(res.body)
	if err != nil {
		return provider.Catalogue{}, &provider.Error{Category: provider.InvalidResponse}
	}
	if len(catalogue.Models) == 0 {
		// Never a reason to mark every model as gone.
		return provider.Catalogue{}, fmt.Errorf("no valid model among %d: %w", catalogue.Skipped, &provider.Error{Category: provider.InvalidResponse})
	}
	return catalogue, nil
}
