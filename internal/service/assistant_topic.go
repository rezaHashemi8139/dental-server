package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/logging"
)

// The topic filter (D-137): a small, cheap model looks at the first message of a conversation.
// One that is clearly outside the app gets the fixed sentence, and the main model is not asked.
// In every other case, and whenever something goes wrong here, the turn goes on as if there were
// no filter: topicRule in the system prompt still applies.

const (
	// From this probability on a message counts as clearly outside.
	topicThreshold = 0.9
	// How long a turn waits for the answer, and how long the request itself may take. It is not cut
	// off with the wait: only its answer has the id under which its cost can be found, and a
	// payment without a record looks like someone else using the key.
	topicWait  = 2 * time.Second
	topicLimit = 10 * time.Second
	// Shorter messages are names, greetings, dates or amounts, and too little to judge.
	topicMinWords = 3
	// The turn must have this many calls left for its real work.
	topicCallsLeft = 3
)

// topicQuestion is what the filter asks about a message.
const topicQuestion = "The input is one message that a user typed to the assistant inside the desktop app of a dental clinic, usually in Persian. " +
	"Is the message clearly and entirely about something that has nothing to do with this app or with the clinic's work? " +
	"Yes, for example: news, weather, prices of things, currencies, general knowledge, sports, entertainment, recipes, travel, " +
	"writing or translating texts, programming, other apps, and dentistry or medicine as general knowledge. " +
	"No: patients and anything about one of them, appointments, treatments, prescriptions, payments, debts, discounts, expenses, invoices, suppliers, " +
	"laboratories, reports, work hours, messages and reminders, doctors, colleagues and their roles, settings, backups, printing, " +
	"the phone app, the subscription, help with this app or a fault in it, greetings, thanks, names, dates, times, numbers, " +
	"what the assistant can do, and every message that is unclear, incomplete or only partly about something else. " +
	"If in doubt, the answer is no."

// topicPhotoNote goes with the question when the message has photos. The filter never gets them.
const topicPhotoNote = " The user attached a photo to this message. You cannot see it: it may well show something of the clinic, " +
	"such as a card, a form, a letter or an X-ray. " +
	"If the message asks about the photo or can only be understood with it, the answer is no."

func topicRequest(message provider.Message) provider.DecisionRequest {
	question := topicQuestion
	if len(message.Images) > 0 {
		question += topicPhotoNote
	}
	return provider.DecisionRequest{Input: message.Content, Name: "outside_the_app", Instructions: question}
}

// topicText is the message that the filter may judge, "" for none. A message that follows others is
// never judged: alone, "the second one" or "and on Thursday?" says nothing, and whoever was
// stopped by mistake gets through by writing again.
func topicText(messages []provider.Message) string {
	if len(messages) != 1 || len(strings.Fields(messages[0].Content)) < topicMinWords {
		return ""
	}
	return messages[0].Content
}

// firstStep is step for a new turn: with the topic filter before it.
func (s *AssistantService) firstStep(ctx context.Context, turn *storedTurn, state *turnState, tools *offer) (*dentalv1.AssistantTurn, error) {
	if sentence := offTopicTexts[state.Client.Language]; sentence != "" && s.offTopic(ctx, turn, state) {
		return s.endStep(context.WithoutCancel(ctx), turn, &turnState{Text: sentence}, &turnEnd{status: turnCompleted}, "", nil)
	}
	return s.step(ctx, turn, state, tools)
}

// offTopic reports whether the filter is sure that the message is outside the app.
func (s *AssistantService) offTopic(ctx context.Context, turn *storedTurn, state *turnState) bool {
	if topicText(state.Messages) == "" {
		return false
	}
	ctx = context.WithoutCancel(ctx)
	req := topicRequest(state.Messages[0])
	call, err := s.store.reserveDecision(ctx, turn, &req, randomUUID(), s.d.Now())
	if err != nil {
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			slog.Warn("topic filter not asked", "turn", turn.id, "reason", refused.Message())
		} else {
			slog.Error("topic filter failed", "turn", turn.id, "error", err)
		}
		return false
	}
	if call == nil {
		return false
	}
	answer := make(chan bool, 1)
	go func() {
		defer logging.ExitOnPanic("topic filter")
		answer <- s.judge(ctx, call, req)
	}()
	select {
	case outside := <-answer:
		return outside
	case <-time.After(s.topicWait):
		slog.Warn("topic filter too slow", "call", call.id)
		return false
	}
}

