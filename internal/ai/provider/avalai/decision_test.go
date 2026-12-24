package avalai

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"dental-server/internal/ai/provider"
)

func TestDecide(t *testing.T) {
	var sent map[string]any
	server, calls := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/decisions" || r.Header.Get("Authorization") != "Bearer "+canary {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		w.Header().Set("avalai-request-id", "req-1")
		_, _ = io.WriteString(w, `{"id":"x","answers":[{"name":"other","probability":0.1},{"name":"q","type":"predicate","probability":0.97}],
			"usage":{"input_tokens":120,"output_tokens":3,"total_tokens":123},"estimated_cost":{"unit":0.000005}}`)
	})
	reply, err := newTestClient(server.URL, on).Decide(t.Context(), provider.DecisionRequest{Model: "jev-latest", Input: "text", Name: "q", Instructions: "Is it?"})
	if err != nil || calls.Load() != 1 {
		t.Fatalf("error %v after %d calls", err, calls.Load())
	}
	if want := (provider.DecisionReply{RequestID: "req-1", Probability: 0.97, Usage: &provider.Usage{Input: 120, Output: 3, Total: 123}}); !reflect.DeepEqual(reply, want) {
		t.Errorf("reply = %+v", reply)
	}
	want := map[string]any{"model": "jev-latest", "input": "text",
		"questions": []any{map[string]any{"type": "predicate", "name": "q", "instructions": "Is it?"}}}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %v", sent)
	}
}

func TestParseDecision(t *testing.T) {
	for body, want := range map[string]float64{
		`{"answers":[{"name":"q","probability":0}]}`:                 0,
		`{"answers":[{"name":"q","probability":1}]}`:                 1,
		`{"answers":{"q":{"type":"predicate","probability":0.5}}}`:   0.5,
		`{"answers":[{"name":"q","probability":1.2}]}`:               -1,
		`{"answers":[{"name":"q","probability":-0.1}]}`:              -1,
		`{"answers":[{"name":"q","probability":"high"}]}`:            -1,
		`{"answers":[{"name":"q","choice":"yes","confidence":0.9}]}`: -1,
		`{"answers":[{"name":"other","probability":0.9}]}`:           -1,
		`{"answers":{"other":{"probability":0.9}}}`:                  -1,
		`{"answers":[]}`:      -1,
		`{"answers":null}`:    -1,
		`{"probability":0.9}`: -1,
		`not JSON`:            -1,
	} {
		reply := provider.DecisionReply{Probability: -1}
		if ok := parseDecision([]byte(body), "q", &reply); ok != (want >= 0) || reply.Probability != want {
			t.Errorf("%s: %v, %v", body, ok, reply.Probability)
		}
	}
}

// What a failed answer cost is still known, and its text is in no error.
func TestDecideFailures(t *testing.T) {
	status, body := 200, ""
	server, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("avalai-request-id", "req-2")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	for _, test := range []struct {
		status   int
		body     string
		category provider.Category
		usage    bool
	}{
		{200, `{"answers":[{"name":"q"}],"usage":{"input_tokens":9,"total_tokens":9}}`, provider.InvalidResponse, true},
		{200, `SECRET-ANSWER`, provider.InvalidResponse, false},
		{404, `SECRET-ANSWER`, provider.BadRequest, false},
		{503, `SECRET-ANSWER`, provider.Unavailable, false},
	} {
		status, body = test.status, test.body
		reply, err := newTestClient(server.URL, on).Decide(t.Context(), provider.DecisionRequest{Model: "m", Input: strings.Repeat("SECRET-ANSWER", 2), Name: "q"})
		wantError(t, err, test.category, test.status, "SECRET-ANSWER")
		if reply.RequestID != "req-2" || (reply.Usage != nil) != test.usage {
			t.Errorf("%d %s: %+v", test.status, test.body, reply)
		}
	}
}
