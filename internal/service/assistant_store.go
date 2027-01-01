package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/internal/ai/provider"
)

// turnStore keeps the turns. Its methods return errors made by fail for what the desktop may
// know, and any other error for a problem of this server.
type turnStore interface {
	// start stores a new turn, or returns the one that already has this id.
	start(ctx context.Context, next *newTurn, now time.Time) (turn *storedTurn, created bool, err error)
	// load returns the session's own turn, or nil.
	load(ctx context.Context, session Session, clientTurnID pgtype.UUID, now time.Time) (*storedTurn, error)
	// answer stores the desktop's tool results and marks the turn as running again. false: another request did it first.
	answer(ctx context.Context, turn *storedTurn, sealed []byte, now time.Time) (bool, error)
	// reserve checks everything a paid call needs, reserves its worst case and writes its
	// row, all in one transaction. It fills in the model and the limits of req.
	reserve(ctx context.Context, turn *storedTurn, req *aiRequest, requestID pgtype.UUID, now time.Time) (*aiCall, error)
	// reserveDecision is reserve for a question of the topic filter. nil without an error: the
	// filter is off.
	reserveDecision(ctx context.Context, turn *storedTurn, req *provider.DecisionRequest, requestID pgtype.UUID, now time.Time) (*aiCall, error)
	// settle records how the call ended.
	settle(ctx context.Context, call *aiCall, result callResult, now time.Time) error
	// finish stores the outcome of a step in the turn. false: the turn was cancelled in between.
	finish(ctx context.Context, turn *storedTurn, end *turnEnd, now time.Time) (bool, error)
	// cancel ends a running turn and deletes its content. false: it had already ended.
	cancel(ctx context.Context, turn *storedTurn, now time.Time) (bool, error)
}

// newTurn is a turn that StartTurn wants to store.
type newTurn struct {
	session        Session
	clientTurnID   pgtype.UUID
	conversationID pgtype.UUID
	roleID         string
	catalogVersion uint32
	hasText        bool
	images         int
	hasAudio       bool
	requestMAC     []byte
	seal           func(turnID []byte) ([]byte, error)
}

// storedTurn is a row of ai_turns with its row of ai_turn_states.
type storedTurn struct {
	id, clientTurnID                                          pgtype.UUID
	ownerID, subscriptionID, clinicID, installationID, userID pgtype.UUID
	catalogVersion                                            uint32
	status, failureReason                                     string
	step, providerCalls, toolCalls                            int
	requestMAC                                                []byte
	// "" when the content is gone.
	holds                    string
	sealed                   []byte
	expiresAt, hardExpiresAt time.Time
	// The limit in force, set by reserve.
	maxToolCalls int64
}

// turnEnd is the outcome of a step.
type turnEnd struct {
	status        string // turnCompleted, turnAwaitingTools or turnFailed
	failureReason string
	toolCalls     int
	sealed        []byte
}

