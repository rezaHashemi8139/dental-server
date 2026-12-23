package avalai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"dental-server/internal/ai/provider"
)

const costID = "0198c0de-0000-7000-8000-%012d"

func transaction(id int, cost string) string {
	return fmt.Sprintf(`{"id":"`+costID+`","api_key_suffix":"9999","ip_address":"192.0.2.77","status_code":200,"cost":%s}`, id, cost)
}

// costClient answers every lookup with body, and its clock stands still until moved.
func costClient(t *testing.T, handler http.HandlerFunc) (client *Client, now *time.Time) {
	server, _ := serve(t, handler)
	client = newTestClient(server.URL, on)
	at := time.Now()
	client.account.now = func() time.Time { return at }
	return client, &at
}

func TestExactCosts(t *testing.T) {
	const good = `{"unit":"0.00000660","paid_unit":6.6e-06,"paid_irt":0,"paid_grant_irt":"1.55","source":"grant","currency":"UNIT"}`
	body := `{"summary":{"found":8},"transactions":[` + strings.Join([]string{
		transaction(1, good),
		strings.Replace(transaction(1, good), "0198c0de", "0198C0DE", 1), // the same id again
		transaction(2, `{"unit":-1,"paid_irt":0,"paid_grant_irt":0,"source":"new_source","currency":"USD"}`),
		transaction(3, `{"unit":1,"paid_irt":0,"source":"credit","currency":"UNIT"}`),
		transaction(4, `{"unit":1,"paid_irt":0,"paid_grant_irt":0,"source":"credit","currency":"IRT"}`),
		transaction(5, `{"unit":"1e99","paid_irt":0,"paid_grant_irt":0,"source":"credit","currency":"UNIT"}`),
		transaction(6, `null`),
		transaction(77, good), // not asked for
	}, ",") + `]}`
	var asked []string
	client, _ := costClient(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string][]string
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		asked = in["transaction_ids"]
		_, _ = io.WriteString(w, body)
	})
	ids := []string{"not a uuid"}
	for i := range 7 {
		ids = append(ids, fmt.Sprintf(costID, i+1))
	}
	costs, err := client.ExactCosts(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, ids[1:]) {
		t.Errorf("asked for %q", asked)
	}
	want := []provider.ExactCost{
		{RequestID: ids[1], Unit: "0.00000660", PaidUnit: "6.6e-06", PaidIRT: "0", PaidGrantIRT: "1.55", Currency: "UNIT", Source: "grant"},
		{RequestID: ids[2], Unit: "-1", PaidIRT: "0", PaidGrantIRT: "0", Currency: "USD", Source: "new_source"},
	}
	if !slices.Equal(costs, want) {
		t.Errorf("costs = %+v", costs)
	}
	if text := fmt.Sprintf("%+v", costs); strings.Contains(text, "9999") || strings.Contains(text, "192.0.2.77") {
		t.Error("a part of the key or an address was kept")
	}
}

func TestExactCostsWithoutValidIDSendNothing(t *testing.T) {
	client, _ := costClient(t, func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") })
	if costs, err := client.ExactCosts(t.Context(), []string{"", "seed-1"}); costs != nil || err != nil {
		t.Errorf("costs = %v, %v", costs, err)
	}
	many := slices.Repeat([]string{fmt.Sprintf(costID, 1)}, provider.MaxCostLookup+1)
	_, err := client.ExactCosts(t.Context(), many)
	wantError(t, err, provider.BadRequest, 0)
}

// Three lookups a minute at most, fewer when AvalAI says so (AC-78).
func TestAccountLimit(t *testing.T) {
	status, header := 200, map[string]string{}
	requests := 0
	client, now := costClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		for name, value := range header {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"transactions":[]}`)
	})
	ask := func() error {
		_, err := client.ExactCosts(t.Context(), []string{fmt.Sprintf(costID, 1)})
		return err
	}
	for range 60 { // a minute, once a second
		if err := ask(); err != nil {
			wantError(t, err, provider.RateLimited, 0)
		}
		*now = now.Add(time.Second)
	}
	if requests != 3 {
		t.Errorf("%d requests in a minute", requests)
	}
	for _, test := range []struct {
		name          string
		status        int
		header        map[string]string
		blocked, open time.Duration
	}{
		{"nothing left, duration", 200, map[string]string{"x-ratelimit-remaining-requests": "0", "x-ratelimit-reset-requests": "2m0s"}, 119 * time.Second, 120 * time.Second},
		{"nothing left, seconds", 200, map[string]string{"x-ratelimit-remaining-requests": "0", "x-ratelimit-reset-requests": "90"}, 89 * time.Second, 90 * time.Second},
		{"nothing left, no time", 200, map[string]string{"x-ratelimit-remaining-requests": "0"}, 59 * time.Second, 60 * time.Second},
		{"far reset", 200, map[string]string{"x-ratelimit-remaining-requests": "0", "x-ratelimit-reset-requests": "9000h"}, time.Hour - time.Second, time.Hour},
		{"some left", 200, map[string]string{"x-ratelimit-remaining-requests": "2", "x-ratelimit-reset-requests": "2m"}, 20 * time.Second, 21 * time.Second},
		{"refused", 429, nil, 59 * time.Second, 60 * time.Second},
	} {
		*now = now.Add(2 * time.Hour)
		status, header = test.status, test.header
		before := requests
		if err := ask(); err != nil && test.status == 200 {
			t.Fatalf("%s: %v", test.name, err)
		}
		start := *now
		*now = start.Add(test.blocked)
		wantError(t, ask(), provider.RateLimited, 0)
		if requests != before+1 {
			t.Errorf("%s: asked again too early", test.name)
		}
		*now = start.Add(test.open)
		if status = 200; ask() != nil || requests != before+2 {
			t.Errorf("%s: still blocked", test.name)
		}
	}
}

func TestExactCostErrors(t *testing.T) {
	for name, test := range map[string]struct {
		status   int
		body     string
		category provider.Category
	}{
		"not JSON": {200, `<html>`, provider.InvalidResponse}, "wrong shape": {200, `{"transactions":{}}`, provider.InvalidResponse},
		"key refused": {401, `{}`, provider.Auth}, "down": {503, `{}`, provider.Unavailable},
	} {
		client, _ := costClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
		})
		_, err := client.ExactCosts(t.Context(), []string{fmt.Sprintf(costID, 1)})
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		wantError(t, err, test.category, test.status)
	}
}
