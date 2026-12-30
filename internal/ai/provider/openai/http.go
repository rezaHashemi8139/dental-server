// Package openai is what the adapters of companies with OpenAI's API have in common: the
// format of a chat, and how a request is sent and its failure told.
package openai

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"time"

	"dental-server/internal/ai/provider"
)

// Dial opens a connection.
type Dial func(ctx context.Context, network, address string) (net.Conn, error)

// Dialer is the Dial of every adapter outside tests.
func Dialer() Dial {
	return (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
}

// HTTPClient is a client that sends a key nowhere but to the address of the request.
func HTTPClient(dial Dial) *http.Client {
	return &http.Client{
		// A redirect is an answer like any other, and not a good one: see CategoryOf.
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
	}
}

// TransportError keeps only the kind of err, which can hold the URL and the request.
func TransportError(err error) *provider.Error {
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

// CategoryOf is the category of an answer that is not 2xx.
func CategoryOf(status int) provider.Category {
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