// apply changes turn as finish stores it.
func (e *turnEnd) apply(turn *storedTurn, idle time.Duration, now time.Time) {
	turn.status, turn.failureReason, turn.sealed = e.status, e.failureReason, e.sealed
	turn.step++
	turn.toolCalls += e.toolCalls
	life := turnRepeatable
	switch e.status {
	case turnAwaitingTools:
		turn.holds, life = statesWorking, idle
	case turnCompleted:
		turn.holds = statesFinal
	default:
		turn.holds = statesFailed
	}
	turn.expiresAt = earlier(now.Add(life), turn.hardExpiresAt)
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// dbTurnStore is the turnStore of the server. Every time comes from the server's clock,
// except for the 60 minutes after which content is gone whatever that clock says (stored_at).
type dbTurnStore struct {
	d *Deps
}

const turnColumns = `
	t.id, t.client_turn_id, t.owner_user_id, t.subscription_id, t.clinic_id, t.installation_id, t.user_id, t.tool_catalog_version,
	t.status, t.failure_reason, t.step::integer, t.provider_call_count::integer, t.tool_call_count::integer, t.request_hmac,
	coalesce(s.holds, ''), s.sealed, s.expires_at, s.hard_expires_at
	FROM ai_turns t LEFT JOIN ai_turn_states s
		ON s.turn_id = t.id AND s.expires_at > $4 AND s.stored_at > now() - interval '60 minutes'
	WHERE t.installation_id = $1 AND t.user_id = $2 AND t.client_turn_id = $3`

func loadTurn(ctx context.Context, q querier, session Session, clientTurnID pgtype.UUID, now time.Time) (*storedTurn, error) {
	t := new(storedTurn)
	var version int64
	var expires, hard pgtype.Timestamptz
	err := q.QueryRow(ctx, `SELECT`+turnColumns, session.InstallationID, session.UserID, clientTurnID, now).Scan(
		&t.id, &t.clientTurnID, &t.ownerID, &t.subscriptionID, &t.clinicID, &t.installationID, &t.userID, &version,
		&t.status, &t.failureReason, &t.step, &t.providerCalls, &t.toolCalls, &t.requestMAC, &t.holds, &t.sealed, &expires, &hard)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.catalogVersion, t.expiresAt, t.hardExpiresAt = uint32(version), expires.Time, hard.Time
	return t, nil
}

func (s *dbTurnStore) load(ctx context.Context, session Session, clientTurnID pgtype.UUID, now time.Time) (*storedTurn, error) {
	return loadTurn(ctx, s.d.DB, session, clientTurnID, now)
}

func (s *dbTurnStore) start(ctx context.Context, next *newTurn, now time.Time) (*storedTurn, bool, error) {
	var turn *storedTurn
	created := false
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		// One start at a time per installation, so that the limits below hold for starts at the same moment.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, "ai_turn_start:"+next.session.InstallationID.String()); err != nil {
			return err
		}
		var err error
		if turn, err = loadTurn(ctx, tx, next.session, next.clientTurnID, now); err != nil || turn != nil {
			return err
		}
		standing, err := loadAiStanding(ctx, s.d, tx, next.session.ClinicID, now)
		if err != nil {
			return err
		}
		if reason := standing.refusal(); reason != "" {
			return refuse(reason)
		}
		if reason := standing.photoRefusal(next.images); reason != "" {
			return refuse(reason)
		}
		if next.hasAudio {
			if reason := standing.voiceRefusal(); reason != "" {
				return refuse(reason)
			}
		}
		if err := bindConversation(ctx, tx, next, standing, now); err != nil {
			return err
		}
		var lastMinute, open int64
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM ai_turns WHERE user_id = $1 AND created_at > $3::timestamptz - interval '1 minute'),
			       (SELECT count(*) FROM ai_turns WHERE installation_id = $2 AND status IN ('open', 'awaiting_tools'))`,
			next.session.UserID, next.session.InstallationID, now).Scan(&lastMinute, &open); err != nil {
			return err
		}
		if lastMinute >= standing.limits.UserTurnsPerMinute || open >= standing.limits.InstallationOpenTurns {
			return refuse(reasonAiRateLimited)
		}
		if turn, err = insertTurn(ctx, tx, next, standing, now); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return turn, created, nil
}

// bindConversation gives a new conversation to this user and installation, or checks that it is theirs and not over.
func bindConversation(ctx context.Context, tx pgx.Tx, next *newTurn, standing *aiStanding, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO ai_conversations (id, installation_id, user_id, created_at, last_turn_at) VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT (id) DO NOTHING`, next.conversationID, next.session.InstallationID, next.session.UserID, now); err != nil {
		return err
	}
	var own bool
	var createdAt, lastTurnAt time.Time
	if err := tx.QueryRow(ctx, `
		SELECT installation_id = $2 AND user_id = $3, created_at, last_turn_at FROM ai_conversations WHERE id = $1 FOR UPDATE`,
		next.conversationID, next.session.InstallationID, next.session.UserID).Scan(&own, &createdAt, &lastTurnAt); err != nil {
		return err
	}
	if !own {
		return refuse(reasonAiConversationMismatch)
	}
	if now.Sub(lastTurnAt) > standing.conversationIdle || now.Sub(createdAt) > standing.conversationMax {
		return refuse(reasonAiConversationExpired)
	}
	_, err := tx.Exec(ctx, `UPDATE ai_conversations SET last_turn_at = greatest(last_turn_at, $2) WHERE id = $1`, next.conversationID, now)
	return err
}

