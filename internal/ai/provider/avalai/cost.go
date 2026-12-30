package avalai

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/openai"
)

var _ provider.CostReporter = (*Client)(nil)

// lookupAnswer is what is read of the answer. A transaction also holds a part of the API key
// and an IP address: they are not decoded, so they can be neither stored nor logged.
type lookupAnswer struct {
	Transactions []struct {
		ID   string `json:"id"`
		Cost *struct {
			Unit         *json.Number `json:"unit"`
			PaidUnit     *json.Number `json:"paid_unit"`
			PaidIRT      *json.Number `json:"paid_irt"`
			PaidGrantIRT *json.Number `json:"paid_grant_irt"`
			Source       string       `json:"source"`
			Currency     string       `json:"currency"`
		} `json:"cost"`
	} `json:"transactions"`
}

var (
	// AvalAI's ids are UUIDs. One of another form would make it refuse the whole lookup.
	transactionIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	// An amount can be negative; the server holds such a cost back. The short exponent keeps
	// the exact arithmetic small.
	amountPattern = regexp.MustCompile(`^-?[0-9]{1,16}(\.[0-9]{1,40})?([eE][+-]?[0-9]{1,2})?$`)
	amountLimit   = new(big.Rat).SetInt64(1_000_000_000_000_000)
)

// ExactCosts sends POST /user/v1/transactions/lookup. When AvalAI's limit for this account is
// used up, it sends nothing and returns RateLimited.
func (c *Client) ExactCosts(ctx context.Context, requestIDs []string) ([]provider.ExactCost, error) {
	return c.exactCosts(ctx, requestIDs, func(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*answer, error) {
		if !c.account.take() {
			return nil, &provider.Error{Category: provider.RateLimited}
		}
		res, err := c.do(ctx, method, path, query, contentType, body)
		c.account.note(res, err)
		return res, err
	})
}

// sender is do, or do within the account's limit.
type sender func(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*answer, error)

func (c *Client) exactCosts(ctx context.Context, requestIDs []string, send sender) ([]provider.ExactCost, error) {
	asked := map[string]string{}
	var ids []string
	for _, id := range requestIDs {
		if transactionIDPattern.MatchString(id) {
			asked[strings.ToLower(id)] = id
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > provider.MaxCostLookup {
		return nil, &provider.Error{Category: provider.BadRequest}
	}
	body, err := json.Marshal(map[string][]string{"transaction_ids": ids})
	if err != nil {
		return nil, &provider.Error{Category: provider.BadRequest}
	}
	res, err := send(ctx, "POST", "/user/v1/transactions/lookup", nil, "application/json", body)
	if err != nil {
		return nil, err
	}
	var in lookupAnswer
	if err := json.Unmarshal(res.body, &in); err != nil {
		return nil, &provider.Error{Category: provider.InvalidResponse, Status: 200}
	}
	var costs []provider.ExactCost
	for _, t := range in.Transactions {
		id, wanted := asked[strings.ToLower(t.ID)]
		if !wanted || t.Cost == nil {
			continue
		}
		cost := provider.ExactCost{RequestID: id, Currency: t.Cost.Currency, Source: t.Cost.Source}
		usable := cost.Currency == "UNIT" || cost.Currency == "USD"
		for _, a := range []struct {
			in       *json.Number
			out      *string
			optional bool
		}{{t.Cost.Unit, &cost.Unit, false}, {t.Cost.PaidUnit, &cost.PaidUnit, true}, {t.Cost.PaidIRT, &cost.PaidIRT, false}, {t.Cost.PaidGrantIRT, &cost.PaidGrantIRT, false}} {
			if a.in == nil {
				usable = usable && a.optional
				continue
			}
			*a.out = a.in.String()
			usable = usable && validAmount(*a.out)
		}
		if !usable {
			continue
		}
		delete(asked, strings.ToLower(t.ID)) // an id that comes twice counts once
		costs = append(costs, cost)
	}
	return costs, nil
}

func validAmount(text string) bool {
	if !amountPattern.MatchString(text) {
		return false
	}
	value, ok := new(big.Rat).SetString(text)
	return ok && value.Abs(value).Cmp(amountLimit) < 0
}

// accountLimit keeps all /user/v1/ requests together within AvalAI's limit for an account: 3 a
// minute on the lowest tier, and less when AvalAI's headers say so.
type accountLimit struct {
	now func() time.Time

	mu      sync.Mutex
	next    time.Time
	waiting int
}

const (
	accountInterval = 21 * time.Second
	// How long nothing is asked after a refusal, or when the time of the reset is not known.
	accountPause    = time.Minute
	maxAccountPause = time.Hour
	// The longest that wait waits.
	maxAccountWait = time.Minute
)

// take reports whether a request may be sent now, and counts it. Whoever waits goes first.
func (l *accountLimit) take() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.waiting > 0 || now.Before(l.next) {
		return false
	}
	l.next = now.Add(accountInterval)
	return true
}

// wait returns when a request may be sent, and counts it. After a minute it may be sent in any
// case: this limit must never be the reason why the spend check learns nothing, because who
// has the key can use the limit up. Then AvalAI itself says no.
func (l *accountLimit) wait(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting++
	defer func() { l.waiting-- }()
	latest := l.now().Add(maxAccountWait)
	for {
		now, until := l.now(), l.next
		if latest.Before(until) {
			until = latest
		}
		if !now.Before(until) {
			l.next = now.Add(accountInterval)
			return nil
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(until.Sub(now)):
		}
		l.mu.Lock()
		if ctx.Err() != nil {
			return openai.TransportError(ctx.Err())
		}
	}
}

// note reads what the answer says about the limit.
func (l *accountLimit) note(res *answer, err error) {
	var pause time.Duration
	if failed, ok := errors.AsType[*provider.Error](err); ok && failed.Category == provider.RateLimited {
		pause = accountPause
	} else if res != nil && res.header.Get("X-Ratelimit-Remaining-Requests") == "0" {
		pause = resetIn(res.header)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if next := l.now().Add(pause); next.After(l.next) {
		l.next = next
	}
}

// resetIn reads x-ratelimit-reset-requests: a duration such as "20s", or seconds.
func resetIn(header http.Header) time.Duration {
	text := header.Get("X-Ratelimit-Reset-Requests")
	pause, err := time.ParseDuration(text)
	if err != nil {
		seconds, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			return accountPause
		}
		pause = time.Duration(seconds) * time.Second
	}
	return min(max(pause, 0), maxAccountPause)
}
