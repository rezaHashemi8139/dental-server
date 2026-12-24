package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

func (m *memoryTurns) reserveDecision(_ context.Context, turn *storedTurn, req *provider.DecisionRequest, _ pgtype.UUID, _ time.Time) (*aiCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.decision == nil {
		return nil, nil
	}
	m.standing.sharedBalance, m.standing.dayUsed = new(big.Rat).Sub(new(big.Rat).SetInt64(memoryBalance), m.month).FloatString(6), m.day.FloatString(6)
	call, reason := planDecision(m.standing, turn, []*aiModel{m.decision}, aiRoute{fixed: m.decision.id}, req)
	if reason != "" {
		return nil, refuse(reason)
	}
	m.month, m.day = new(big.Rat).Add(m.month, call.reservedCharge), new(big.Rat).Add(m.day, call.reservedCost)
	m.find(turn.id).providerCalls++
	turn.providerCalls++
	m.calls = append(m.calls, call)
	return call, nil
}

func (brokenReserve) reserveDecision(context.Context, *storedTurn, *provider.DecisionRequest, pgtype.UUID, time.Time) (*aiCall, error) {
	return nil, errors.New("database is down")
}

func topicModel() *aiModel {
	return aiTestModel(9, "jev-test", func(m *aiModel) {
		m.Mode, m.Price = "decision", provider.Price{InputPer1M: "0.042", CachedInputPer1M: "0", OutputPer1M: "0"}
	})
}

// newTopicEnv is the assistant with the filter on. Its main model always says "Main".
func newTopicEnv(t *testing.T, judge func(provider.DecisionRequest) (provider.DecisionReply, error)) (*assistantEnv, *fake.Decisions) {
	t.Helper()
	e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("Main"), nil })
	filter := fake.NewDecisions(e.ai, judge)
	e.service.d.AIProviders = []provider.Provider{filter}
	e.store.decision = topicModel()
	return e, filter
}

func sure(probability float64) func(provider.DecisionRequest) (provider.DecisionReply, error) {
	return func(provider.DecisionRequest) (provider.DecisionReply, error) {
		return provider.DecisionReply{RequestID: "jev", Probability: probability, Usage: &provider.Usage{Input: 500, Output: 1, Total: 501}}, nil
	}
}

const offTopicMessage = "What is the weather tomorrow?"

func TestTopicFilterStops(t *testing.T) {
	for language, sentence := range offTopicTexts {
		e, filter := newTopicEnv(t, sure(topicThreshold))
		e.service.languages[language] = true
		req := startRequest(1, offTopicMessage)
		req.ClientContext.Language = language
		turn := e.start(req)
		if turn.GetStatus() != completed || turn.GetAssistantMessage() != sentence || turn.GetStep() != 1 || len(turn.GetToolCalls()) != 0 {
			t.Errorf("%s: %v", language, turn)
		}
		// A repeat gets the same reply and is not asked about again.
		if again := e.start(req); again.GetAssistantMessage() != sentence {
			t.Errorf("%s: repeated: %v", language, again)
		}
		asked := filter.Asked()
		if len(e.ai.Requests()) != 0 || len(asked) != 1 {
			t.Fatalf("%s: %d calls of the main model, %d of the filter", language, len(e.ai.Requests()), len(asked))
		}
		// Only the message itself is sent.
		if asked[0].Model != "jev-test" || asked[0].Input != offTopicMessage || asked[0].Instructions != topicQuestion {
			t.Errorf("%s: asked %+v", language, asked[0])
		}
		// 500 tokens at 0.042 USD per million, 1,000,000 rials per USD, 20 % markup.
		r := e.store.results[0]
		if len(e.store.results) != 1 || r.status != "succeeded" || r.requestID != "jev" || r.costRials.FloatString(6) != "21.000000" || r.chargeRials.FloatString(6) != "25.200000" {
			t.Errorf("%s: record %+v", language, r)
		}
		call, kept := e.store.calls[0], e.store.turns[0]
		if call.reservedCost.Cmp(r.costRials) < 0 || e.store.day.Cmp(call.reservedCost) != 0 || e.store.month.Cmp(call.reservedCharge) != 0 || kept.providerCalls != 1 {
			t.Errorf("%s: counted %s, %s and %d calls", language, e.store.day.FloatString(6), e.store.month.FloatString(6), kept.providerCalls)
		}
		if kept.holds != statesFinal || bytes.Contains(kept.sealed, []byte("weather")) {
			t.Errorf("%s: kept %s", language, kept.holds)
		}
	}
}

