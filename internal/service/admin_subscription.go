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

// One subscription, or one clinic, in full. ListSubscriptions (admin.go) lists subscriptions.

func (s *AdminService) DeleteSubscription(ctx context.Context, req *dentalv1.DeleteSubscriptionRequest) (*dentalv1.DeleteSubscriptionResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// The payment that bought it first: an approved payment must name its subscription.
	if _, err := tx.Exec(ctx, `DELETE FROM payments WHERE subscription_id = $1`, id); err != nil {
		return nil, internal(err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM subscriptions WHERE id = $1`, id)
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fail(connect.CodeNotFound, reasonSubscriptionNotFound)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.DeleteSubscriptionResponse{}, nil
}

func (s *AdminService) GetSubscription(ctx context.Context, req *dentalv1.GetSubscriptionRequest) (*dentalv1.GetSubscriptionResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	items, err := s.subscriptionItems(ctx, ` WHERE s.id = $2`, s.d.Now(), id)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fail(connect.CodeNotFound, reasonSubscriptionNotFound)
	}
	res := &dentalv1.GetSubscriptionResponse{Item: items[0]}
	sub := res.Item.GetSubscription()
	ownerID, _ := toUUID(sub.GetUserId())
	if err := s.d.DB.QueryRow(ctx, `SELECT email FROM users WHERE id = $1`, ownerID).Scan(&res.Email); err != nil {
		return nil, internal(err)
	}
	limits := &paidTime{MaxClinics: int32(sub.GetMaxClinics()), MaxDevicesPerClinic: int32(sub.GetMaxDevicesPerClinic())}
	if res.Clinics, err = clinicDetails(ctx, s.d.DB, `c.owner_id = $1`, ownerID, limits, s.d.Now()); err != nil {
		return nil, err
	}
	return res, nil
}

func (s *AdminService) GetClinic(ctx context.Context, req *dentalv1.GetClinicRequest) (*dentalv1.GetClinicResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var ownerID pgtype.UUID
	res := &dentalv1.GetClinicResponse{Owner: &dentalv1.User{}, OwnerIdentity: &dentalv1.PersonIdentity{}}
	err := s.d.DB.QueryRow(ctx, `
		SELECT u.id, coalesce(u.username, ''), u.full_name, coalesce(u.identity, ''), u.phone, u.email, u.disabled_at IS NOT NULL
		FROM clinics c JOIN users u ON u.id = c.owner_id
		WHERE c.id = $1`, id,
	).Scan(&ownerID, &res.Owner.Username, &res.Owner.FullName, &res.OwnerIdentity.Number, &res.OwnerPhone,
		&res.OwnerEmail, &res.OwnerDisabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonClinicNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	res.Owner.Id = uuidBytes(ownerID)

	// The limits Login checks now; none when no subscription is in force.
	paid, inForce, err := paidTimeAt(ctx, s.d.DB, ownerID, s.d.Now())
	if err != nil {
		return nil, internal(err)
	}
	var limits *paidTime
	if inForce {
		limits = &paid
		res.PaidUntil = timestamppb.New(paid.EndsAt)
		res.MaxClinics, res.MaxDevicesPerClinic = uint32(paid.MaxClinics), uint32(paid.MaxDevicesPerClinic)
	}

	clinics, err := clinicDetails(ctx, s.d.DB, `c.id = $1`, id, limits, s.d.Now())
	if err != nil {
		return nil, err
	}
	if len(clinics) == 0 { // deleted meanwhile
		return nil, fail(connect.CodeNotFound, reasonClinicNotFound)
	}
	res.Clinic = clinics[0]
	if res.Members, err = clinicMemberDetails(ctx, s.d.DB, id); err != nil {
		return nil, err
	}
	return res, nil
}

// ListClinicEmploymentHistory only reads: administrators cannot change employment.
func (s *AdminService) ListClinicEmploymentHistory(ctx context.Context, req *dentalv1.ListClinicEmploymentHistoryRequest) (*dentalv1.ListClinicEmploymentHistoryResponse, error) {
	clinicID, ok := toUUID(req.GetClinicId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	userID, ok := toUUID(req.GetUserId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var exists bool
	if err := s.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM clinics WHERE id = $1)`, clinicID).Scan(&exists); err != nil {
		return nil, internal(err)
	}
	if !exists {
		return nil, fail(connect.CodeNotFound, reasonClinicNotFound)
	}
	events, err := employmentHistory(ctx, s.d.DB, clinicID, userID)
	if err != nil {
		return nil, err
	}
	return &dentalv1.ListClinicEmploymentHistoryResponse{Events: events}, nil
}

// clinicMemberDetails returns every member of a clinic, whether their employment
// ended or not: the owner first, then the others in the order they were added. The
// last login counts only sessions on the clinic's installations.
func clinicMemberDetails(ctx context.Context, q querier, clinicID pgtype.UUID) ([]*dentalv1.ClinicMemberDetail, error) {
	rows, err := q.Query(ctx, `
		SELECT u.id, coalesce(u.username, ''), u.full_name, coalesce(u.identity, ''), u.phone, u.email, u.birth_date,
		       c.owner_id = u.id, m.is_admin, u.disabled_at IS NOT NULL, u.must_change_password, m.created_at,
		       (SELECT max(se.created_at) FROM sessions se JOIN installations i ON i.id = se.installation_id
		        WHERE se.user_id = u.id AND i.clinic_id = m.clinic_id),
		       u.is_doctor, m.employment_started_at, m.ended_at, coalesce(u.medical_code, '')
		FROM clinic_members m
		JOIN users u ON u.id = m.user_id
		JOIN clinics c ON c.id = m.clinic_id
		WHERE m.clinic_id = $1
		ORDER BY c.owner_id = u.id DESC, m.created_at, u.id`, clinicID)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	var members []*dentalv1.ClinicMemberDetail
	for rows.Next() {
		var id pgtype.UUID
		var addedAt time.Time
		var lastLogin, startedAt, endedAt pgtype.Timestamptz
		m := &dentalv1.ClinicMemberDetail{User: &dentalv1.User{}, Identity: &dentalv1.PersonIdentity{}}
		if err := rows.Scan(&id, &m.User.Username, &m.User.FullName, &m.Identity.Number, &m.Phone, &m.Email,
			&m.BirthDate, &m.IsOwner, &m.IsAdmin, &m.Disabled, &m.MustChangePassword, &addedAt, &lastLogin,
			&m.IsDoctor, &startedAt, &endedAt, &m.MedicalCode); err != nil {
			return nil, internal(err)
		}
		m.User.Id = uuidBytes(id)
		m.EmploymentStatus, m.EmploymentStartedAt, m.EmploymentEndedAt = employmentOf(startedAt, endedAt)
		m.AddedAt = timestamppb.New(addedAt)
		if lastLogin.Valid {
			m.LastLoginAt = timestamppb.New(lastLogin.Time)
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return members, nil
}

// clinicDetails returns the clinics that filter (an SQL condition on the clinic c, with
// arg as $1) selects, oldest first, with all their installations, and which of them are
// beyond limits (as checkClinicAccess counts them); with nil limits, none are.
func clinicDetails(ctx context.Context, q querier, filter string, arg any, limits *paidTime, now time.Time) ([]*dentalv1.ClinicDetail, error) {
	// The rank is the clinic's position among its owner's clinics, oldest first.
	rows, err := q.Query(ctx, `
		SELECT c.id, c.name, c.license_number, c.phone, coalesce(pr.name, ''), c.city, c.address, c.postal_code,
		       c.latitude, c.longitude, c.created_at, c.updated_at,
		       (SELECT count(*) FROM clinic_members m WHERE m.clinic_id = c.id AND m.ended_at IS NULL),
		       (SELECT count(*) FROM clinic_patients cp WHERE cp.clinic_id = c.id),
		       (SELECT count(*) FROM clinics o WHERE o.owner_id = c.owner_id AND (o.created_at, o.id) <= (c.created_at, c.id))
		FROM clinics c
		LEFT JOIN provinces pr ON pr.id = c.province_id
		WHERE `+filter+`
		ORDER BY c.created_at, c.id`, arg)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	var clinics []*dentalv1.ClinicDetail
	byClinic := map[pgtype.UUID]*dentalv1.ClinicDetail{}
	var ids []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		var latitude, longitude pgtype.Float8
		var createdAt, updatedAt time.Time
		var members, patients, rank int64
		c := &dentalv1.ClinicDetail{}
		if err := rows.Scan(&id, &c.Name, &c.LicenseNumber, &c.Phone, &c.Province, &c.City, &c.Address, &c.PostalCode,
			&latitude, &longitude, &createdAt, &updatedAt, &members, &patients, &rank); err != nil {
			return nil, internal(err)
		}
		c.Id = uuidBytes(id)
		if latitude.Valid && longitude.Valid {
			c.Location = &dentalv1.GeoLocation{Latitude: latitude.Float64, Longitude: longitude.Float64}
		}
		c.CreatedAt, c.UpdatedAt = timestamppb.New(createdAt), timestamppb.New(updatedAt)
		c.MemberCount, c.PatientCount = uint32(members), uint32(patients)
		c.OverClinicLimit = limits != nil && rank > int64(limits.MaxClinics)
		byClinic[id] = c
		ids = append(ids, id)
		clinics = append(clinics, c)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if len(ids) == 0 {
		return clinics, nil
	}

	// Whether each installation is active, its rank among the clinic's active ones, oldest
	// first, and how many are active, as checkClinicAccess counts them. The last login is
	// the newest session on the installation.
	installations, err := q.Query(ctx, `
		WITH last_login AS (
			SELECT DISTINCT ON (se.installation_id) se.installation_id, se.created_at, u.id, u.username, u.full_name
			FROM sessions se
			JOIN installations i ON i.id = se.installation_id
			JOIN users u ON u.id = se.user_id
			WHERE i.clinic_id = ANY($1)
			ORDER BY se.installation_id, se.created_at DESC)
		SELECT i.clinic_id, i.id, i.machine_id_hash, i.hostname, i.os_name, i.os_version, i.cpu_model, i.cpu_cores,
		       i.memory_bytes, i.mac_addresses, i.app_version, extract(epoch FROM `+offlineAccess+`)::bigint,
		       extract(epoch FROM i.offline_access)::bigint,
		       i.created_at, i.last_seen_at, i.revoked_at, i.deactivated_at, i.access_expires_at, a.active,
		       CASE WHEN a.active THEN row_number() OVER (PARTITION BY i.clinic_id, a.active ORDER BY i.created_at, i.id) END,
		       count(*) FILTER (WHERE a.active) OVER (PARTITION BY i.clinic_id),
		       l.created_at, l.id, l.username, l.full_name
		FROM installations i
		CROSS JOIN LATERAL (SELECT `+activeInstallation("$2")+` AS active) a
		LEFT JOIN last_login l ON l.installation_id = i.id
		WHERE i.clinic_id = ANY($1)
		ORDER BY a.active DESC, i.created_at DESC, i.id DESC`, ids, now)
	if err != nil {
		return nil, internal(err)
	}
	defer installations.Close()
	for installations.Next() {
		var clinicID, id, loginUserID pgtype.UUID
		var cpuCores int32
		var memoryBytes, offlineSeconds int64
		var createdAt, lastSeenAt time.Time
		var revokedAt, deactivatedAt, loginAt pgtype.Timestamptz
		var accessExpiresAt time.Time
		var rank, overrideSeconds pgtype.Int8
		var activeCount int64
		var loginUsername, loginFullName pgtype.Text
		inst := &dentalv1.InstallationDetail{}
		if err := installations.Scan(&clinicID, &id, &inst.MachineIdHash, &inst.Hostname, &inst.OsName, &inst.OsVersion,
			&inst.CpuModel, &cpuCores, &memoryBytes, &inst.MacAddresses, &inst.AppVersion, &offlineSeconds, &overrideSeconds,
			&createdAt, &lastSeenAt, &revokedAt, &deactivatedAt, &accessExpiresAt, &inst.Active, &rank, &activeCount,
			&loginAt, &loginUserID, &loginUsername, &loginFullName); err != nil {
			return nil, internal(err)
		}
		inst.Id = uuidBytes(id)
		inst.CpuCores, inst.MemoryBytes = uint32(cpuCores), uint64(memoryBytes)
		inst.OfflineAccess, inst.OfflineAccessOverride = offlineAccessDurations(offlineSeconds, overrideSeconds)
		inst.CreatedAt, inst.LastSeenAt = timestamppb.New(createdAt), timestamppb.New(lastSeenAt)
		if revokedAt.Valid {
			inst.RevokedAt = timestamppb.New(revokedAt.Time)
		}
		if deactivatedAt.Valid {
			inst.DeactivatedAt = timestamppb.New(deactivatedAt.Time)
		}
		inst.AccessExpiresAt = timestamppb.New(accessExpiresAt)
		if loginAt.Valid {
			inst.LastLoginAt = timestamppb.New(loginAt.Time)
			inst.LastLoginUser = &dentalv1.User{Id: uuidBytes(loginUserID), Username: loginUsername.String, FullName: loginFullName.String}
		}
		// No slot under the limits, by the rule of checkClinicAccess.
		if limits != nil && !revokedAt.Valid && !deactivatedAt.Valid {
			maxDevices := int64(limits.MaxDevicesPerClinic)
			inst.OverDeviceLimit = (inst.Active && rank.Int64 > maxDevices) || (!inst.Active && activeCount >= maxDevices)
		}
		c := byClinic[clinicID]
		c.Installations = append(c.Installations, inst)
	}
	if err := installations.Err(); err != nil {
		return nil, internal(err)
	}
	return clinics, nil
}
