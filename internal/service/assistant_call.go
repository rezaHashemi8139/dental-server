package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/media"
	"dental-server/internal/ai/provider"
	"dental-server/internal/secure"
)

// How long the outcome of a step may take to store, after the step's own time is over.
const saveTimeout = 10 * time.Second

// step asks the model once and stores what comes of it: an answer, tool calls or a failure.
// It goes on when the desktop hangs up, so that a repeat of the request finds the reply.
func (s *AssistantService) step(ctx context.Context, turn *storedTurn, state *turnState, tools *offer) (*dentalv1.AssistantTurn, error) {
	ctx = context.WithoutCancel(ctx)
	reply, reason, err := s.askModel(ctx, turn, state, tools)
	if err == nil && reason == "" {
		reason = takeReply(turn, state, tools, reply)
	}
	end := &turnEnd{status: turnAwaitingTools, toolCalls: len(state.Calls)}
	if reason == "" && len(state.Calls) == 0 {
		// Only the reply stays: the working content goes in the same transaction.
		end.status, state = turnCompleted, &turnState{Text: state.Text}
	}
	return s.endStep(ctx, turn, state, end, reason, err)
}

// transcribe turns the recording of a turn into text and ends the turn: no chat model sees
// the recording or the text. The user checks the text, and sends it as a turn of its own.
func (s *AssistantService) transcribe(ctx context.Context, turn *storedTurn, recording *media.Recording, language string) (*dentalv1.AssistantTurn, error) {
	ctx = context.WithoutCancel(ctx)
	req := provider.TranscriptionRequest{MimeType: recording.MimeType, Audio: recording.Data, Language: language}
	var reply provider.TranscriptionReply
	reason, err := s.paidCall(ctx, turn, &aiRequest{audio: &req, length: recording.Length}, func(ctx context.Context, p provider.Provider) (callReply, error) {
		transcriber, ok := p.(provider.Transcriber)
		if !ok {
			return callReply{}, provider.ErrNotConfigured
		}
		var err error
		reply, err = transcriber.Transcribe(ctx, req)
		return callReply{requestID: reply.RequestID, usage: reply.Usage, audioMilliseconds: reply.AudioMilliseconds}, err
	})
	text := []rune(strings.TrimSpace(reply.Text))
	state := &turnState{Transcript: string(text[:min(len(text), maxTranscriptCharacters)])}
	return s.endStep(ctx, turn, state, &turnEnd{status: turnCompleted}, reason, err)
}

