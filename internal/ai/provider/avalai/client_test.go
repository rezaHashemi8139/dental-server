package avalai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

const canary = "aa-canary_0123456789"

func on(context.Context) bool { return true }

// loopbackOnly keeps the tests on this computer, whatever address they are given.
func loopbackOnly(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return nil, fmt.Errorf("a test may not connect to %s", address)
	}
	return new(net.Dialer).DialContext(ctx, network, address)
}

// newTestClient is the client with everything but the address and the dialer as in New.
func newTestClient(baseURL string, allowed func(context.Context) bool) *Client {
	return newClient(baseURL, secure.NewSecret(canary), allowed, loopbackOnly)
}

// serve runs a test server that counts its requests.
func serve(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

// wantError checks the category, and that the error shows neither the key nor the address.
func wantError(t *testing.T, err error, category provider.Category, status int, secrets ...string) {
	t.Helper()
	failed, ok := errors.AsType[*provider.Error](err)
	if !ok || failed.Category != category || failed.Status != status {
		t.Errorf("error = %v, want %s with status %d", err, category, status)
		return
	}
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v %#v", err, err)} {
		for _, secret := range append(secrets, canary, "Bearer", "127.0.0.1") {
			if strings.Contains(text, secret) {
				t.Errorf("the error shows %q: %s", secret, text)
			}
		}
	}
}

