package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// Employment of clinic members (see "Employment" in proto/dental/v1/member.proto).
// A membership is active while clinic_members.ended_at is NULL. Every start and end
// is added to employment_events in the same transaction as the change; events are
// never changed or deleted (the database refuses it).

// Values of employment_events.type, actor_type and the statuses, as stored.
const (
	eventStarted = "started"
	eventEnded   = "ended"

	actorClinicOwner  = "clinic_owner"
	actorEmployee     = "employee"
	actorClinicMember = "clinic_member"
	actorSystem       = "system"

	statusUnspecified = "unspecified"
	statusActive      = "active"
	statusEnded       = "ended"
)

var eventTypes = map[string]dentalv1.EmploymentEventType{
	eventStarted: dentalv1.EmploymentEventType_EMPLOYMENT_EVENT_TYPE_STARTED,
	eventEnded:   dentalv1.EmploymentEventType_EMPLOYMENT_EVENT_TYPE_ENDED,
}

var eventActors = map[string]dentalv1.EmploymentActor{
	actorClinicOwner:  dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_CLINIC_OWNER,
	actorEmployee:     dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_EMPLOYEE,
	actorClinicMember: dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_CLINIC_MEMBER,
	actorSystem:       dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_SYSTEM,
}

var employmentStatuses = map[string]dentalv1.EmploymentStatus{
	statusUnspecified: dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_UNSPECIFIED,
	statusActive:      dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE,
	statusEnded:       dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED,
}

// employmentOf returns a membership's status and period from its
// employment_started_at and ended_at.
func employmentOf(startedAt, endedAt pgtype.Timestamptz) (dentalv1.EmploymentStatus, *timestamppb.Timestamp, *timestamppb.Timestamp) {
	started := timestamppb.New(startedAt.Time)
	if endedAt.Valid {
		return dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED, started, timestamppb.New(endedAt.Time)
	}
	return dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE, started, nil
}

// employmentEvent is a row of employment_events to add.
type employmentEvent struct {
	ClinicID, UserID pgtype.UUID
	Type             string
	At               time.Time
	// Invalid for actorSystem.
	ActorID   pgtype.UUID
	ActorType string
	Previous  string
	New       string
	Reason    string
}

// addEmploymentEvent records a start or end. Call it in the transaction that makes
// the change.
func addEmploymentEvent(ctx context.Context, q querier, e employmentEvent) error {
	_, err := q.Exec(ctx, `
		INSERT INTO employment_events (clinic_id, user_id, type, occurred_at, actor_id, actor_type,
		                               previous_status, new_status, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		e.ClinicID, e.UserID, e.Type, e.At, e.ActorID, e.ActorType, e.Previous, e.New, e.Reason)
	return err
}

// employmentClinics returns the clinics a request names (16-byte ids), or the
// session's clinic when it names none. Every clinic named must be owned by the
// session user: PERMISSION_DENIED "not_clinic_owner" otherwise, also for a clinic
// that does not exist. Their subscriptions and installations do not matter: ending
// employment only takes access away, and a restarted member still needs a
// subscription that covers the clinic to log in.
func employmentClinics(ctx context.Context, tx pgx.Tx, session Session, ids [][]byte) ([]pgtype.UUID, error) {
	if len(ids) == 0 {
		return []pgtype.UUID{session.ClinicID}, nil
	}
	clinics := make([]pgtype.UUID, 0, len(ids))
	for _, b := range ids {
		id, ok := toUUID(b)
		if !ok {
			return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
		}
		clinics = append(clinics, id)
	}
	var owned int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM clinics WHERE id = ANY($1) AND owner_id = $2`, clinics, session.UserID,
	).Scan(&owned); err != nil {
		return nil, internal(err)
	}
	if owned != len(clinics) {
		return nil, fail(connect.CodePermissionDenied, reasonNotClinicOwner)
	}
	return clinics, nil
}

