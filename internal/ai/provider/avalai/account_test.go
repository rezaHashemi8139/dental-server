package avalai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"dental-server/internal/ai/provider"
)

// accountClient answers with status and body. Each look at its clock takes a minute, so that no
// request waits.
func accountClient(t *testing.T, status int, body string, seen func(*http.Request)) *Client {
	client, now := costClient(t, func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen(r)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	client.account.now = func() time.Time { *now = now.Add(time.Minute); return *now }
	return client
}

func TestBalance(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want provider.Balance
	}{
		"numbers":       {`{"limit":5,"remaining_irt":1520000.55,"remaining_unit":13.2,"exchange_rate":115250,"credit_sources":{"grants":[]}}`, provider.Balance{IRT: "1520000.55", USD: "13.2", TomanPerUSD: "115250"}},
		"text":          {`{"remaining_irt":"-3","remaining_unit":null}`, provider.Balance{IRT: "-3"}},
		"rate as text":  {`{"remaining_irt":1,"exchange_rate":"115250.5"}`, provider.Balance{IRT: "1", TomanPerUSD: "115250.5"}},
		"zero rate":     {`{"remaining_irt":1,"exchange_rate":0}`, provider.Balance{IRT: "1", TomanPerUSD: "0"}},
		"unusable rate": {`{"remaining_irt":1,"exchange_rate":{"irt":5}}`, provider.Balance{IRT: "1"}},
		"null rate":     {`{"remaining_irt":1,"exchange_rate":null}`, provider.Balance{IRT: "1"}},
	} {
		balance, err := accountClient(t, 200, test.body, nil).Balance(t.Context())
		if err != nil || balance != test.want {
			t.Errorf("%s: %+v, %v", name, balance, err)
		}
	}
	for name, body := range map[string]string{
		"not JSON": `<html>`, "no balance": `{"remaining_unit":1}`, "null": `{"remaining_irt":null}`, "too large": `{"remaining_irt":1e99}`,
		"wrong dollars": `{"remaining_irt":1,"remaining_unit":"NaN"}`, "text": `{"remaining_irt":"much"}`,
	} {
		if _, err := accountClient(t, 200, body, nil).Balance(t.Context()); err == nil {
			t.Errorf("%s: no error", name)
		} else {
			wantError(t, err, provider.InvalidResponse, 200)
		}
	}
	_, err := accountClient(t, 429, `{}`, nil).Balance(t.Context())
	wantError(t, err, provider.RateLimited, 429)
	_, err = accountClient(t, 401, `{}`, nil).Balance(t.Context())
	wantError(t, err, provider.Auth, 401)
}

func TestTransactions(t *testing.T) {
	const id = "019b4a3c-5800-7000-8000-000000000001"
	inID := time.UnixMilli(0x019b4a3c5800)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	body := `{"total":4,"page":2,"has_more":true,"transactions":[
		{"id":"` + id + `","created_at":"2026-01-02T06:34:05+03:30","safety_identifier":"mine","api_key_suffix":"9999","ip_address":"192.0.2.77"},
		{"id":"` + id + `","created_at":"2026-01-02 06:34:05","safety_identifier":null},
		{"id":"` + id + `","safety_identifier":5},
		{"id":"0198c0de-0000-4000-8000-000000000001","created_at":"2026-01-02T03:04:05Z"}]}`
	page, err := accountClient(t, 200, body, func(r *http.Request) {
		if r.URL.RawQuery != "hours_ago=3&page=2&page_size=1000" {
			t.Errorf("asked for %s", r.URL.RawQuery)
		}
	}).Transactions(t.Context(), 3, 2)
	if err != nil || !page.More || len(page.Transactions) != 4 {
		t.Fatalf("page = %+v, %v", page, err)
	}
	for i, want := range []provider.Transaction{{ID: id, At: created, SafetyIdentifier: "mine"}, {ID: id, At: inID}, {ID: id, At: inID}, {ID: "0198c0de-0000-4000-8000-000000000001", At: created}} {
		if got := page.Transactions[i]; got.ID != want.ID || !got.At.Equal(want.At) || got.SafetyIdentifier != want.SafetyIdentifier {
			t.Errorf("transaction %d = %+v", i, got)
		}
	}
	if text := fmt.Sprintf("%+v", page); strings.Contains(text, "9999") || strings.Contains(text, "192.0.2.77") {
		t.Error("a part of the key or an address was kept")
	}

	full := `{"transactions":[` + strings.Join(slices.Repeat([]string{`{"id":"` + id + `"}`}, transactionPageSize), ",") + `]}`
	for name, test := range map[string]struct {
		body string
		more bool
	}{"empty": {`{"transactions":[]}`, false}, "empty, but more": {`{"transactions":[],"has_more":true}`, false}, "full page, nothing said": {full, true}, "full page, the last": {strings.Replace(full, `{"t`, `{"has_more":false,"t`, 1), false}} {
		if page, err := accountClient(t, 200, test.body, nil).Transactions(t.Context(), 1, 1); err != nil || page.More != test.more {
			t.Errorf("%s: more %t, %v", name, page.More, err)
		}
	}
	// One that cannot be read is not left out silently.
	for name, body := range map[string]string{
		"not JSON": `x`, "no list": `{}`, "no id": `{"transactions":[{"created_at":"2026-01-02T03:04:05Z"}]}`,
		"no time": `{"transactions":[{"id":"0198c0de-0000-4000-8000-000000000001","created_at":1}]}`,
	} {
		if _, err := accountClient(t, 200, body, nil).Transactions(t.Context(), 1, 1); err == nil {
			t.Errorf("%s: no error", name)
		} else {
			wantError(t, err, provider.InvalidResponse, 200)
		}
	}
}

func TestTransactionCosts(t *testing.T) {
	id := fmt.Sprintf(costID, 1)
	body := `{"transactions":[` + transaction(1, `{"unit":1,"paid_irt":2,"paid_grant_irt":3,"source":"grant","currency":"UNIT"}`) + `]}`
	costs, err := accountClient(t, 200, body, nil).TransactionCosts(t.Context(), []string{id})
	if err != nil || len(costs) != 1 || costs[0].RequestID != id || costs[0].PaidGrantIRT != "3" {
		t.Errorf("costs = %+v, %v", costs, err)
	}
}

// The spend check waits for its turn, at most a minute, and goes before the cost lookups.
func TestAccountLimitWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := &accountLimit{now: time.Now}
		start := time.Now()
		wait := func(what string, want time.Duration) {
			t.Helper()
			before := time.Now()
			if err := limit.wait(t.Context()); err != nil || time.Since(before) != want {
				t.Errorf("%s: waited %v, %v", what, time.Since(before), err)
			}
		}
		wait("the first", 0)
		wait("the second", accountInterval)
		if limit.take() {
			t.Error("a lookup did not wait")
		}
		limit.next = time.Now().Add(maxAccountPause)
		wait("a long pause", maxAccountWait)

		done := make(chan error)
		go func() { done <- limit.wait(t.Context()) }()
		synctest.Wait()
		limit.mu.Lock()
		limit.next = start
		limit.mu.Unlock()
		if limit.take() {
			t.Error("a lookup went before the check that waits")
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
		time.Sleep(accountInterval)
		if !limit.take() {
			t.Error("a lookup is still refused after the check")
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		wantError(t, limit.wait(ctx), provider.Cancelled, 0)
	})
}
