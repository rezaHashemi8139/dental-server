package avalai

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dental-server/internal/ai/provider"
)

var _ provider.AccountReporter = (*Client)(nil)

// Entries of one page: the most AvalAI gives.
const transactionPageSize = 1000

// Balance sends GET /user/v1/credit. An exchange rate that is not a number is left out: the
// balance counts without it.
func (c *Client) Balance(ctx context.Context) (provider.Balance, error) {
	res, err := c.ask(ctx, "GET", "/user/v1/credit", nil, "", nil)
	if err != nil {
		return provider.Balance{}, err
	}
	var in struct {
		IRT  *json.Number `json:"remaining_irt"`
		Unit *json.Number `json:"remaining_unit"`
		Rate any          `json:"exchange_rate"`
	}
	invalid := &provider.Error{Category: provider.InvalidResponse, Status: 200}
	decoder := json.NewDecoder(bytes.NewReader(res.body))
	decoder.UseNumber()
	if decoder.Decode(&in) != nil || in.IRT == nil || !validAmount(in.IRT.String()) {
		return provider.Balance{}, invalid
	}
	balance := provider.Balance{IRT: in.IRT.String()}
	if in.Unit != nil {
		if balance.USD = in.Unit.String(); !validAmount(balance.USD) {
			return provider.Balance{}, invalid
		}
	}
	if rate := fmt.Sprint(in.Rate); validAmount(rate) {
		balance.TomanPerUSD = rate
	}
	return balance, nil
}

// Transactions sends GET /user/v1/transactions. One entry that cannot be read makes the whole
// page invalid: to leave it out would hide a call.
func (c *Client) Transactions(ctx context.Context, hours, page int) (provider.TransactionPage, error) {
	res, err := c.ask(ctx, "GET", "/user/v1/transactions", url.Values{
		"hours_ago": {strconv.Itoa(hours)}, "page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(transactionPageSize)},
	}, "", nil)
	if err != nil {
		return provider.TransactionPage{}, err
	}
	invalid := &provider.Error{Category: provider.InvalidResponse, Status: 200}
	// As in lookupAnswer: the part of the key and the address are not decoded. The identifier is
	// whatever the caller sent, so it may not be able to spoil the page.
	var in struct {
		Transactions *[]struct {
			ID               string `json:"id"`
			CreatedAt        any    `json:"created_at"`
			SafetyIdentifier any    `json:"safety_identifier"`
		} `json:"transactions"`
		HasMore *bool `json:"has_more"`
	}
	if json.Unmarshal(res.body, &in) != nil || in.Transactions == nil {
		return provider.TransactionPage{}, invalid
	}
	list := *in.Transactions
	out := provider.TransactionPage{Transactions: make([]provider.Transaction, 0, len(list))}
	for _, t := range list {
		at, ok := transactionTime(t.ID, t.CreatedAt)
		if !ok {
			return provider.TransactionPage{}, invalid
		}
		identifier, _ := t.SafetyIdentifier.(string)
		out.Transactions = append(out.Transactions, provider.Transaction{ID: t.ID, At: at, SafetyIdentifier: identifier})
	}
	out.More = len(list) == transactionPageSize
	if in.HasMore != nil {
		out.More = *in.HasMore && len(list) > 0
	}
	return out, nil
}

// transactionTime is when a transaction was made. AvalAI does not say which time zone a
// created_at without one is in. Its ids are UUIDs of version 7, which carry the time in UTC.
func transactionTime(id string, createdAt any) (time.Time, bool) {
	if !transactionIDPattern.MatchString(id) {
		return time.Time{}, false
	}
	if text, ok := createdAt.(string); ok {
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			return at, true
		}
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || raw[6]>>4 != 7 {
		return time.Time{}, false
	}
	var ms int64
	for _, b := range raw[:6] {
		ms = ms<<8 | int64(b)
	}
	return time.UnixMilli(ms), true
}

func (c *Client) TransactionCosts(ctx context.Context, ids []string) ([]provider.ExactCost, error) {
	return c.exactCosts(ctx, ids, c.ask)
}

// ask is do for a /user/v1/ endpoint, once the account's limit has room for it.
func (c *Client) ask(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*answer, error) {
	if err := c.account.wait(ctx); err != nil {
		return nil, err
	}
	res, err := c.do(ctx, method, path, query, contentType, body)
	c.account.note(res, err)
	return res, err
}
