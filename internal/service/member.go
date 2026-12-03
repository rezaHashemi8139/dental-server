package service

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

type MemberService struct {
	d *Deps
}

var _ dentalv1connect.MemberServiceHandler = (*MemberService)(nil)

func NewMemberService(d *Deps) *MemberService {
	return &MemberService{d: d}
}

const memberColumns = `
	u.id, coalesce(u.username, ''), u.full_name, c.owner_id = u.id, m.is_admin, m.created_at, u.birth_date, u.is_doctor,
	m.employment_started_at, m.ended_at
	FROM clinic_members m
	JOIN users u ON u.id = m.user_id
	JOIN clinics c ON c.id = m.clinic_id`

func scanMember(row pgx.Row) (*dentalv1.Member, error) {
	var id pgtype.UUID
	var addedAt, startedAt, endedAt pgtype.Timestamptz
	m := &dentalv1.Member{User: &dentalv1.User{}}
	if err := row.Scan(&id, &m.User.Username, &m.User.FullName, &m.IsOwner, &m.IsAdmin, &addedAt, &m.BirthDate, &m.IsDoctor,
		&startedAt, &endedAt); err != nil {
		return nil, err
	}
	m.User.Id = uuidBytes(id)
	m.AddedAt = timestamppb.New(addedAt.Time)
	m.EmploymentStatus, m.EmploymentStartedAt, m.EmploymentEndedAt = employmentOf(startedAt, endedAt)
	return m, nil
}

// getMember returns a member of a clinic, whether their employment ended or not.
func getMember(ctx context.Context, q querier, clinicID, userID pgtype.UUID) (*dentalv1.Member, error) {
	return scanMember(q.QueryRow(ctx,
		`SELECT`+memberColumns+` WHERE m.clinic_id = $1 AND m.user_id = $2`, clinicID, userID))
}

// getActiveMember is getMember for a member whose employment has not ended:
// pgx.ErrNoRows otherwise.
func getActiveMember(ctx context.Context, q querier, clinicID, userID pgtype.UUID) (*dentalv1.Member, error) {
	return scanMember(q.QueryRow(ctx,
		`SELECT`+memberColumns+` WHERE m.clinic_id = $1 AND m.user_id = $2 AND m.ended_at IS NULL`, clinicID, userID))
}

func requireAdmin(ctx context.Context) (Session, error) {
	session := sessionFrom(ctx)
	if !session.IsAdmin {
		return session, fail(connect.CodePermissionDenied, reasonNotAdmin)
	}
	return session, nil
}

// findUserByIdentity returns the account with an identification code and whether
// it is a doctor, or pgx.ErrNoRows. The username is empty if nobody has signed up
// for the account yet.
func findUserByIdentity(ctx context.Context, q querier, identity *dentalv1.PersonIdentity) (*dentalv1.User, bool, error) {
	var id pgtype.UUID
	var isDoctor bool
	user := &dentalv1.User{}
	err := q.QueryRow(ctx, `
		SELECT id, coalesce(username, ''), full_name, is_doctor FROM users WHERE identity = $1`, identity.GetNumber(),
	).Scan(&id, &user.Username, &user.FullName, &isDoctor)
	if err != nil {
		return nil, false, err
	}
	user.Id = uuidBytes(id)
	return user, isDoctor, nil
}

// ListMembers lists only active members unless asked: older clients take this list
// as who may still use the clinic offline.
func (s *MemberService) ListMembers(ctx context.Context, req *dentalv1.ListMembersRequest) (*dentalv1.ListMembersResponse, error) {
	session := sessionFrom(ctx)
	rows, err := s.d.DB.Query(ctx,
		`SELECT`+memberColumns+` WHERE m.clinic_id = $1 AND (m.ended_at IS NULL OR $2) ORDER BY m.created_at`,
		session.ClinicID, req.GetIncludeEnded())
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	res := &dentalv1.ListMembersResponse{}
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, internal(err)
		}
		res.Members = append(res.Members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *MemberService) FindUser(ctx context.Context, req *dentalv1.FindUserRequest) (*dentalv1.FindUserResponse, error) {
	user, isDoctor, err := findUserByIdentity(ctx, s.d.DB, req.GetIdentity())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.FindUserResponse{User: user, IsDoctor: isDoctor}, nil
}

// CreateUser creates an account without credentials (see member.proto).
func (s *MemberService) CreateUser(ctx context.Context, req *dentalv1.CreateUserRequest) (*dentalv1.CreateUserResponse, error) {
	session := sessionFrom(ctx)

	// One account per person: if it already exists, that one is returned.
	existing, isDoctor, err := findUserByIdentity(ctx, s.d.DB, req.GetIdentity())
	if err == nil {
		return &dentalv1.CreateUserResponse{User: existing, Created: false, IsDoctor: isDoctor}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal(err)
	}

	user, _, err := insertUser(ctx, s.d.DB, account{
		FullName:  req.GetFullName(),
		Identity:  req.GetIdentity(),
		Phone:     req.GetPhone(),
		Email:     req.GetEmail(),
		CreatedBy: session.UserID,
		IsDoctor:  req.GetIsDoctor(),
		BirthDate: req.GetBirthDate(),
	})
	if err != nil {
		return nil, err
	}
	return &dentalv1.CreateUserResponse{User: user, Created: true, IsDoctor: req.GetIsDoctor()}, nil
}