// Whatever is not a clear yes changes nothing for the user.
func TestTopicFilterLetsThrough(t *testing.T) {
	fails := func(err error) func(provider.DecisionRequest) (provider.DecisionReply, error) {
		return func(provider.DecisionRequest) (provider.DecisionReply, error) { return provider.DecisionReply{}, err }
	}
	follows := func(req *dentalv1.StartTurnRequest) {
		req.Context = []*dentalv1.AssistantContextMessage{{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_ASSISTANT, Text: "Which day?"}}
	}
	for name, test := range map[string]struct {
		judge  func(provider.DecisionRequest) (provider.DecisionReply, error)
		text   string
		change func(*assistantEnv, *dentalv1.StartTurnRequest)
		asked  int
		record string // status of the filter's call
	}{
		"off":            {judge: sure(1), change: func(e *assistantEnv, _ *dentalv1.StartTurnRequest) { e.store.decision = nil }},
		"in doubt":       {judge: sure(topicThreshold - 0.01), asked: 1, record: "succeeded"},
		"inside":         {judge: sure(0), asked: 1, record: "succeeded"},
		"unreadable":     {judge: fails(&provider.Error{Category: provider.InvalidResponse, Status: 200}), asked: 1, record: "failed"},
		"unavailable":    {judge: fails(&provider.Error{Category: provider.Unavailable, Status: 503}), asked: 1, record: "failed"},
		"timeout":        {judge: fails(&provider.Error{Category: provider.Timeout}), asked: 1, record: "unknown_outcome"},
		"no key":         {judge: fails(provider.ErrNotConfigured), asked: 1, record: "failed"},
		"follow-up":      {judge: sure(1), change: func(_ *assistantEnv, req *dentalv1.StartTurnRequest) { follows(req) }},
		"greeting":       {judge: sure(1), text: "Hello"},
		"name":           {judge: sure(1), text: "Ali  Rezaei"},
		"few calls left": {judge: sure(1), change: func(e *assistantEnv, _ *dentalv1.StartTurnRequest) { e.store.standing.limits.TurnMaxProviderCalls = 3 }},
		"no such adapter": {judge: sure(1), change: func(e *assistantEnv, _ *dentalv1.StartTurnRequest) {
			e.service.d.AIProviders = []provider.Provider{e.ai}
		}, record: "failed"},
		"no sentence text": {judge: sure(1), change: func(e *assistantEnv, req *dentalv1.StartTurnRequest) {
			e.service.languages["xx"], pageNames["xx"], req.ClientContext.Language = true, pageNames["en"], "xx"
		}},
	} {
		e, filter := newTopicEnv(t, test.judge)
		if test.text == "" {
			test.text = offTopicMessage
		}
		req := startRequest(1, test.text)
		if test.change != nil {
			test.change(e, req)
		}
		if turn := e.start(req); turn.GetStatus() != completed || turn.GetAssistantMessage() != "Main" {
			t.Errorf("%s: %v", name, turn)
		}
		if len(e.ai.Requests()) != 1 || len(filter.Asked()) != test.asked {
			t.Errorf("%s: %d calls of the main model, %d of the filter", name, len(e.ai.Requests()), len(filter.Asked()))
		}
		if test.record == "" {
			if len(e.store.results) != 1 {
				t.Errorf("%s: %d records, want the main model's only", name, len(e.store.results))
			}
		} else if len(e.store.results) != 2 || e.store.results[0].status != test.record {
			t.Errorf("%s: records %+v", name, e.store.results)
		} else if r := e.store.results[0]; r.status != "succeeded" && r.chargeRials.Sign() != 0 {
			t.Errorf("%s: charged %s", name, r.chargeRials.FloatString(6))
		}
	}
}