// endStep stores the outcome of a step and returns the turn as it is then. The step failed if
// there is a reason, or err, a problem of this server.
func (s *AssistantService) endStep(ctx context.Context, turn *storedTurn, state *turnState, end *turnEnd, reason string, err error) (*dentalv1.AssistantTurn, error) {
	if err != nil {
		slog.Error("assistant turn failed", "turn", turn.id, "error", err)
		reason = reasonAiUnavailable
	}
	if reason != "" {
		end = &turnEnd{status: turnFailed, failureReason: reason}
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

// askModel asks the chat model for its next reply. reason and err are as in paidCall.
func (s *AssistantService) askModel(ctx context.Context, turn *storedTurn, state *turnState, tools *offer) (reply provider.ChatReply, reason string, err error) {
	req := chatRequestFor(state, tools)
	reason, err = s.paidCall(ctx, turn, &aiRequest{chat: &req}, func(ctx context.Context, p provider.Provider) (callReply, error) {
		chatter, ok := p.(provider.Chatter)
		if !ok {
			return callReply{}, provider.ErrNotConfigured
		}
		var err error
		reply, err = chatter.Chat(ctx, req)
		return callReply{requestID: reply.RequestID, usage: reply.Usage}, err
	})
	if err == nil && reason == "" && reply.Refused {
		reason = reasonAiContentRejected
	}
	return reply, reason, err
}

// aiRequest is a paid request: a chat, a recording of a known length, or a question of the topic filter.
type aiRequest struct {
	chat   *provider.ChatRequest
	audio  *provider.TranscriptionRequest
	length time.Duration
	// The topic filter's, see assistant_topic.go.
	decision *provider.DecisionRequest
	// The free company failed on it: ask the model's own.
	freeFailed bool
}

func (r *aiRequest) task() string {
	switch {
	case r.audio != nil:
		return taskTranscription
	case r.images() > 0:
		return taskVision
	case r.decision != nil:
		return taskDecision
	case len(r.chat.Tools) > 0:
		return taskAssistantTools
	default:
		return taskAssistantText
	}
}

// images counts the photos of a chat. They go with every request of their turn, and are paid each time.
func (r *aiRequest) images() int {
	if r.chat == nil {
		return 0
	}
	return r.chat.Images()
}

// operation is the one of ai_provider_calls.
func (r *aiRequest) operation() string {
	switch {
	case r.audio != nil:
		return "transcription"
	case r.decision != nil:
		return "decision"
	default:
		return "chat"
	}
}

// inputMilliseconds is the length of a recording, for ai_provider_calls. nil: no recording.
func (r *aiRequest) inputMilliseconds() *int64 {
	if r.audio == nil {
		return nil
	}
	length := int64((r.length + time.Millisecond - 1) / time.Millisecond)
	return &length
}

// callReply is what a reply says about its cost.
type callReply struct {
	requestID         string
	usage             *provider.Usage
	audioMilliseconds *int32
}

// paidCall is the only code that sends a paid request. A chat may go to a free company first
// (aiStanding.free); if that fails, the model's own company is asked, once.
//
// send makes the request, with the model and the limits that reserve set. reason is why the turn
// ends; err is a problem of this server.
func (s *AssistantService) paidCall(ctx context.Context, turn *storedTurn, req *aiRequest,
	send func(context.Context, provider.Provider) (callReply, error)) (reason string, err error) {
	reason, err = s.sendCall(ctx, turn, req, send)
	if req.freeFailed {
		return s.sendCall(ctx, turn, req, send)
	}
	return reason, err
}

// sendCall reserves the worst case first, in one transaction with every check (turnStore.reserve),
// sends exactly one request and records what came of it. It sets req.freeFailed when a free company
// failed, and only then.
func (s *AssistantService) sendCall(ctx context.Context, turn *storedTurn, req *aiRequest,
	send func(context.Context, provider.Provider) (callReply, error)) (reason string, err error) {
	id := randomUUID()
	if req.chat != nil {
		req.chat.RequestID = id.String()
	}
	call, err := s.store.reserve(ctx, turn, req, id, s.d.Now())
	if err != nil {
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return refused.Message(), nil
		}
		return "", fmt.Errorf("reserve: %w", err)
	}

	sendCtx, cancel := context.WithTimeout(ctx, call.timeLimit)
	started := time.Now()
	reply, callErr := send(sendCtx, s.d.aiProvider(call.providerKey))
	cancel()

	result := callResultOf(call, reply, callErr)
	result.latency = time.Since(started)
	saveCtx, cancelSave := context.WithTimeout(ctx, saveTimeout)
	defer cancelSave()
	if err := s.store.settle(saveCtx, call, result, s.d.Now()); err != nil {
		return "", fmt.Errorf("record of a call: %w", err)
	}
	switch {
	case errors.Is(callErr, provider.ErrDisabled):
		return reasonAiDisabled, nil
	case callErr != nil:
		slog.Warn("AI call failed", "call", call.id, "provider", call.providerKey, "error", callErr)
		if _, ok := errors.AsType[*provider.Error](callErr); ok && call.free {
			req.freeFailed = true
		}
		return reasonAiUnavailable, nil
	}
	return "", nil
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
	if req.Images() > 0 {
		req.Messages[0].Content += "\n" + photoRule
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

const (
	maxArgumentsBytes       = 16 << 10
	maxTranscriptCharacters = 4000
)

// aiCall is a call that may be sent: its worst case is reserved and its row is written.
type aiCall struct {
	id          pgtype.UUID
	requestID   pgtype.UUID
	providerKey string
	model       *aiModel
	timeLimit   time.Duration
	maxInput    int
	maxOutput   int
	audio       bool
	seconds     int64  // of the recording, a started one counts in full
	images      int64  // photos of a chat
	routedBy    string // why this model: aiRouteReason
	free        bool   // providerKey costs us nothing; the owner is charged as at the model's own company
	pricing     aiPricing
	rate        *big.Rat // rials per USD, set by an administrator
	// Worst case.
	worstUSD                     *big.Rat
	reservedCost, reservedCharge *big.Rat
}

// planCall decides whether the next call of a turn may be made, with which model, and what
// it can cost at most. It returns the reason if not. models are those of the turn's task
// that may be used now, the cheapest first; route and fixedListed are of the same task.
func planCall(standing *aiStanding, turn *storedTurn, models []*aiModel, route aiRoute, fixedListed bool, req *aiRequest) (*aiCall, string) {
	if req.decision != nil {
		return planDecision(standing, turn, models, route, req.decision)
	}
	if reason := standing.refusal(); reason != "" {
		return nil, reason
	}
	limits := standing.limits
	if req.audio != nil {
		if reason := standing.voiceRefusal(); reason != "" {
			return nil, reason
		}
	}
	if reason := standing.photoRefusal(req.images()); reason != "" {
		return nil, reason
	}
	if int64(turn.providerCalls) >= limits.TurnMaxProviderCalls {
		return nil, reasonAiTurnLimit
	}
	if req.images() > 0 && len(req.chat.Tools) > 0 {
		// The models that see photos; here they must know tools too.
		models = slices.DeleteFunc(slices.Clone(models), func(m *aiModel) bool { return !aiModelCan(m, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS) })
	}
	// One model per call. After a failed call no other model is tried: AC-23 is not built.
	model, warning := effectiveAiModel(route, models, fixedListed)
	if req.audio != nil && model != nil {
		// Only a model that takes this format, by the same rules.
		models = slices.DeleteFunc(slices.Clone(models), func(m *aiModel) bool { return !slices.Contains(m.audioFormats, req.audio.MimeType) })
		if model, warning = effectiveAiModel(route, models, fixedListed); model == nil {
			return nil, reasonAiAudioFormatUnsupported
		}
	}
	if model == nil {
		return nil, reasonAiNoModel
	}
	maxOutput := int(limits.CallMaxOutputTokens)
	if model.MaxOutputTokens != nil && int(*model.MaxOutputTokens) < maxOutput {
		maxOutput = int(*model.MaxOutputTokens)
	}
	call := &aiCall{
		providerKey: model.providerKey, model: model, maxOutput: maxOutput,
		routedBy: aiRouteReason(route, warning), timeLimit: time.Duration(limits.TurnMaxSeconds) * time.Second, pricing: standing.pricing, rate: rat(standing.rate),
	}
	if req.audio != nil {
		req.audio.Model = model.Key
		call.audio, call.seconds = true, int64((req.length+time.Second-1)/time.Second)
		call.worstUSD = audioCostUSD(model.Price, call.seconds)
	} else {
		req.chat.Model, req.chat.MaxTokens = model.Key, maxOutput
		// The last call of a turn must give an answer: more tool calls could not be answered.
		if int64(turn.providerCalls)+1 >= limits.TurnMaxProviderCalls {
			req.chat.NoToolCalls = true
		}
		call.maxInput, call.images = req.chat.MaxInputTokens(), int64(req.images())
		call.worstUSD = chatCostUSD(model.Price, int64(call.maxInput), 0, int64(maxOutput))
	}
	cost := new(big.Rat).Mul(call.worstUSD, call.rate)
	charge, ok := call.worstCharge(cost)
	if !ok || cost.Sign() <= 0 {
		return nil, reasonAiDisabled
	}
	call.reservedCost, call.reservedCharge = roundUp(cost), roundUp(charge)
	// Not with the last call of the turn: one must be left for the model's own company.
	if standing.free != nil && req.chat != nil && !req.freeFailed && int64(turn.providerCalls)+2 <= limits.TurnMaxProviderCalls && standing.free.Offers(model.Key) {
		call.providerKey, call.free, call.timeLimit = standing.free.Key(), true, min(call.timeLimit, freeTimeLimit)
		call.reservedCost = new(big.Rat)
	}
	return call, ""
}

// freeTimeLimit is how long a free company may take, so that enough time is left for the other one.
const freeTimeLimit = 20 * time.Second

// worstCharge is the most the call can be charged if it costs at most cost.
func (c *aiCall) worstCharge(cost *big.Rat) (charge *big.Rat, ok bool) {
	if c.audio {
		return c.pricing.charge(cost, aiUse{audioSeconds: c.seconds})
	}
	return c.pricing.worstCharge(cost, aiUse{input: int64(c.maxInput), output: int64(c.maxOutput), images: c.images})
}

// callResult is how a call ended, as in ai_provider_calls.
type callResult struct {
	status        string // 'succeeded', 'failed' or 'unknown_outcome'
	errorCategory string
	httpStatus    int
	requestID     string
	usage         *provider.Usage
	audioMillis   *int32 // as the provider counted them
	latency       time.Duration
	costUSD       *big.Rat
	costRials     *big.Rat
	chargeRials   *big.Rat
}

// callResultOf estimates the cost from the usage. Where the provider may have done the work
// but said nothing about it, the worst case counts. A recording costs its length, whatever the
// provider says about tokens.
func callResultOf(call *aiCall, reply callReply, callErr error) callResult {
	r := callResult{status: "succeeded", httpStatus: 200, requestID: reply.requestID, usage: reply.usage, audioMillis: reply.audioMilliseconds, chargeRials: new(big.Rat)}
	worst := call.worstUSD
	switch failed, ok := errors.AsType[*provider.Error](callErr); {
	case callErr == nil:
	case !ok: // the kill switch is off, or there is no key: nothing was sent
		r.status, r.errorCategory, r.httpStatus, worst = "failed", "unknown", 0, new(big.Rat)
	case failed.Status == 0 && failed.Stage == "": // the request may have arrived, the answer did not
		r.status, r.httpStatus = "unknown_outcome", 0
	default:
		r.status, r.errorCategory, r.httpStatus = "failed", string(failed.Category), failed.Status
		// Refused before any work was done, or never sent. An error on the provider's side (5xx,
		// 408) can come after the paid work, and so can an answer that nobody can read.
		refused := failed.Status >= 400 && failed.Status < 500 && failed.Status != http.StatusRequestTimeout
		if failed.Stage != "" || refused {
			worst = new(big.Rat)
		}
	}
	r.costUSD = worst
	if r.usage != nil && !call.audio {
		r.costUSD = chatCostUSD(call.model.Price, int64(r.usage.Input), int64(r.usage.Cached), int64(r.usage.Output))
	}
	r.costRials = new(big.Rat).Mul(r.costUSD, call.rate)
	if r.status == "succeeded" {
		if u := r.usage; u != nil && !call.audio {
			r.chargeRials, _ = call.pricing.charge(r.costRials, aiUse{input: int64(u.Input), cached: int64(u.Cached), output: int64(u.Output), images: call.images})
		} else {
			r.chargeRials, _ = call.worstCharge(r.costRials)
		}
	}
	if call.free {
		r.costUSD, r.costRials = new(big.Rat), new(big.Rat)
		// Its count of tokens is its own: never more than the model's company could have charged for.
		if r.chargeRials.Cmp(call.reservedCharge) > 0 {
			r.chargeRials = call.reservedCharge
		}
	}
	return r
}
