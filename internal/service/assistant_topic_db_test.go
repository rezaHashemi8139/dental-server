package service

import (
	"context"
	"slices"
	"testing"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// An administrator switches the topic filter on, and its calls are recorded, counted and charged
// like all others.
func TestTopicFilterInDatabase(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	n := 0
	filter := fake.NewDecisions(e.ai, func(req provider.DecisionRequest) (provider.DecisionReply, error) {
		n++
		reply, err := sure(1)(req)
		reply.RequestID = "decision-" + string(rune('0'+n))
		return reply, err
	})
	e.deps.AIProviders = []provider.Provider{filter}
	e.exec(`INSERT INTO ai_models (provider_key, model_key, mode, enabled) VALUES ('avalai', 'jev', 'decision', false)`)
	e.exec(`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, cached_input_per_1m, output_per_1m)
		SELECT id, now() - interval '1 hour', 0.042, 0, 0 FROM ai_models WHERE model_key = 'jev'`)
	var jev, chat [16]byte
	if err := e.deps.DB.QueryRow(ctx, `SELECT (SELECT id FROM ai_models WHERE model_key = 'jev'), (SELECT id FROM ai_models WHERE model_key = 'm')`).Scan(&jev, &chat); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE ai_settings SET user_turns_per_minute = 60`)

	// Off by default.
	if turn := e.start(startRequest(1, offTopicMessage)); turn.GetAssistantMessage() == offTopicTexts["fa"] || len(filter.Asked()) != 0 {
		t.Fatalf("while off: %v", turn)
	}

	change := func(enabled bool, model []byte) (*dentalv1.GetAiRoutingResponse, error) {
		res, err := admin.UpdateAiDecisionEngine(ctx, &dentalv1.UpdateAiDecisionEngineRequest{Enabled: enabled, ModelId: model, Reason: "test"})
		return res.GetRouting(), err
	}
	_, err := change(true, nil)
	wantReason(t, "on without a model", err, reasonInvalidArgument)
	_, err = change(true, jev[:])
	wantReason(t, "on with a disabled model", err, reasonAiModelNotEligible)
	_, err = change(true, chat[:])
	wantReason(t, "on with a chat model", err, reasonAiModelNotEligible)
	e.exec(`UPDATE ai_models SET enabled = true WHERE model_key = 'jev'`)
	routing, err := change(true, jev[:])
	if err != nil || !routing.GetDecisionEngineEnabled() || !slices.Equal(routing.GetDecisionModelId(), jev[:]) {
		t.Fatalf("on: %v, %v", routing, err)
	}

	before, beforeMonth := rat(e.text(countedDay)), rat(e.text(countedMonth))
	req := startRequest(2, offTopicMessage)
	turn := e.start(req)
	if turn.GetStatus() != completed || turn.GetAssistantMessage() != offTopicTexts["fa"] || len(e.ai.Requests()) != 1 || len(filter.Asked()) != 1 {
		t.Fatalf("while on: %v, %d calls of the main model", turn, len(e.ai.Requests()))
	}
	// 500 tokens at 0.042 USD per million, 1,000,000 rials per USD, 20 % markup.
	if n := e.count(`ai_provider_calls WHERE task_type = 'decision' AND operation = 'decision' AND status = 'succeeded' AND cost_status = 'pending'
		AND est_cost_rials = 21 AND charge_rials = 25.2 AND input_tokens = 500 AND provider_request_id = 'decision-1' AND routing ->> 'reason' = 'fixed'`); n != 1 {
		t.Errorf("%d records of the filter's call, want 1", n)
	}
	if day, month := rat(e.text(countedDay)), rat(e.text(countedMonth)); day.Sub(day, before).Cmp(rat("21")) != 0 || month.Sub(month, beforeMonth).Cmp(rat("25.2")) != 0 {
		t.Errorf("counted %s today and %s this month", day.FloatString(6), month.FloatString(6))
	}
	if n := e.count(`ai_turns WHERE status = 'completed' AND step = 1 AND provider_call_count = 1 AND tool_call_count = 0`); n != 2 {
		t.Errorf("%d turns with one call, want 2", n)
	}
	if n := e.count(`ai_cost_queue q JOIN ai_provider_calls c ON c.id = q.provider_call_id WHERE c.operation = 'decision'`); n != 1 {
		t.Error("the exact cost is not looked up")
	}
	// The text is in no table, not even its record's metadata.
	if n := e.count(`ai_provider_calls WHERE to_jsonb(ai_provider_calls)::text ILIKE '%weather%'`); n != 0 {
		t.Error("the message is in the usage record")
	}
	var turnID [16]byte
	if err := e.deps.DB.QueryRow(ctx, `SELECT turn_id FROM ai_provider_calls WHERE operation = 'decision'`).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	shown, err := admin.GetAiTurn(ctx, &dentalv1.GetAiTurnRequest{TurnId: turnID[:]})
	if err != nil || (len(shown.GetCalls()) != 1 || shown.GetCalls()[0].GetOperation() != dentalv1.AiOperation_AI_OPERATION_DECISION) {
		t.Errorf("turn in the panel: %v, %v", shown, err)
	}

	// Off again at once, also when the model may not be used any more. The model is remembered.
	e.exec(`UPDATE ai_models SET enabled = false WHERE model_key = 'jev'`)
	if routing, err = change(false, nil); err != nil || routing.GetDecisionEngineEnabled() || !slices.Equal(routing.GetDecisionModelId(), jev[:]) {
		t.Fatalf("off: %v, %v", routing, err)
	}
	if turn := e.start(startRequest(3, offTopicMessage)); turn.GetAssistantMessage() == offTopicTexts["fa"] || len(filter.Asked()) != 1 {
		t.Errorf("after switching off: %v", turn)
	}
	if on, off := e.aiAudits("enable", "routing"), e.aiAudits("disable", "routing"); on != 1 || off != 1 {
		t.Errorf("%d and %d audit records", on, off)
	}
}