func insertTurn(ctx context.Context, tx pgx.Tx, next *newTurn, standing *aiStanding, now time.Time) (*storedTurn, error) {
	session := next.session
	t := &storedTurn{
		clientTurnID: next.clientTurnID, ownerID: standing.ownerID, subscriptionID: standing.subscriptionID, clinicID: session.ClinicID,
		installationID: session.InstallationID, userID: session.UserID, catalogVersion: next.catalogVersion, status: turnOpen,
		requestMAC: next.requestMAC, holds: statesWorking,
		expiresAt: now.Add(standing.stateIdle), hardExpiresAt: now.Add(standing.stateMax),
	}
	// The names as they are now: reports must stay readable after someone is deleted.
	if err := tx.QueryRow(ctx, `
		INSERT INTO ai_turns (client_turn_id, conversation_id, owner_user_id, subscription_id, clinic_id, installation_id, user_id,
			owner_name, clinic_name, installation_name, user_name, client_role_id, user_is_owner, user_is_clinic_admin, user_is_doctor,
			request_hmac, tool_catalog_version, has_text, audio_count, image_count, created_at, updated_at)
		SELECT $1::uuid, $2::uuid, o.id, $4::uuid, c.id, i.id, u.id, left(o.full_name, 255), left(c.name, 255), left(i.hostname, 255), left(u.full_name, 255),
			$8::text, $9::boolean, $10::boolean, u.is_doctor, $11::bytea, $12::bigint, $13::boolean, $15::boolean::integer, $16::smallint, $14::timestamptz, $14::timestamptz
		FROM users o, clinics c, installations i, users u
		WHERE o.id = $3 AND c.id = $5 AND i.id = $6 AND u.id = $7
		RETURNING id`,
		next.clientTurnID, next.conversationID, t.ownerID, t.subscriptionID, t.clinicID, t.installationID, t.userID,
		next.roleID, session.IsOwner, session.IsAdmin, next.requestMAC, int64(next.catalogVersion), next.hasText, now, next.hasAudio, next.images).Scan(&t.id); err != nil {
		return nil, err
	}
	var err error
	if t.sealed, err = next.seal(uuidBytes(t.id)); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO ai_turn_states (turn_id, holds, sealed, step, expires_at, hard_expires_at, updated_at)
		VALUES ($1, 'working', $2, 0, $3, $4, $5)`, t.id, t.sealed, t.expiresAt, t.hardExpiresAt, now)
	return t, err
}

func (s *dbTurnStore) answer(ctx context.Context, turn *storedTurn, sealed []byte, now time.Time) (bool, error) {
	taken := false
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE ai_turns SET status = 'open', updated_at = $3 WHERE id = $1 AND status = 'awaiting_tools' AND step = $2`, turn.id, turn.step, now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if tag, err = tx.Exec(ctx, `
			UPDATE ai_turn_states SET sealed = $2, updated_at = $3,
				expires_at = least($3::timestamptz + (SELECT turn_state_idle_ttl FROM ai_settings), hard_expires_at)
			WHERE turn_id = $1 AND holds = 'working'`, turn.id, sealed, now); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("a running turn without its content")
		}
		taken = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if taken {
		turn.status, turn.sealed = turnOpen, sealed
	}
	return taken, nil
}

// aiRouting is ai_provider_calls.routing: why this model was used.
type aiRouting struct {
	Stage            string `json:"stage"` // "rules"; "decision_engine" once a model chooses the model
	Reason           string `json:"reason"`
	FallbackUsed     bool   `json:"fallback_used"`
	Candidates       int    `json:"candidates"`
	MaxInputTokens   int    `json:"max_input_tokens"`
	EstimatedCostUSD string `json:"estimated_cost_usd"`
}