// The turn does not wait for a slow filter, but its call is still recorded with its id.
func TestSlowTopicFilter(t *testing.T) {
	release := make(chan struct{})
	e, _ := newTopicEnv(t, func(req provider.DecisionRequest) (provider.DecisionReply, error) {
		<-release
		return sure(1)(req)
	})
	e.service.topicWait = 10 * time.Millisecond
	if turn := e.start(startRequest(1, offTopicMessage)); turn.GetAssistantMessage() != "Main" {
		t.Errorf("turn: %v", turn)
	}
	close(release)
	for range 500 {
		e.store.mu.Lock()
		results := e.store.results
		e.store.mu.Unlock()
		if len(results) == 2 {
			if results[1].requestID != "jev" || results[1].status != "succeeded" {
				t.Errorf("record %+v", results[1])
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("the late answer was not recorded")
}

// The filter's worst case counts against the same limits; when they refuse it, the main call decides.
func TestTopicFilterLimits(t *testing.T) {
	e, filter := newTopicEnv(t, sure(1))
	e.store.day = new(big.Rat).SetInt64(*e.store.standing.limits.DailyCostCapRials)
	_, err := e.client.StartTurn(context.Background(), startRequest(1, offTopicMessage))
	if err == nil && len(e.ai.Requests()) != 0 || len(filter.Asked()) != 0 {
		t.Errorf("%v after %d calls of the filter", err, len(filter.Asked()))
	}

	standing := e.store.standing
	plan := func(models []*aiModel, route aiRoute) string {
		standing.sharedBalance, standing.dayUsed = "1000000", "0"
		_, reason := planDecision(standing, &storedTurn{subscriptionID: standing.subscriptionID}, models, route, &provider.DecisionRequest{Input: "text"})
		return reason
	}
	jev, other := topicModel(), aiTestModel(8, "other", func(m *aiModel) { m.Mode = "decision" })
	for name, test := range map[string]struct {
		models []*aiModel
		route  aiRoute
		want   string
	}{
		"chosen":            {[]*aiModel{other, jev}, aiRoute{fixed: jev.id}, ""},
		"none chosen":       {[]*aiModel{jev}, aiRoute{}, reasonAiNoModel},
		"chosen one is off": {[]*aiModel{other}, aiRoute{fixed: jev.id}, reasonAiNoModel},
		"only a fallback":   {[]*aiModel{other}, aiRoute{fixed: jev.id, fallback: other.id}, reasonAiNoModel},
	} {
		if got := plan(test.models, test.route); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
	standing.aiEnabled = false
	if got := plan([]*aiModel{jev}, aiRoute{fixed: jev.id}); got != reasonAiDisabled {
		t.Errorf("kill switch: %q", got)
	}
}

func TestTopicFilterLogsNoText(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)
	for _, judge := range []func(provider.DecisionRequest) (provider.DecisionReply, error){sure(1), sure(0),
		func(provider.DecisionRequest) (provider.DecisionReply, error) {
			return provider.DecisionReply{}, &provider.Error{Category: provider.InvalidResponse, Status: 200}
		}} {
		e, _ := newTopicEnv(t, judge)
		e.start(startRequest(1, "MARKER-7319 is what I say"))
	}
	if !strings.Contains(log.String(), "probability=1") || strings.Contains(log.String(), "MARKER") {
		t.Errorf("log: %s", log.String())
	}
}

func TestTryTopicFilter(t *testing.T) {
	filter := fake.NewDecisions(&fake.Chat{Provider: fake.Provider{ID: "avalai"}}, func(req provider.DecisionRequest) (provider.DecisionReply, error) {
		switch {
		case strings.Contains(req.Input, "weather"), strings.Contains(req.Input, "wrong"):
			return sure(0.95)(req)
		case strings.Contains(req.Input, "broken"):
			return provider.DecisionReply{}, &provider.Error{Category: provider.Unavailable, Status: 503}
		}
		return sure(0.05)(req)
	})
	deps := &Deps{AIProviders: []provider.Provider{filter}}
	var out strings.Builder
	file := "# Title\ninside: Book Ali for tomorrow\ninside: this is wrong here\ninside: Hello\ninside, photo: What is this photo?\noutside: " + offTopicMessage + "\r\noutside: Tell me a joke\noutside: this one is broken\nnote: ignored\n"
	if err := tryTopicFilter(t.Context(), deps, topicModel(), strings.NewReader(file), &out); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"WRONGLY STOPPED  0.950", "not asked", "What is this photo? [photo]", "unavailable", "Wrongly stopped: 1 of 4 inside", "Not stopped: 1 of 3 outside", "Failed: 1.", "Cost: 0.00010500 USD"} {
		if !strings.Contains(out.String(), part) {
			t.Errorf("no %q in\n%s", part, out.String())
		}
	}
	asked := filter.Asked()
	if len(asked) != 6 {
		t.Fatalf("%d calls, want 6", len(asked))
	}
	for i, req := range asked {
		if photo := req.Input == "What is this photo?"; (req.Instructions == topicQuestion+topicPhotoNote) != photo {
			t.Errorf("call %d, %q: asked %q", i, req.Input, req.Instructions)
		}
	}

	filter.Judge = func(provider.DecisionRequest) (provider.DecisionReply, error) {
		return provider.DecisionReply{}, provider.ErrDisabled
	}
	if err := tryTopicFilter(t.Context(), deps, topicModel(), strings.NewReader(file), &out); !errors.Is(err, provider.ErrDisabled) {
		t.Errorf("switched off: %v", err)
	}
	if err := tryTopicFilter(t.Context(), deps, topicModel(), strings.NewReader("nothing"), &out); err == nil {
		t.Error("a file without sentences is no error")
	}
}

// Of a message with photos the filter judges the text alone, by the same rules. The photos never
// reach it, and too few words beside a photo say nothing about what the photo is.
func TestTopicFilterAndPhotos(t *testing.T) {
	photo := jpegOf(t, 40, 30, "MARKER-PHOTO")
	for name, test := range map[string]struct {
		text        string
		probability float64
		asked       int
		stopped     bool
	}{
		"no text":              {probability: 1},
		"two words":            {text: "this one", probability: 1},
		"a text outside":       {text: offTopicMessage, probability: 1, asked: 1, stopped: true},
		"a text inside":        {text: "Book this patient tomorrow", probability: 0, asked: 1},
		"a text in some doubt": {text: "What is in this photo?", probability: topicThreshold - 0.01, asked: 1},
	} {
		e := newPhotoEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("Main"), nil })
		filter := fake.NewDecisions(e.ai, sure(test.probability))
		e.service.d.AIProviders = []provider.Provider{filter}
		e.store.decision = topicModel()

		turn := e.start(photoRequest(1, test.text, photo, photo))
		want, sent := "Main", 1
		if test.stopped {
			want, sent = offTopicTexts["fa"], 0
		}
		if turn.GetStatus() != completed || turn.GetAssistantMessage() != want || len(e.ai.Requests()) != sent {
			t.Errorf("%s: %d calls of the main model, %v", name, len(e.ai.Requests()), turn)
		}
		if sent == 1 && e.ai.Requests()[0].Images() != 2 {
			t.Errorf("%s: %d photos reached the main model, want 2", name, e.ai.Requests()[0].Images())
		}
		// The filter is told that there is a photo, and nothing more about it.
		asked := filter.Asked()
		if len(asked) != test.asked || len(asked) == 1 && (asked[0].Input != test.text || asked[0].Instructions != topicQuestion+topicPhotoNote) {
			t.Errorf("%s: asked %+v", name, asked)
		}
		if kept := e.store.turns[0]; kept.holds != statesFinal || len(kept.sealed) > 500 {
			t.Errorf("%s: %d bytes kept after the end", name, len(kept.sealed))
		}
	}
}

