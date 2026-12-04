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
	"dental-server/internal/secure"
)

// Listing, resetting, marking as doctors and deleting the accounts of the desktop app. GetUser (admin.go) gives one in full.

// ResetUserPassword gives the account a temporary password that must be changed
// (AuthService.ChangePassword) before it can log in, and ends its sessions.
func (s *AdminService) ResetUserPassword(ctx context.Context, req *dentalv1.ResetUserPasswordRequest) (*dentalv1.ResetUserPasswordResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	// Hashed before the transaction: it is slow on purpose.
	passwordHash := secure.HashPassword(req.GetTemporaryPassword())

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// An account nobody has signed up for has no username to log in with.
	var registered bool
	err = tx.QueryRow(ctx, `SELECT username IS NOT NULL FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&registered)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	case err != nil:
		return nil, internal(err)
	case !registered:
		return nil, fail(connect.CodeFailedPrecondition, reasonUserNotRegistered)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE users SET password_hash = $2, must_change_password = true, updated_at = now() WHERE id = $1`,
		id, passwordHash); err != nil {
		return nil, internal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, id, s.d.Now()); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ResetUserPasswordResponse{}, nil
}

func (s *AdminService) SetUserDoctor(ctx context.Context, req *dentalv1.SetUserDoctorRequest) (*dentalv1.SetUserDoctorResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	var onFile string
	err = tx.QueryRow(ctx, `SELECT coalesce(medical_code, '') FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&onFile)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	case err != nil:
		return nil, internal(err)
	}
	if err := requireMedicalCode(req.GetIsDoctor(), req.GetMedicalCode(), onFile); err != nil {
		return nil, err
	}

	// An administrator may replace the code on file; empty keeps it.
	res := &dentalv1.SetUserDoctorResponse{}
	err = tx.QueryRow(ctx, `
		UPDATE users SET is_doctor = $2, medical_code = coalesce(nullif($3, ''), medical_code), updated_at = now()
		WHERE id = $1 RETURNING coalesce(medical_code, '')`, id, req.GetIsDoctor(), req.GetMedicalCode(),
	).Scan(&res.MedicalCode)
	switch {
	case uniqueViolation(err, "users_medical_code_key"):
		return nil, fail(connect.CodeAlreadyExists, reasonMedicalCodeTaken)
	case err != nil:
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) DeleteUser(ctx context.Context, req *dentalv1.DeleteUserRequest) (*dentalv1.DeleteUserResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// Held like a synced write, so no push links a patient to a clinic while the
	// patients left in no clinic are deleted below.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(syncWriteLock)); err != nil {
		return nil, internal(err)
	}
	// An account nobody has signed up for belongs to the clinics that created it.
	var registered bool
	err = tx.QueryRow(ctx, `SELECT username IS NOT NULL FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&registered)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	case err != nil:
		return nil, internal(err)
	case !registered:
		return nil, fail(connect.CodeFailedPrecondition, reasonUserNotRegistered)
	}

	// The patients of its clinics, to delete those that no other clinic has once the clinics are gone.
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT cp.patient_id FROM clinic_patients cp JOIN clinics c ON c.id = cp.clinic_id
		WHERE c.owner_id = $1`, id)
	if err != nil {
		return nil, internal(err)
	}
	patientIDs, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil {
		return nil, internal(err)
	}

	// In order, as the foreign keys require: payments name subscriptions, installations
	// name clinics, and clinics and subscriptions name the user. The rest (sessions,
	// memberships, clinic patients, treatments, history views) goes with them by cascade.
	for _, sql := range []string{
		`DELETE FROM payments WHERE user_id = $1`,
		`DELETE FROM subscriptions WHERE user_id = $1`,
		`DELETE FROM installations WHERE clinic_id IN (SELECT id FROM clinics WHERE owner_id = $1)`,
		`DELETE FROM clinics WHERE owner_id = $1`,
		`DELETE FROM users WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, id); err != nil {
			return nil, internal(err)
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM patients p
		WHERE p.id = ANY($1) AND NOT EXISTS (SELECT 1 FROM clinic_patients cp WHERE cp.patient_id = p.id)`,
		patientIDs); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.DeleteUserResponse{}, nil
}

func (s *AdminService) ListUsers(ctx context.Context, req *dentalv1.ListUsersRequest) (*dentalv1.ListUsersResponse, error) {
	now := s.d.Now()
	query := searchText(req.GetQuery())
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())

	from := `
		FROM users u
		WHERE $1 = '' OR ` + ownerMatchesSQL("$1")

	res := &dentalv1.ListUsersResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, query).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)

	// The plan of the subscription in force at $4 (see subscriptionStatusSQL: active).
	rows, err := s.d.DB.Query(ctx, `
		SELECT u.id, coalesce(u.username, ''), u.full_name, coalesce(u.identity, ''), u.phone, u.email, u.birth_date,
		       u.disabled_at IS NOT NULL, u.is_doctor, coalesce(u.medical_code, ''), u.created_at,
		       (SELECT count(*) FROM clinics c WHERE c.owner_id = u.id),
		       (SELECT count(*) FROM clinic_members m WHERE m.user_id = u.id AND m.ended_at IS NULL),
		       (SELECT count(*) FROM installations i JOIN clinics c ON c.id = i.clinic_id
		        WHERE c.owner_id = u.id AND `+activeInstallation("$4")+`),
		       (SELECT p.name FROM subscriptions s JOIN plans p ON p.id = s.plan_id
		        WHERE s.user_id = u.id AND s.canceled_at IS NULL AND s.starts_at <= $4 AND $4 < s.ends_at
		        ORDER BY s.starts_at DESC LIMIT 1),
		       (SELECT max(se.created_at) FROM sessions se WHERE se.user_id = u.id)`+from+`
		ORDER BY u.created_at DESC, u.id DESC
		LIMIT $2 OFFSET $3`, query, limit, offset, now)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	var ids []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		var createdAt time.Time
		var owned, member, installations int64
		var planName pgtype.Text
		var lastLogin pgtype.Timestamptz
		item := &dentalv1.UserListItem{User: &dentalv1.User{}, Identity: &dentalv1.PersonIdentity{}}
		if err := rows.Scan(&id, &item.User.Username, &item.User.FullName, &item.Identity.Number, &item.Phone,
			&item.Email, &item.BirthDate, &item.Disabled, &item.IsDoctor, &item.MedicalCode, &createdAt, &owned, &member, &installations,
			&planName, &lastLogin); err != nil {
			return nil, internal(err)
		}
		item.User.Id = uuidBytes(id)
		item.CreatedAt = timestamppb.New(createdAt)
		item.OwnedClinicCount, item.MemberClinicCount = uint32(owned), uint32(member)
		item.InstallationCount = uint32(installations)
		item.PlanName = planName.String
		if lastLogin.Valid {
			item.LastLoginAt = timestamppb.New(lastLogin.Time)
		}
		ids = append(ids, id)
		res.Users = append(res.Users, item)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}

	// Paid time, renewals included, for those with a subscription in force.
	for i, item := range res.Users {
		if item.PlanName == "" {
			continue
		}
		paid, ok, err := paidTimeAt(ctx, s.d.DB, ids[i], now)
		if err != nil {
			return nil, internal(err)
		}
		if ok {
			item.PaidUntil = timestamppb.New(paid.EndsAt)
		}
	}
	return res, nil
}

// ListUserClinics gives an account's memberships, active or ended, with the same
// employment fields as clinicMemberDetails; the last login counts only sessions on
// each clinic's installations.
func (s *AdminService) ListUserClinics(ctx context.Context, req *dentalv1.ListUserClinicsRequest) (*dentalv1.ListUserClinicsResponse, error) {
	id, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var exists bool
	if err := s.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists); err != nil {
		return nil, internal(err)
	}
	if !exists {
		return nil, fail(connect.CodeNotFound, reasonUserNotFound)
	}

	rows, err := s.d.DB.Query(ctx, `
		SELECT c.id, c.name, c.license_number, c.city, c.created_at,
		       (SELECT count(*) FROM installations i WHERE i.clinic_id = c.id AND `+activeInstallation("$2")+`),
		       o.id, coalesce(o.username, ''), o.full_name,
		       c.owner_id = m.user_id, m.is_admin, m.created_at, m.employment_started_at, m.ended_at,
		       (SELECT max(se.created_at) FROM sessions se JOIN installations i ON i.id = se.installation_id
		        WHERE se.user_id = m.user_id AND i.clinic_id = c.id),
		       (SELECT count(*) FROM employment_events e
		        WHERE e.clinic_id = c.id AND e.user_id = m.user_id AND e.type = 'started')
		FROM clinic_members m
		JOIN clinics c ON c.id = m.clinic_id
		JOIN users o ON o.id = c.owner_id
		WHERE m.user_id = $1
		ORDER BY m.ended_at IS NOT NULL, m.employment_started_at DESC, c.id`, id, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	res := &dentalv1.ListUserClinicsResponse{}
	for rows.Next() {
		var clinicID, ownerID pgtype.UUID
		var clinicCreatedAt, addedAt time.Time
		var installations, periods int64
		var startedAt, endedAt, lastLogin pgtype.Timestamptz
		c := &dentalv1.UserClinic{Clinic: &dentalv1.ClinicSummary{}, Owner: &dentalv1.User{}}
		if err := rows.Scan(&clinicID, &c.Clinic.Name, &c.Clinic.LicenseNumber, &c.Clinic.City, &clinicCreatedAt,
			&installations, &ownerID, &c.Owner.Username, &c.Owner.FullName,
			&c.IsOwner, &c.IsAdmin, &addedAt, &startedAt, &endedAt, &lastLogin, &periods); err != nil {
			return nil, internal(err)
		}
		c.Clinic.Id, c.Clinic.CreatedAt = uuidBytes(clinicID), timestamppb.New(clinicCreatedAt)
		c.Clinic.InstallationCount = uint32(installations)
		c.Owner.Id = uuidBytes(ownerID)
		c.AddedAt = timestamppb.New(addedAt)
		c.EmploymentStatus, c.EmploymentStartedAt, c.EmploymentEndedAt = employmentOf(startedAt, endedAt)
		if lastLogin.Valid {
			c.LastLoginAt = timestamppb.New(lastLogin.Time)
		}
		c.EmploymentPeriodCount = uint32(periods)
		res.Clinics = append(res.Clinics, c)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}