func TestOnlyListedCallsAreSent(t *testing.T) {
	server, calls := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+canary || strings.Contains(r.URL.String(), canary) {
			t.Errorf("request %s, Authorization %q", r.URL, r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{}`)
	})
	client := newTestClient(server.URL, on)

	for _, call := range []struct {
		method, path string
		query        url.Values
	}{
		{"GET", "/v1/chat/completions", nil},
		{"POST", "/v1/models", nil},
		{"get", "/v1/models", nil},
		{"GET", "/v1/models/gpt", nil},
		{"GET", "/v1/models/", nil},
		{"GET", "/v1/models?x=1", nil},
		{"GET", "/v1/../v1/models", nil},
		{"GET", "/v1/%6dodels", nil},
		{"GET", "@example.com/v1/models", nil},
		{"GET", "", nil},
		{"GET", "/user/v1/keys", nil},
		{"POST", "/user/v1/keys", nil},
		{"DELETE", "/user/v1/keys/1", nil},
		{"GET", "/user/v1/projects", nil},
		{"GET", "/user/v1/wallets", nil},
		{"GET", "/user/v1/profile", nil},
		{"POST", "/user/v1/credit", nil},
		{"POST", "/v1/embeddings", nil},
		{"POST", "/v1/images/generations", nil},
		{"GET", "/v1/models", url.Values{"page": {"1"}}},
		{"GET", "/user/v1/credit", url.Values{"page": {"1"}}},
		{"GET", "/user/v1/transactions", url.Values{"page": {"1"}, "api_key": {"x"}}},
	} {
		if _, err := client.do(t.Context(), call.method, call.path, call.query, "", nil); !errors.Is(err, errNotAllowed) {
			t.Errorf("%s %s %v: error = %v, want it refused", call.method, call.path, call.query, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d refused requests reached the server", n)
	}

	for _, e := range endpoints {
		if e.timeout <= 0 || e.timeout > 60*time.Second || e.maxAnswer <= 0 || e.maxAnswer > 8<<20 {
			t.Errorf("%s %s: timeout %v, largest answer %d", e.method, e.path, e.timeout, e.maxAnswer)
		}
		query := url.Values{}
		for _, name := range e.query {
			query.Set(name, "1")
		}
		if _, err := client.do(t.Context(), e.method, e.path, query, "application/json", nil); err != nil {
			t.Errorf("%s %s: %v", e.method, e.path, err)
		}
	}
	if n := calls.Load(); int(n) != len(endpoints) {
		t.Errorf("%d requests, want %d", n, len(endpoints))
	}
}

func TestNothingIsSentWhenOffOrWithoutKey(t *testing.T) {
	server, calls := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })

	off := newTestClient(server.URL, func(context.Context) bool { return false })
	if _, err := off.Catalogue(t.Context()); !errors.Is(err, provider.ErrDisabled) {
		t.Errorf("kill switch off: %v", err)
	}
	none := newClient(server.URL, secure.Secret{}, on, loopbackOnly)
	if _, err := none.Catalogue(t.Context()); !errors.Is(err, provider.ErrNotConfigured) || none.Configured() {
		t.Errorf("no key: %v", err)
	}
	// The switch is asked before every request, not once.
	var allowed atomic.Bool
	allowed.Store(true)
	client := newTestClient(server.URL, func(context.Context) bool { return allowed.Load() })
	if _, err := client.do(t.Context(), "GET", "/user/v1/credit", nil, "", nil); err != nil {
		t.Error(err)
	}
	allowed.Store(false)
	if _, err := client.do(t.Context(), "GET", "/user/v1/credit", nil, "", nil); !errors.Is(err, provider.ErrDisabled) {
		t.Errorf("switched off: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestNewRefusesOtherAddresses(t *testing.T) {
	for _, address := range []string{"", "http://api.avalai.ir", "https://api.avalai.ir/", "https://127.0.0.1", "http://127.0.0.1:1"} {
		if _, err := New(address, secure.NewSecret(canary), on); err == nil {
			t.Errorf("%q was accepted", address)
		}
	}
	client, err := New(BaseURL, secure.NewSecret(canary), on)
	if err != nil {
		t.Fatal(err)
	}
	transport := client.http.Transport.(*http.Transport)
	if transport.Proxy != nil || transport.TLSClientConfig.MinVersion < 0x0303 || transport.TLSClientConfig.InsecureSkipVerify ||
		transport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("transport = %+v", transport)
	}
	if text := fmt.Sprintf("%v %+v %#v", client, client, *client); strings.Contains(text, canary) {
		t.Error("printing the client shows the key")
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	target, reached := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	for _, status := range []int{301, 302, 303, 307, 308} {
		server, _ := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, status) })
		_, err := newTestClient(server.URL, on).do(t.Context(), "POST", "/v1/chat/completions", nil, "application/json", []byte(`{}`))
		wantError(t, err, provider.InvalidResponse, status)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d redirects were followed", n)
	}
}

func TestErrorsShowOnlyTheCategory(t *testing.T) {
	const private = "private text of the answer"
	for status, category := range map[int]provider.Category{
		400: provider.BadRequest, 401: provider.Auth, 402: provider.BadRequest, 403: provider.Auth, 404: provider.BadRequest,
		408: provider.Timeout, 422: provider.BadRequest, 429: provider.RateLimited, 500: provider.Unavailable,
		502: provider.Unavailable, 504: provider.Timeout,
	} {
		server, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, private+" "+r.Header.Get("Authorization"), status)
		})
		_, err := newTestClient(server.URL, on).Catalogue(t.Context())
		wantError(t, err, category, status, private)
	}

	// No server there.
	server, _ := serve(t, func(http.ResponseWriter, *http.Request) {})
	server.Close()
	_, err := newTestClient(server.URL, on).Catalogue(t.Context())
	wantError(t, err, provider.Unavailable, 0)

	// The caller gives up, or its time is over.
	slow, _ := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err = newTestClient(slow.URL, on).Catalogue(ctx)
	wantError(t, err, provider.Cancelled, 0)
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = newTestClient(slow.URL, on).Catalogue(ctx)
	wantError(t, err, provider.Timeout, 0)
}

// Each call has its own deadline, also when the caller has none.
func TestCallTimeout(t *testing.T) {
	before := endpoints
	defer func() { endpoints = before }()
	endpoints = []endpoint{{method: "GET", path: "/v1/models", timeout: 50 * time.Millisecond, maxAnswer: 100}}
	server, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	_, err := newTestClient(server.URL, on).Catalogue(context.Background())
	wantError(t, err, provider.Timeout, 0)
}

func TestLargeAnswerIsRefused(t *testing.T) {
	before := endpoints
	defer func() { endpoints = before }()
	endpoints = []endpoint{{method: "GET", path: "/v1/models", timeout: 5 * time.Second, maxAnswer: 100}}
	for size, ok := range map[int]bool{100: true, 101: false, 1 << 20: false} {
		server, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat(" ", size)) })
		_, err := newTestClient(server.URL, on).do(t.Context(), "GET", "/v1/models", nil, "", nil)
		if ok && err != nil {
			t.Errorf("%d bytes: %v", size, err)
		} else if !ok {
			wantError(t, err, provider.InvalidResponse, 200)
		}
	}
}

// A certificate that this computer does not trust ends the call before the key is sent.
func TestUntrustedCertificateIsRefused(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	server.Config.ErrorLog = nil
	server.StartTLS()
	defer server.Close()
	_, err := newTestClient(server.URL, on).Catalogue(t.Context())
	wantError(t, err, provider.Unavailable, 0)
	if failed, _ := errors.AsType[*provider.Error](err); failed == nil || failed.Stage != "tls" || calls.Load() != 0 {
		t.Errorf("error = %v, %d requests", err, calls.Load())
	}
}

// Certificate checks are switched off nowhere in the server, tests aside.
func TestNoInsecureTLSInTheSource(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatal(err)
	}
	files := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		files++
		source, err := os.ReadFile(path)
		if strings.Contains(string(source), "InsecureSkipVerify") {
			t.Errorf("%s contains InsecureSkipVerify", path)
		}
		return err
	})
	if err != nil || files < 10 {
		t.Errorf("%d files read, %v", files, err)
	}
}

func TestCatalogueOfNothingIsAnError(t *testing.T) {
	for _, body := range []string{``, `not json`, `[]`, `{}`, `{"data":[]}`, `{"data":[{"id":"bad id!"}]}`, `{"data":{}}`} {
		server, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		_, err := newTestClient(server.URL, on).Catalogue(t.Context())
		if failed, ok := errors.AsType[*provider.Error](err); !ok || failed.Category != provider.InvalidResponse {
			t.Errorf("%q: %v", body, err)
		}
	}
}