func (s *dbTurnStore) reserve(ctx context.Context, turn *storedTurn, req *aiRequest, requestID pgtype.UUID, now time.Time) (*aiCall, error) {
	taskName, task := req.task(), aiTask(req.task())
	var call *aiCall
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		standing, err := loadAiStanding(ctx, s.d, tx, turn.clinicID, now)
		if err != nil {
			return err
		}
		usable, err := loadUsableAiModels(ctx, tx, s.d)
		if err != nil {
			return err
		}
		route, fixedListed, err := loadAiRoute(ctx, tx, taskName)
		if err != nil {
			return err
		}
		models := eligibleAiModels(usable, task)
		var reason string
		if call, reason = planCall(standing, turn, models, route, fixedListed, req); reason != "" {
			return refuse(reason)
		}
		turn.maxToolCalls = standing.limits.TurnMaxToolCalls
		call.requestID = requestID

		// The balance decides, and the daily cap if there is one, also between calls at the same moment.
		// Always in this order: owner's month, balance, day.
		month, day := billingMonth(now), billingDay(now)
		cost, charge := call.reservedCost.FloatString(6), call.reservedCharge.FloatString(6)
		if _, err := tx.Exec(ctx, `
			INSERT INTO ai_owner_month_spend (owner_user_id, period_start, updated_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			standing.ownerID, month, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ai_owner_month_spend SET reserved_charge_rials = reserved_charge_rials + $3::numeric, calls = calls + 1, updated_at = $4
			WHERE owner_user_id = $1 AND period_start = $2`, standing.ownerID, month, charge, now); err != nil {
			return err
		}
		paidBy, err := reserveAiBalance(ctx, tx, standing.ownerID, turn.clinicID, charge, now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ai_daily_spend (day, updated_at) VALUES ($1::date, $2) ON CONFLICT DO NOTHING`, day, now); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE ai_daily_spend SET reserved_cost_rials = reserved_cost_rials + $2::numeric, calls = calls + 1, updated_at = $4
			WHERE day = $1::date AND ($3::bigint IS NULL OR cost_rials + reserved_cost_rials + $2::numeric <= $3)`,
			day, cost, standing.limits.DailyCostCapRials, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(reasonAiDailyCapReached)
		}
		// Not for a turn that was cancelled in between.
		if tag, err = tx.Exec(ctx, `
			UPDATE ai_turns SET provider_call_count = provider_call_count + 1, updated_at = $3
			WHERE id = $1 AND status = 'open' AND provider_call_count < $2`, turn.id, standing.limits.TurnMaxProviderCalls, now); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(reasonAiTurnLimit)
		}
		routing, err := json.Marshal(aiRouting{Stage: "rules", Reason: call.routedBy, FallbackUsed: call.routedBy == routedFallbackForUnused || call.routedBy == routedAfterFailure, Candidates: len(models), MaxInputTokens: call.maxInput,
			EstimatedCostUSD: new(big.Rat).Quo(call.reservedCost, call.rate).FloatString(12)})
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			INSERT INTO ai_provider_calls (turn_id, attempt_no, owner_user_id, subscription_id, clinic_id, installation_id, user_id,
				provider_key, model_id, task_type, operation, routing, client_request_id, max_output_tokens,
				model_price_id, admin_rate_id, pricing_version_id, reserved_cost_rials, reserved_charge_rials, created_at, input_audio_ms, image_count, balance_clinic_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $20, $11, $12, $13,
				(SELECT id FROM ai_model_prices WHERE model_id = $9 AND valid_from = $14), $15, $16, $17::numeric, $18::numeric, $19, $21, nullif($22::smallint, 0), $23)
			RETURNING id`,
			turn.id, turn.providerCalls+1, turn.ownerID, turn.subscriptionID, turn.clinicID, turn.installationID, turn.userID,
			call.providerKey, call.model.id, taskName, routing, requestID, call.maxOutput,
			call.model.pricedAt, standing.rateID, standing.pricingID, cost, charge, now, req.operation(), req.inputMilliseconds(), req.images(), paidBy).Scan(&call.id)
	})
	if err != nil {
		return nil, err
	}
	turn.providerCalls++
	return call, nil
}

// First look for the exact cost of a call this long after it: AvalAI needs some time to list it.
const exactCostDelay = 45 * time.Second

func (s *dbTurnStore) settle(ctx context.Context, call *aiCall, r callResult, now time.Time) error {
	costStatus := "estimated"
	// The exact cost can be asked for. Not for a request that the provider refused: there is
	// most likely none, and a month with a cost still open cannot be closed.
	lookUp := r.requestID != "" && (r.status != "failed" || r.costRials.Sign() > 0)
	if lookUp {
		costStatus = "pending"
	}
	var input, cached, output, reasoning, total *int32
	if u := r.usage; u != nil {
		input, cached, output, reasoning, total = &u.Input, &u.Cached, &u.Output, &u.Reasoning, &u.Total
	}
	return pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE ai_provider_calls SET status = $2, error_category = nullif($3, ''), http_status = nullif($4::integer, 0), provider_request_id = nullif($5, ''),
				input_tokens = $6, cached_input_tokens = $7, output_tokens = $8, reasoning_tokens = $9, total_tokens = $10, latency_ms = $11,
				est_cost_usd = $12::numeric, est_cost_rials = $13::numeric, cost_status = $14, cost_rials = $13::numeric, charge_rials = $15::numeric,
				rials_per_usd = $16::numeric, rate_source = 'admin', completed_at = $17, audio_ms = $18
			WHERE id = $1 AND status = 'in_flight'`,
			call.id, r.status, r.errorCategory, r.httpStatus, r.requestID, input, cached, output, reasoning, total, r.latency.Milliseconds(),
			r.costUSD.FloatString(12), r.costRials.FloatString(6), costStatus, r.chargeRials.FloatString(6), call.rate.FloatString(6), now, r.audioMillis)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if r.costRials.Cmp(call.reservedCost) > 0 || r.chargeRials.Cmp(call.reservedCharge) > 0 {
			slog.Error("AI call cost more than its worst case", "call", call.id, "model", call.model.Key)
		}
		// From here on what it cost counts, not its worst case.
		if _, err := billCall(ctx, tx, call.id, now); err != nil {
			return err
		}
		if !lookUp {
			return nil
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO ai_cost_queue (provider_call_id, provider_key, provider_request_id, next_attempt_at, created_at)
			VALUES ($1, $2, $3, $4, $5)`, call.id, call.providerKey, r.requestID, now.Add(exactCostDelay), now)
		return err
	})
}

func (s *dbTurnStore) finish(ctx context.Context, turn *storedTurn, end *turnEnd, now time.Time) (bool, error) {
	next := *turn
	stored := false
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		var idleSeconds int64
		if err := tx.QueryRow(ctx, `SELECT extract(epoch FROM turn_state_idle_ttl)::bigint FROM ai_settings`).Scan(&idleSeconds); err != nil {
			return err
		}
		end.apply(&next, time.Duration(idleSeconds)*time.Second, now)
		tag, err := tx.Exec(ctx, `
			UPDATE ai_turns SET status = $2, step = $3, tool_call_count = $4, failure_reason = $5, updated_at = $6,
				completed_at = CASE WHEN $2 = 'awaiting_tools' THEN NULL ELSE $6::timestamptz END
			WHERE id = $1 AND status = 'open'`, turn.id, next.status, next.step, next.toolCalls, next.failureReason, now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if tag, err = tx.Exec(ctx, `
			UPDATE ai_turn_states SET holds = $2, sealed = $3, step = $4, expires_at = $5, updated_at = $6 WHERE turn_id = $1 AND holds = 'working'`,
			turn.id, next.holds, next.sealed, next.step, next.expiresAt, now); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("a running turn without its content")
		}
		stored = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if stored {
		*turn = next
	}
	return stored, nil
}

func (s *dbTurnStore) cancel(ctx context.Context, turn *storedTurn, now time.Time) (bool, error) {
	cancelled := false
	err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE ai_turns SET status = 'cancelled', updated_at = $2, completed_at = $2
			WHERE id = $1 AND status IN ('open', 'awaiting_tools')`, turn.id, now)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		cancelled = true
		_, err = tx.Exec(ctx, `DELETE FROM ai_turn_states WHERE turn_id = $1`, turn.id)
		return err
	})
	return cancelled && err == nil, err
}

var _ turnStore = (*dbTurnStore)(nil)