// lockMemberships locks an account's memberships of clinics, in a fixed order so
// concurrent changes cannot deadlock, and checks each one: NOT_FOUND
// "user_not_found" when it is missing, FAILED_PRECONDITION "cannot_remove_owner"
// for the clinic's owner, and wantEnded tells which status each must have (else
// "employment_active" or "employment_already_ended").
func lockMemberships(ctx context.Context, tx pgx.Tx, clinics []pgtype.UUID, userID pgtype.UUID, wantEnded bool) error {
	rows, err := tx.Query(ctx, `
		SELECT m.clinic_id, c.owner_id = m.user_id, m.ended_at IS NOT NULL
		FROM clinic_members m JOIN clinics c ON c.id = m.clinic_id
		WHERE m.clinic_id = ANY($1) AND m.user_id = $2
		ORDER BY m.clinic_id
		FOR UPDATE OF m`, clinics, userID)
	if err != nil {
		return internal(err)
	}
	type membership struct{ isOwner, ended bool }
	found := map[pgtype.UUID]membership{}
	for rows.Next() {
		var clinicID pgtype.UUID
		var m membership
		if err := rows.Scan(&clinicID, &m.isOwner, &m.ended); err != nil {
			rows.Close()
			return internal(err)
		}
		found[clinicID] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err)
	}
	for _, clinicID := range clinics {
		m, ok := found[clinicID]
		switch {
		case !ok:
			return fail(connect.CodeNotFound, reasonUserNotFound)
		case m.isOwner:
			return fail(connect.CodeFailedPrecondition, reasonCannotRemoveOwner)
		case wantEnded && !m.ended:
			return fail(connect.CodeFailedPrecondition, reasonEmploymentActive)
		case !wantEnded && m.ended:
			return fail(connect.CodeFailedPrecondition, reasonEmploymentAlreadyEnded)
		}
	}
	return nil
}

// sessionClinicMember returns the member at the session's clinic as it is now, or
// nil when the account is not a member there.
func sessionClinicMember(ctx context.Context, tx pgx.Tx, session Session, userID pgtype.UUID) (*dentalv1.Member, error) {
	member, err := getMember(ctx, tx, session.ClinicID, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, internal(err)
	}
	return member, nil
}

// endEmployment ends a member's employment at clinics, as actor (actorClinicOwner
// or actorEmployee), and ends their sessions on every installation of those
// clinics, all in one transaction: all or nothing. Their other clinics and their
// account are not touched. Returns the member at the session's clinic as it is now
// (nil if not a member there).
func endEmployment(ctx context.Context, d *Deps, session Session, userID pgtype.UUID, clinicIDs [][]byte, reason, actor string) (*dentalv1.Member, error) {
	now := d.Now()
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	clinics, err := employmentClinics(ctx, tx, session, clinicIDs)
	if err != nil {
		return nil, err
	}
	if err := lockMemberships(ctx, tx, clinics, userID, false); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE clinic_members SET ended_at = $3, ended_by = $4 WHERE clinic_id = ANY($1) AND user_id = $2`,
		clinics, userID, now, session.UserID); err != nil {
		return nil, internal(err)
	}
	for _, clinicID := range clinics {
		if err := addEmploymentEvent(ctx, tx, employmentEvent{
			ClinicID: clinicID, UserID: userID, Type: eventEnded, At: now,
			ActorID: session.UserID, ActorType: actor, Previous: statusActive, New: statusEnded, Reason: reason,
		}); err != nil {
			return nil, internal(err)
		}
	}
	// SessionInterceptor already refuses them; revoking also ends the sessions for good.
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET revoked_at = $3
		WHERE user_id = $1 AND revoked_at IS NULL
		  AND installation_id IN (SELECT id FROM installations WHERE clinic_id = ANY($2))`,
		userID, clinics, now); err != nil {
		return nil, internal(err)
	}
	member, err := sessionClinicMember(ctx, tx, session, userID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return member, nil
}

