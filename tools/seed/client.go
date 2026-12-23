package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"connectrpc.com/connect"

	"dental-server/gen/dental/v1/dentalv1connect"
)

const (
	// appVersionHeader is the header the desktop app sends its version in
	// (service.AppVersionHeader); the server refuses calls from versions it requires updated.
	appVersionHeader = "Dental-App-Version"
	callTimeout      = time.Minute
	dialTimeout      = 10 * time.Second
)

// localServerURL checks that the server is on this computer and reached over
// plain HTTP/2 (h2c, PLAIN_HTTP=true): the seed may only fill a local development
// server (D-013), never a real one.
func localServerURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("-server: %w", err)
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("-server must be an http:// address of a local development server, not %q", raw)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("-server must be only scheme, host and port, e.g. http://localhost:8080")
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("-server must be on this computer (localhost, 127.0.0.1 or ::1), not %q", host)
	}
	return u.Scheme + "://" + u.Host, nil
}

// callHeaders adds what the desktop app sends on every call: its version, and the
// session token once logged in.
type callHeaders struct {
	appVersion string
	mu         sync.Mutex
	token      string
}

func (h *callHeaders) setToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
}

func (h *callHeaders) interceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(appVersionHeader, h.appVersion)
			h.mu.Lock()
			token := h.token
			h.mu.Unlock()
			if token != "" {
				req.Header().Set("Authorization", "Bearer "+token)
			}
			return next(ctx, req)
		}
	}
}

// client holds the server's services, reached over gRPC on HTTP/2 cleartext as
// the development server serves it.
type client struct {
	headers      *callHeaders
	installation dentalv1connect.InstallationServiceClient
	auth         dentalv1connect.AuthServiceClient
	member       dentalv1connect.MemberServiceClient
	sync         dentalv1connect.SyncServiceClient
}

// newHTTPClient speaks HTTP/2 cleartext only, never through a proxy, connects only
// to loopback addresses whatever a name resolves to, and never follows a redirect
// (which could re-send a request to another host). SEC-F-015.
func newHTTPClient() *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{
		Transport: &http.Transport{Protocols: protocols, DialContext: dialLoopbackOnly},
		Timeout:   callTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// dialLoopbackOnly resolves the address and connects only if every address it
// resolves to is a loopback one; it then dials that IP, not the name again.
func dialLoopbackOnly(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if err := requireLoopback(host, ips); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

func requireLoopback(host string, ips []net.IPAddr) error {
	if len(ips) == 0 {
		return fmt.Errorf("%s resolves to no address", host)
	}
	for _, ip := range ips {
		if !ip.IP.IsLoopback() {
			return fmt.Errorf("refusing to connect: %s resolves to %s, which is not a loopback address", host, ip.IP)
		}
	}
	return nil
}

func newClient(baseURL, appVersion string) *client {
	httpClient := newHTTPClient()
	headers := &callHeaders{appVersion: appVersion}
	options := []connect.ClientOption{connect.WithGRPC(), connect.WithInterceptors(headers.interceptor())}
	return &client{
		headers:      headers,
		installation: dentalv1connect.NewInstallationServiceClient(httpClient, baseURL, options...),
		auth:         dentalv1connect.NewAuthServiceClient(httpClient, baseURL, options...),
		member:       dentalv1connect.NewMemberServiceClient(httpClient, baseURL, options...),
		sync:         dentalv1connect.NewSyncServiceClient(httpClient, baseURL, options...),
	}
}

// isReason reports whether err is a server error with this code and reason (the
// server puts a stable reason in the message, see fail in internal/service).
func isReason(err error, code connect.Code, reason string) bool {
	connectErr, ok := errors.AsType[*connect.Error](err)
	return ok && connectErr.Code() == code && connectErr.Message() == reason
}
