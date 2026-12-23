package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

// How long the outcome of a step may take to store, after the step's own time is over.
const saveTimeout = 10 * time.Second

// step asks the model once and stores what comes of it: an answer, tool calls or a failure.
// It goes on when the desktop hangs up, so that a repeat of the request finds the reply.
func (s *AssistantService) step(ctx context.Context, turn *storedTurn, state *turnState, tools *offer) (*dentalv1.AssistantTurn, error) {
	ctx = context.WithoutCancel(ctx)
	reply, reason, err := s.paidCall(ctx, turn, state, tools)
	if err == nil && reason == "" {
		reason = takeReply(turn, state, tools, reply)
	}
	if err != nil {
		slog.Error("assistant turn failed", "turn", turn.id, "error", err)
		reason = reasonAiUnavailable
	}

	end := &turnEnd{status: turnAwaitingTools, toolCalls: len(state.Calls)}
	switch {
	case reason != "":
		end = &turnEnd{status: turnFailed, failureReason: reason}
	case len(state.Calls) == 0:
		// Only the reply stays: the working content goes in the same transaction.
		end.status, state = turnCompleted, &turnState{Text: state.Text}
	}
	session := Session{InstallationID: turn.installationID, UserID: turn.userID}
	if end.status != turnFailed {
		if end.sealed, err = s.seal(state, uuidBytes(turn.id), session); err != nil {
			return nil, internal(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	stored, err := s.store.finish(ctx, turn, end, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	if !stored { // cancelled in between: the reply is dropped
		if turn, err = s.ownTurn(ctx, session, uuidBytes(turn.clientTurnID)); err != nil {
			return nil, err
		}
	}
	return s.reply(turn, session)
}

// paidCall is the only code that sends a paid request. It reserves the worst case first, in
// one transaction with every check (turnStore.reserve), sends exactly one request, never
// again, and records what came of it. The reservation stays counted until exact costs exist.
//
// reason is why the turn ends; err is a problem of this server.
func (s *AssistantService) paidCall(ctx context.Context, turn *storedTurn, state *turnState, tools *offer) (reply provider.ChatReply, reason string, err error) {
	req := chatRequestFor(state, tools)
	id := randomUUID()
	req.RequestID = id.String()
	call, err := s.store.reserve(ctx, turn, &req, id, s.d.Now())
	if err != nil {
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return reply, refused.Message(), nil
		}
		return reply, "", fmt.Errorf("reserve: %w", err)
	}

	adapter, ok := s.d.aiProvider(call.providerKey).(provider.Chatter)
	sendCtx, cancel := context.WithTimeout(ctx, call.timeLimit)
	started := time.Now()
	callErr := error(provider.ErrNotConfigured)
	if ok {
		reply, callErr = adapter.Chat(sendCtx, req)
	}
	cancel()

	result := callResultOf(call, reply, callErr)
	result.latency = time.Since(started)
	saveCtx, cancelSave := context.WithTimeout(ctx, saveTimeout)
	defer cancelSave()
	if err := s.store.settle(saveCtx, call, result, s.d.Now()); err != nil {
		return reply, "", fmt.Errorf("record of a call: %w", err)
	}
	switch {
	case errors.Is(callErr, provider.ErrDisabled):
		return reply, reasonAiDisabled, nil
	case callErr != nil:
		slog.Warn("AI call failed", "call", call.id, "error", callErr)
		return reply, reasonAiUnavailable, nil
	case reply.Refused:
		return reply, reasonAiContentRejected, nil
	}
	return reply, "", nil
}

// randomUUID returns a new random UUID (version 4).
func randomUUID() pgtype.UUID {
	id := [16]byte(secure.RandomBytes(16))
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	return pgtype.UUID{Bytes: id, Valid: true}
}

// chatRequestFor is the request without the model and its limit, which reserve sets.
func chatRequestFor(state *turnState, tools *offer) provider.ChatRequest {
	req := provider.ChatRequest{
		Messages:    append([]provider.Message{{Role: "system", Content: tools.systemPrompt(state.Client)}}, state.Messages...),
		NoToolCalls: state.WordsOnly,
		// At most one change per step: a model may not write two calls when one of them could be a change.
		ParallelTools: !tools.writes,
	}
	for _, t := range tools.tools {
		req.Tools = append(req.Tools, provider.Tool{Name: t.Name, Description: t.Description, Parameters: t.Parameters})
	}
	return req
}

// takeReply checks the model's reply and puts it into the state. It returns why the turn must
// end, or "". Nothing invalid ever reaches the desktop.
func takeReply(turn *storedTurn, state *turnState, tools *offer, reply provider.ChatReply) string {
	if len(reply.ToolCalls) == 0 {
		if reply.Text == "" {
			return reasonAiInvalidModelOutput
		}
		state.Text, state.Calls = reply.Text, nil
		return ""
	}
	if len(reply.ToolCalls) > maxStepCalls || state.WordsOnly {
		return reasonAiInvalidModelOutput
	}
	var calls []provider.ToolCall
	writes := 0
	for i, call := range reply.ToolCalls {
		tool := tools.find(call.Name)
		if tool == nil {
			return reasonAiInvalidModelOutput
		}
		arguments, ok := tool.Arguments(call.Arguments)
		if !ok || len(arguments) > maxArgumentsBytes {
			return reasonAiInvalidModelOutput
		}
		if tool.Writes {
			writes++
		}
		// The model's own id could be anything, so the server gives its own.
		calls = append(calls, provider.ToolCall{ID: fmt.Sprintf("s%dc%d", turn.step+1, i+1), Name: call.Name, Arguments: arguments})
	}
	if writes > 1 {
		return reasonAiInvalidModelOutput
	}
	if int64(turn.toolCalls+len(calls)) > turn.maxToolCalls {
		return reasonAiTurnLimit
	}
	state.Calls, state.Text = calls, ""
	state.Messages = append(state.Messages, provider.Message{Role: "assistant", ToolCalls: calls})
	return ""
}

const maxArgumentsBytes = 16 << 10

// aiCall is a call that may be sent: its worst case is reserved and its row is written.
type aiCall struct {
	id          pgtype.UUID
	requestID   pgtype.UUID
	providerKey string
	model       *aiModel
	timeLimit   time.Duration
	maxInput    int
	maxOutput   int
	pricing     aiPricing
	rate        *big.Rat // rials per USD, set by an administrator
	// Worst case.
	reservedCost, reservedCharge *big.Rat
	// Whose month and which day they are counted in.
	ownerID    pgtype.UUID
	reservedAt time.Time
}

// planCall decides whether the next call of a turn may be made, with which model, and what
// it can cost at most. It returns the reason if not. models are those of the turn's task
// that may be used now.
func planCall(standing *aiStanding, turn *storedTurn, models []*aiModel, fixed pgtype.UUID, req *provider.ChatRequest) (*aiCall, string) {
	if reason := standing.refusal(turn.subscriptionID); reason != "" {
		return nil, reason
	}
	limits := standing.limits
	if int64(turn.providerCalls) >= limits.TurnMaxProviderCalls {
		return nil, reasonAiTurnLimit
	}
	// Only the one model an administrator chose; no other is tried.
	model, _ := effectiveAiModel(aiRoute{fixed: fixed}, models, true)
	if !fixed.Valid || model == nil {
		return nil, reasonAiNoModel
	}
	req.Model, req.MaxTokens = model.Key, int(limits.CallMaxOutputTokens)
	if model.MaxOutputTokens != nil && int(*model.MaxOutputTokens) < req.MaxTokens {
		req.MaxTokens = int(*model.MaxOutputTokens)
	}
	// The last call of a turn must give an answer: more tool calls could not be answered.
	if int64(turn.providerCalls)+1 >= limits.TurnMaxProviderCalls {
		req.NoToolCalls = true
	}
	call := &aiCall{
		providerKey: model.providerKey, model: model, maxInput: req.MaxInputTokens(), maxOutput: req.MaxTokens,
		timeLimit: time.Duration(limits.TurnMaxSeconds) * time.Second, pricing: standing.pricing, rate: rat(standing.rate),
	}
	cost := new(big.Rat).Mul(chatCostUSD(model.Price, int64(call.maxInput), 0, int64(call.maxOutput)), call.rate)
	charge, ok := call.pricing.worstCharge(cost, int64(call.maxInput), int64(call.maxOutput))
	if !ok || cost.Sign() <= 0 {
		return nil, reasonAiDisabled
	}
	call.reservedCost, call.reservedCharge = roundUp(cost), roundUp(charge)
	return call, ""
}

// callResult is how a call ended, as in ai_provider_calls.
type callResult struct {
	status        string // 'succeeded', 'failed' or 'unknown_outcome'
	errorCategory string
	httpStatus    int
	requestID     string
	usage         *provider.Usage
	latency       time.Duration
	costUSD       *big.Rat
	costRials     *big.Rat
	chargeRials   *big.Rat
}

// overrun is what a call cost above its worst case, because the model did not keep its limit;
// 0 as a rule. The caps count it too.
func overrun(call *aiCall, r callResult) (cost, charge *big.Rat) {
	above := func(value, reserved *big.Rat) *big.Rat {
		if value.Cmp(reserved) <= 0 {
			return new(big.Rat)
		}
		return roundUp(new(big.Rat).Sub(value, reserved))
	}
	return above(r.costRials, call.reservedCost), above(r.chargeRials, call.reservedCharge)
}

// callResultOf estimates the cost from the usage. Where the provider may have done the work
// but said nothing about it, the worst case counts.
func callResultOf(call *aiCall, reply provider.ChatReply, callErr error) callResult {
	r := callResult{status: "succeeded", httpStatus: 200, requestID: reply.RequestID, usage: reply.Usage, chargeRials: new(big.Rat)}
	worst := chatCostUSD(call.model.Price, int64(call.maxInput), 0, int64(call.maxOutput))
	switch failed, ok := errors.AsType[*provider.Error](callErr); {
	case callErr == nil:
	case !ok: // the kill switch is off, or there is no key: nothing was sent
		r.status, r.errorCategory, r.httpStatus, worst = "failed", "unknown", 0, new(big.Rat)
	case failed.Status == 0 && failed.Stage == "": // the request may have arrived, the answer did not
		r.status, r.httpStatus = "unknown_outcome", 0
	default:
		r.status, r.errorCategory, r.httpStatus = "failed", string(failed.Category), failed.Status
		if failed.Category != provider.InvalidResponse {
			worst = new(big.Rat)
		}
	}
	r.costUSD = worst
	if r.usage != nil {
		r.costUSD = chatCostUSD(call.model.Price, int64(r.usage.Input), int64(r.usage.Cached), int64(r.usage.Output))
	}
	r.costRials = new(big.Rat).Mul(r.costUSD, call.rate)
	if r.status == "succeeded" {
		if u := r.usage; u != nil {
			r.chargeRials, _ = call.pricing.charge(r.costRials, aiUse{input: int64(u.Input), cached: int64(u.Cached), output: int64(u.Output)})
		} else {
			r.chargeRials, _ = call.pricing.worstCharge(r.costRials, int64(call.maxInput), int64(call.maxOutput))
		}
	}
	return r
}
