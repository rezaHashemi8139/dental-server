package service

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// Attempts limits password guessing. Wrong passwords (and wrong installation
// secrets) are counted per account and per client address; after too many within
// a window, further checks fail with RESOURCE_EXHAUSTED "too_many_attempts" until
// the window ends, before the password is even looked at. A correct password clears
// the account's count, not the address's.
//
// The counts are kept in memory: a restart clears them, and each server process
// counts on its own.
type Attempts struct {
	// Wrong passwords for one account within Window before it is blocked.
	PerAccount int
	// Wrong passwords or secrets from one address within Window before it is blocked.
	// Higher than PerAccount: a clinic's computers often share one address.
	PerAddress int
	Window     time.Duration

	mu      sync.Mutex
	entries map[string]*attemptCount
}

type attemptCount struct {
	failures int
	// The window starts at the first failure and ends here.
	until time.Time
}

// maxAttemptEntries bounds the memory the counts take. Above it, ended windows are
// dropped; if that is not enough, every count is (guessing then starts over).
const maxAttemptEntries = 100_000

func NewAttempts() *Attempts {
	return &Attempts{PerAccount: 10, PerAddress: 50, Window: 15 * time.Minute, entries: map[string]*attemptCount{}}
}

// Account names for the counts: users and administrators are different accounts.
func userAccount(username string) string  { return "user:" + strings.ToLower(username) }
func adminAccount(username string) string { return "admin:" + strings.ToLower(username) }

// claimAccount counts wrong claim codes (AuthService.SignUp) per identification code.
func claimAccount(identity string) string { return "claim:" + identity }

// check fails with "too_many_attempts" when the account (empty for none) or the
// caller's address has had too many failures in its window. A nil Attempts never blocks.
func (a *Attempts) check(ctx context.Context, account string, now time.Time) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if account != "" && a.blocked(account, a.PerAccount, now) {
		slog.Warn("password attempts blocked", "account", account)
		return fail(connect.CodeResourceExhausted, reasonTooManyAttempts)
	}
	if address := clientAddressFrom(ctx); address != "" && a.blocked("address:"+address, a.PerAddress, now) {
		slog.Warn("password attempts blocked", "address", address)
		return fail(connect.CodeResourceExhausted, reasonTooManyAttempts)
	}
	return nil
}

func (a *Attempts) blocked(key string, limit int, now time.Time) bool {
	c := a.entries[key]
	return c != nil && now.Before(c.until) && c.failures >= limit
}

// failed counts a wrong password (or installation secret) for the account, if any,
// and for the caller's address.
func (a *Attempts) failed(ctx context.Context, account string, now time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) >= maxAttemptEntries {
		for key, c := range a.entries {
			if !now.Before(c.until) {
				delete(a.entries, key)
			}
		}
		if len(a.entries) >= maxAttemptEntries {
			clear(a.entries)
		}
	}
	if account != "" {
		a.count(account, now)
	}
	if address := clientAddressFrom(ctx); address != "" {
		a.count("address:"+address, now)
	}
}

func (a *Attempts) count(key string, now time.Time) {
	c := a.entries[key]
	if c == nil || !now.Before(c.until) {
		c = &attemptCount{until: now.Add(a.Window)}
		a.entries[key] = c
	}
	c.failures++
}

// succeeded clears the account's count after a correct password.
func (a *Attempts) succeeded(account string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.entries, account)
}

type clientAddressKey struct{}

func clientAddressFrom(ctx context.Context) string {
	address, _ := ctx.Value(clientAddressKey{}).(string)
	return address
}

// ClientAddressInterceptor records the caller's address for Attempts: the value of
// header when one is given and sent (set by a reverse proxy; with a list such as
// X-Forwarded-For, the last entry, which the proxy itself added), otherwise the
// address of the connection.
func ClientAddressInterceptor(header string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			address := ""
			if header != "" {
				values := strings.Split(req.Header().Get(header), ",")
				address = strings.TrimSpace(values[len(values)-1])
			}
			if address == "" {
				address = req.Peer().Addr
				if host, _, err := net.SplitHostPort(address); err == nil {
					address = host
				}
			}
			return next(context.WithValue(ctx, clientAddressKey{}, address), req)
		}
	}
}