// A recording is only turned into text. The text that the user sends after checking it is judged
// like a typed message.
func TestTopicFilterAndVoice(t *testing.T) {
	e, filter := newTopicEnv(t, sure(1))
	e.ai.Hear = hears(offTopicMessage)
	e.store.standing.voiceOptIn = true
	e.store.voice = []*aiModel{aiTestModel(7, "whisper-test", func(m *aiModel) {
		m.Mode, m.Price, m.audioFormats = "transcription", provider.Price{AudioPerMinute: "0.006"}, []string{"audio/wav"}
	})}
	req := voiceRequest(1, time.Second)
	req.Text = offTopicMessage
	heard := e.start(req)
	if heard.GetTranscript() != offTopicMessage || heard.GetAssistantMessage() != "" || len(filter.Asked()) != 0 || len(e.store.calls) != 1 {
		t.Fatalf("recording: %v, the filter was asked %d times", heard, len(filter.Asked()))
	}
	confirmed := e.start(startRequest(2, heard.GetTranscript()))
	if confirmed.GetAssistantMessage() != offTopicTexts["fa"] || len(filter.Asked()) != 1 || len(e.ai.Requests()) != 0 {
		t.Errorf("confirmed text: %v, the filter was asked %d times", confirmed, len(filter.Asked()))
	}
}