// judge sends the reserved question once and records what came of it. The log and the usage record
// hold numbers only, nothing of the message.
func (s *AssistantService) judge(ctx context.Context, call *aiCall, req provider.DecisionRequest) bool {
	sendCtx, cancel := context.WithTimeout(ctx, call.timeLimit)
	started := time.Now()
	reply, callErr := decide(sendCtx, s.d, call.providerKey, req)
	cancel()

	result := callResultOf(call, callReply{requestID: reply.RequestID, usage: reply.Usage}, callErr)
	result.latency = time.Since(started)
	saveCtx, cancelSave := context.WithTimeout(ctx, saveTimeout)
	defer cancelSave()
	if err := s.store.settle(saveCtx, call, result, s.d.Now()); err != nil {
		slog.Error("record of a topic filter call failed", "call", call.id, "error", err)
	}
	if callErr != nil {
		slog.Warn("topic filter call failed", "call", call.id, "error", callErr)
		return false
	}
	outside := reply.Probability >= topicThreshold
	slog.Info("topic filter", "call", call.id, "outside", outside, "probability", reply.Probability, "duration", result.latency)
	return outside
}

func decide(ctx context.Context, d *Deps, providerKey string, req provider.DecisionRequest) (provider.DecisionReply, error) {
	adapter, ok := d.aiProvider(providerKey).(provider.Decider)
	if !ok {
		return provider.DecisionReply{}, provider.ErrNotConfigured
	}
	return adapter.Decide(ctx, req)
}

// planDecision is planCall for a question of the topic filter.
func planDecision(standing *aiStanding, turn *storedTurn, models []*aiModel, route aiRoute, req *provider.DecisionRequest) (*aiCall, string) {
	if reason := standing.refusal(turn.subscriptionID); reason != "" {
		return nil, reason
	}
	if int64(turn.providerCalls)+1+topicCallsLeft > standing.limits.TurnMaxProviderCalls {
		return nil, reasonAiTurnLimit
	}
	// Only the model that an administrator chose: how sure another one must be is not known.
	model, warning := effectiveAiModel(route, models, true)
	if !route.fixed.Valid || model == nil || model.id != route.fixed {
		return nil, reasonAiNoModel
	}
	req.Model = model.Key
	call := &aiCall{
		providerKey: model.providerKey, model: model, maxInput: req.MaxInputTokens(), maxOutput: topicMaxOutput,
		routedBy: aiRouteReason(route, warning), timeLimit: topicLimit, pricing: standing.pricing, rate: rat(standing.rate),
	}
	call.worstUSD = chatCostUSD(model.Price, int64(call.maxInput), 0, int64(call.maxOutput))
	cost := new(big.Rat).Mul(call.worstUSD, call.rate)
	charge, ok := call.worstCharge(cost)
	if !ok {
		return nil, reasonAiDisabled
	}
	call.reservedCost, call.reservedCharge = roundUp(cost), roundUp(charge)
	return call, ""
}

// topicMaxOutput is what an answer is assumed to count as output at most. The request has no such
// limit, and the answer is one number.
const topicMaxOutput = 100

func (s *dbTurnStore) reserveDecision(ctx context.Context, turn *storedTurn, req *provider.DecisionRequest, requestID pgtype.UUID, now time.Time) (*aiCall, error) {
	var on bool
	if err := s.d.DB.QueryRow(ctx, `SELECT decision_engine_enabled FROM ai_settings`).Scan(&on); err != nil {
		return nil, fmt.Errorf("decision engine switch: %w", err)
	}
	if !on {
		return nil, nil
	}
	return s.reserve(ctx, turn, &aiRequest{decision: req}, requestID, now)
}