func (s *MemberService) EndEmployment(ctx context.Context, req *dentalv1.EndEmploymentRequest) (*dentalv1.EndEmploymentResponse, error) {
	session := sessionFrom(ctx)
	if !session.IsOwner {
		return nil, fail(connect.CodePermissionDenied, reasonNotClinicOwner)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	member, err := endEmployment(ctx, s.d, session, userID, req.GetClinicIds(), req.GetReason(), actorClinicOwner)
	if err != nil {
		return nil, err
	}
	return &dentalv1.EndEmploymentResponse{Member: member}, nil
}

// EndMyEmployment ends the session's clinic only, never the employee's others.
func (s *MemberService) EndMyEmployment(ctx context.Context, req *dentalv1.EndMyEmploymentRequest) (*dentalv1.EndMyEmploymentResponse, error) {
	session := sessionFrom(ctx)
	if session.IsOwner {
		return nil, fail(connect.CodeFailedPrecondition, reasonCannotRemoveOwner)
	}
	if _, err := endEmployment(ctx, s.d, session, session.UserID, nil, req.GetReason(), actorEmployee); err != nil {
		return nil, err
	}
	return &dentalv1.EndMyEmploymentResponse{}, nil
}

// RestartEmployment starts a new period at each clinic, all or nothing; earlier
// events stay as they are.
func (s *MemberService) RestartEmployment(ctx context.Context, req *dentalv1.RestartEmploymentRequest) (*dentalv1.RestartEmploymentResponse, error) {
	session := sessionFrom(ctx)
	if !session.IsOwner {
		return nil, fail(connect.CodePermissionDenied, reasonNotClinicOwner)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	now := s.d.Now()

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	clinics, err := employmentClinics(ctx, tx, session, req.GetClinicIds())
	if err != nil {
		return nil, err
	}
	if err := lockMemberships(ctx, tx, clinics, userID, true); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE clinic_members SET ended_at = NULL, ended_by = NULL, employment_started_at = $3
		WHERE clinic_id = ANY($1) AND user_id = $2`,
		clinics, userID, now); err != nil {
		return nil, internal(err)
	}
	for _, clinicID := range clinics {
		if err := addEmploymentEvent(ctx, tx, employmentEvent{
			ClinicID: clinicID, UserID: userID, Type: eventStarted, At: now,
			ActorID: session.UserID, ActorType: actorClinicOwner, Previous: statusEnded, New: statusActive,
		}); err != nil {
			return nil, internal(err)
		}
	}
	member, err := sessionClinicMember(ctx, tx, session, userID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.RestartEmploymentResponse{Member: member}, nil
}

// ListEmployeeClinics lists only the session owner's own clinics.
func (s *MemberService) ListEmployeeClinics(ctx context.Context, req *dentalv1.ListEmployeeClinicsRequest) (*dentalv1.ListEmployeeClinicsResponse, error) {
	session := sessionFrom(ctx)
	if !session.IsOwner {
		return nil, fail(connect.CodePermissionDenied, reasonNotClinicOwner)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	rows, err := s.d.DB.Query(ctx, `
		SELECT c.id, c.name, c.id = $3, m.ended_at IS NOT NULL
		FROM clinic_members m JOIN clinics c ON c.id = m.clinic_id
		WHERE c.owner_id = $1 AND m.user_id = $2
		ORDER BY c.id = $3 DESC, c.name, c.id`, session.UserID, userID, session.ClinicID)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	res := &dentalv1.ListEmployeeClinicsResponse{}
	for rows.Next() {
		var id pgtype.UUID
		var ended bool
		c := &dentalv1.EmployeeClinic{EmploymentStatus: dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE}
		if err := rows.Scan(&id, &c.Name, &c.Current, &ended); err != nil {
			return nil, internal(err)
		}
		c.ClinicId = uuidBytes(id)
		if ended {
			c.EmploymentStatus = dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED
		}
		res.Clinics = append(res.Clinics, c)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if len(res.Clinics) == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	return res, nil
}

func (s *MemberService) ListEmploymentHistory(ctx context.Context, req *dentalv1.ListEmploymentHistoryRequest) (*dentalv1.ListEmploymentHistoryResponse, error) {
	session := sessionFrom(ctx)
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	events, err := employmentHistory(ctx, s.d.DB, session.ClinicID, userID)
	if err != nil {
		return nil, err
	}
	return &dentalv1.ListEmploymentHistoryResponse{Events: events}, nil
}

// employmentHistory returns every employment event of an account at a clinic,
// oldest first. Fails with NOT_FOUND "user_not_found" when there is none: every
// membership has at least its first start.
func employmentHistory(ctx context.Context, q querier, clinicID, userID pgtype.UUID) ([]*dentalv1.EmploymentEvent, error) {
	rows, err := q.Query(ctx, `
		SELECT e.id, e.type, e.occurred_at, e.actor_type, e.previous_status, e.new_status, e.reason,
		       a.id, coalesce(a.username, ''), coalesce(a.full_name, '')
		FROM employment_events e
		LEFT JOIN users a ON a.id = e.actor_id
		WHERE e.clinic_id = $1 AND e.user_id = $2
		ORDER BY e.occurred_at, e.id`, clinicID, userID)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	var events []*dentalv1.EmploymentEvent
	for rows.Next() {
		var id, actorID pgtype.UUID
		var eventType, actorType, previous, next string
		var occurredAt time.Time
		actor := &dentalv1.User{}
		e := &dentalv1.EmploymentEvent{UserId: uuidBytes(userID)}
		if err := rows.Scan(&id, &eventType, &occurredAt, &actorType, &previous, &next, &e.Reason,
			&actorID, &actor.Username, &actor.FullName); err != nil {
			return nil, internal(err)
		}
		e.Id, e.OccurredAt = uuidBytes(id), timestamppb.New(occurredAt)
		e.Type, e.ActorType = eventTypes[eventType], eventActors[actorType]
		e.PreviousStatus, e.NewStatus = employmentStatuses[previous], employmentStatuses[next]
		if actorID.Valid && actorType != actorSystem {
			actor.Id = uuidBytes(actorID)
			e.Actor = actor
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if len(events) == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	return events, nil
}
