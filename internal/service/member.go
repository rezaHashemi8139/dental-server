package service

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/secure"
)

type MemberService struct {
	d *Deps
}

var _ dentalv1connect.MemberServiceHandler = (*MemberService)(nil)

func NewMemberService(d *Deps) *MemberService {
	return &MemberService{d: d}
}

const memberColumns = `
	u.id, coalesce(u.username, ''), u.full_name, c.owner_id = u.id, m.is_admin, m.created_at, u.birth_date, u.is_doctor
	FROM clinic_members m
	JOIN users u ON u.id = m.user_id
	JOIN clinics c ON c.id = m.clinic_id`

func scanMember(row pgx.Row) (*dentalv1.Member, error) {
	var id pgtype.UUID
	var addedAt pgtype.Timestamptz
	m := &dentalv1.Member{User: &dentalv1.User{}}
	if err := row.Scan(&id, &m.User.Username, &m.User.FullName, &m.IsOwner, &m.IsAdmin, &addedAt, &m.BirthDate, &m.IsDoctor); err != nil {
		return nil, err
	}
	m.User.Id = uuidBytes(id)
	m.AddedAt = timestamppb.New(addedAt.Time)
	return m, nil
}

func (s *MemberService) getMember(ctx context.Context, clinicID, userID pgtype.UUID) (*dentalv1.Member, error) {
	return scanMember(s.d.DB.QueryRow(ctx,
		`SELECT`+memberColumns+` WHERE m.clinic_id = $1 AND m.user_id = $2`, clinicID, userID))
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

// claimCodeAlphabet leaves out letters and digits that are easy to mix up (0/O, 1/I).
// Its 32 characters divide 256, so every one is equally likely.
const claimCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// newClaimCode makes a claim code (8 characters, 40 bits, shown as "XXXX-XXXX") and
// its hash, which is all the server keeps. Wrong codes are counted (see
// AuthService.SignUp), so 40 bits are far more than can be guessed.
func newClaimCode() (code, hash string) {
	b := secure.RandomBytes(8)
	for i := range b {
		b[i] = claimCodeAlphabet[b[i]%byte(len(claimCodeAlphabet))]
	}
	code = string(b[:4]) + "-" + string(b[4:])
	return code, secure.HashPassword(normalizeClaimCode(code))
}

// normalizeClaimCode makes a typed claim code comparable: upper case, without
// spaces or '-'.
func normalizeClaimCode(code string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(code))
}

func (s *MemberService) ListMembers(ctx context.Context, _ *dentalv1.ListMembersRequest) (*dentalv1.ListMembersResponse, error) {
	session := sessionFrom(ctx)
	rows, err := s.d.DB.Query(ctx,
		`SELECT`+memberColumns+` WHERE m.clinic_id = $1 ORDER BY m.created_at`, session.ClinicID)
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

// CreateUser creates an account without credentials and returns its claim code
// (see member.proto). The code is made before anything is written: hashing it is
// slow on purpose.
func (s *MemberService) CreateUser(ctx context.Context, req *dentalv1.CreateUserRequest) (*dentalv1.CreateUserResponse, error) {
	session := sessionFrom(ctx)
	code, codeHash := newClaimCode()

	// One account per person: if it already exists, that one is returned. Its
	// creator gets a new claim code while nobody has signed up for it.
	existing, isDoctor, err := findUserByIdentity(ctx, s.d.DB, req.GetIdentity())
	if err == nil {
		res := &dentalv1.CreateUserResponse{User: existing, Created: false, IsDoctor: isDoctor}
		tag, err := s.d.DB.Exec(ctx, `
			UPDATE users SET claim_code_hash = $3, updated_at = now()
			WHERE id = $1 AND username IS NULL AND created_by = $2`,
			optionalUUID(existing.GetId()), session.UserID, codeHash)
		if err != nil {
			return nil, internal(err)
		}
		if tag.RowsAffected() == 1 {
			res.ClaimCode = code
		}
		return res, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal(err)
	}

	user, _, err := insertUser(ctx, s.d.DB, account{
		FullName:      req.GetFullName(),
		Identity:      req.GetIdentity(),
		Phone:         req.GetPhone(),
		Email:         req.GetEmail(),
		CreatedBy:     session.UserID,
		IsDoctor:      req.GetIsDoctor(),
		ClaimCodeHash: codeHash,
	})
	if err != nil {
		return nil, err
	}
	return &dentalv1.CreateUserResponse{User: user, Created: true, IsDoctor: req.GetIsDoctor(), ClaimCode: code}, nil
}

// AddMember is open to every member; only an admin may add another admin.
func (s *MemberService) AddMember(ctx context.Context, req *dentalv1.AddMemberRequest) (*dentalv1.AddMemberResponse, error) {
	session := sessionFrom(ctx)
	if req.GetIsAdmin() && !session.IsAdmin {
		return nil, fail(connect.CodePermissionDenied, reasonNotAdmin)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	tag, err := s.d.DB.Exec(ctx, `
		INSERT INTO clinic_members (clinic_id, user_id, is_admin, added_by)
		SELECT $1, id, $3, $4 FROM users WHERE id = $2
		ON CONFLICT DO NOTHING`,
		session.ClinicID, userID, req.GetIsAdmin(), session.UserID)
	if err != nil {
		return nil, internal(err)
	}

	member, err := s.getMember(ctx, session.ClinicID, userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	case err != nil:
		return nil, internal(err)
	case tag.RowsAffected() == 0:
		return nil, fail(connect.CodeAlreadyExists, reasonAlreadyMember)
	}
	return &dentalv1.AddMemberResponse{Member: member}, nil
}

func (s *MemberService) RemoveMember(ctx context.Context, req *dentalv1.RemoveMemberRequest) (*dentalv1.RemoveMemberResponse, error) {
	session, err := requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	member, err := s.getMember(ctx, session.ClinicID, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	if member.GetIsOwner() {
		return nil, fail(connect.CodeFailedPrecondition, reasonCannotRemoveOwner)
	}

	// Removing membership also ends the user's sessions on every installation of
	// this clinic (SessionInterceptor requires membership).
	if _, err := s.d.DB.Exec(ctx,
		`DELETE FROM clinic_members WHERE clinic_id = $1 AND user_id = $2`,
		session.ClinicID, userID); err != nil {
		return nil, internal(err)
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

	member, err := s.getMember(ctx, session.ClinicID, userID)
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

	// Only members of the admin's own clinic.
	tag, err := s.d.DB.Exec(ctx, `
		UPDATE users SET birth_date = $3, updated_at = now()
		WHERE id = $2 AND EXISTS (SELECT 1 FROM clinic_members WHERE clinic_id = $1 AND user_id = $2)`,
		session.ClinicID, userID, req.GetBirthDate())
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	member, err := s.getMember(ctx, session.ClinicID, userID)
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

	// Only members of the admin's own clinic.
	tag, err := s.d.DB.Exec(ctx, `
		UPDATE users SET is_doctor = $3, updated_at = now()
		WHERE id = $2 AND EXISTS (SELECT 1 FROM clinic_members WHERE clinic_id = $1 AND user_id = $2)`,
		session.ClinicID, userID, req.GetIsDoctor())
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}
	member, err := s.getMember(ctx, session.ClinicID, userID)
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SetMemberDoctorResponse{Member: member}, nil
}