// AddMember is open to every member; only an admin may add another admin. The
// membership and its first start (an EmploymentEvent) are written together.
func (s *MemberService) AddMember(ctx context.Context, req *dentalv1.AddMemberRequest) (*dentalv1.AddMemberResponse, error) {
	session := sessionFrom(ctx)
	if req.GetIsAdmin() && !session.IsAdmin {
		return nil, fail(connect.CodePermissionDenied, reasonNotAdmin)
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

	tag, err := tx.Exec(ctx, `
		INSERT INTO clinic_members (clinic_id, user_id, is_admin, added_by, created_at, employment_started_at)
		SELECT $1, id, $3, $4, $5, $5 FROM users WHERE id = $2
		ON CONFLICT DO NOTHING`,
		session.ClinicID, userID, req.GetIsAdmin(), session.UserID, now)
	if err != nil {
		return nil, internal(err)
	}

	member, err := getMember(ctx, tx, session.ClinicID, userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	case err != nil:
		return nil, internal(err)
	case tag.RowsAffected() == 0 && member.GetEmploymentStatus() == dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED:
		// Only the owner brings them back (RestartEmployment).
		return nil, fail(connect.CodeFailedPrecondition, reasonRestartRequired)
	case tag.RowsAffected() == 0:
		return nil, fail(connect.CodeAlreadyExists, reasonAlreadyMember)
	}

	actor := actorClinicMember
	if session.IsOwner {
		actor = actorClinicOwner
	}
	if err := addEmploymentEvent(ctx, tx, employmentEvent{
		ClinicID: session.ClinicID, UserID: userID, Type: eventStarted, At: now,
		ActorID: session.UserID, ActorType: actor, Previous: statusUnspecified, New: statusActive,
	}); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.AddMemberResponse{Member: member}, nil
}

// RemoveMember is kept for older clients: it ends the member's employment like
// EndEmployment, and succeeds if it had ended already.
func (s *MemberService) RemoveMember(ctx context.Context, req *dentalv1.RemoveMemberRequest) (*dentalv1.RemoveMemberResponse, error) {
	session := sessionFrom(ctx)
	if !session.IsOwner {
		return nil, fail(connect.CodePermissionDenied, reasonNotClinicOwner)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	_, err := endEmployment(ctx, s.d, session, userID, nil, "", actorClinicOwner)
	if err != nil && !isReason(err, reasonEmploymentAlreadyEnded) {
		return nil, err
	}
	return &dentalv1.RemoveMemberResponse{}, nil
}

func (s *MemberService) SetMemberAdmin(ctx context.Context, req *dentalv1.SetMemberAdminRequest) (*dentalv1.SetMemberAdminResponse, error) {
	session, err := requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	member, err := getActiveMember(ctx, s.d.DB, session.ClinicID, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	if member.GetIsOwner() && !req.GetIsAdmin() {
		return nil, fail(connect.CodeFailedPrecondition, reasonOwnerAlwaysAdmin)
	}

	if _, err := s.d.DB.Exec(ctx,
		`UPDATE clinic_members SET is_admin = $3 WHERE clinic_id = $1 AND user_id = $2`,
		session.ClinicID, userID, req.GetIsAdmin()); err != nil {
		return nil, internal(err)
	}
	member.IsAdmin = req.GetIsAdmin()
	return &dentalv1.SetMemberAdminResponse{Member: member}, nil
}

func (s *MemberService) SetMemberBirthDate(ctx context.Context, req *dentalv1.SetMemberBirthDateRequest) (*dentalv1.SetMemberBirthDateResponse, error) {
	session, err := requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	// Only active members of the admin's own clinic.
	tag, err := s.d.DB.Exec(ctx, `
		UPDATE users SET birth_date = $3, updated_at = now()
		WHERE id = $2 AND EXISTS (
		    SELECT 1 FROM clinic_members WHERE clinic_id = $1 AND user_id = $2 AND ended_at IS NULL)`,
		session.ClinicID, userID, req.GetBirthDate())
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	member, err := getMember(ctx, s.d.DB, session.ClinicID, userID)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SetMemberBirthDateResponse{Member: member}, nil
}

func (s *MemberService) SetMemberDoctor(ctx context.Context, req *dentalv1.SetMemberDoctorRequest) (*dentalv1.SetMemberDoctorResponse, error) {
	session, err := requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	// Only active members of the admin's own clinic.
	tag, err := s.d.DB.Exec(ctx, `
		UPDATE users SET is_doctor = $3, updated_at = now()
		WHERE id = $2 AND EXISTS (
		    SELECT 1 FROM clinic_members WHERE clinic_id = $1 AND user_id = $2 AND ended_at IS NULL)`,
		session.ClinicID, userID, req.GetIsDoctor())
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	member, err := getMember(ctx, s.d.DB, session.ClinicID, userID)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SetMemberDoctorResponse{Member: member}, nil
}
