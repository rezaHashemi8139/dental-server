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

// Looking up patients synced from the clinics: who they are, how to reach them and
// their medical alerts. Addresses, medical notes and treatments are never shown here.

// patientListColumns are the columns of a PatientListItem, read by scanPatientListItem.
const patientListColumns = `p.id, p.identity, p.first_name, p.last_name, p.birth_date, p.gender, p.blood_type, p.phone, p.email,
	(SELECT count(*) FROM clinic_patients cp WHERE cp.patient_id = p.id),
	(SELECT count(*) FROM treatments t WHERE t.patient_id = p.id AND t.deleted_at IS NULL),
	(SELECT count(*) FROM (
		SELECT DISTINCT ON (a.entry_id) a.removed FROM medical_alerts a
		WHERE a.patient_id = p.id AND ` + isCurrentAlertVersion + ` ORDER BY ` + currentAlertOrder + `) current
	 WHERE NOT current.removed),
	(SELECT max(a.recorded_at) FROM medical_alerts a WHERE a.patient_id = p.id),
	p.created_at, p.updated_at`

func scanPatientListItem(row pgx.Row) (*dentalv1.PatientListItem, error) {
	var id pgtype.UUID
	var gender, bloodType string
	var clinics, treatments, alerts int64
	var alertsUpdatedAt pgtype.Timestamptz
	var createdAt, updatedAt time.Time
	item := &dentalv1.PatientListItem{Identity: &dentalv1.PersonIdentity{}}
	if err := row.Scan(&id, &item.Identity.Number, &item.FirstName, &item.LastName, &item.BirthDate,
		&gender, &bloodType, &item.Phone, &item.Email, &clinics, &treatments, &alerts, &alertsUpdatedAt,
		&createdAt, &updatedAt); err != nil {
		return nil, err
	}
	item.Id = uuidBytes(id)
	item.Gender = genderFromName(gender)
	item.BloodType = bloodTypeFromName(bloodType)
	item.ClinicCount, item.TreatmentCount = uint32(clinics), uint32(treatments)
	item.MedicalAlertCount = uint32(alerts)
	if alertsUpdatedAt.Valid {
		item.MedicalAlertsUpdatedAt = timestamppb.New(alertsUpdatedAt.Time)
	}
	item.CreatedAt, item.UpdatedAt = timestamppb.New(createdAt), timestamppb.New(updatedAt)
	return item, nil
}

func (s *AdminService) ListPatients(ctx context.Context, req *dentalv1.ListPatientsRequest) (*dentalv1.ListPatientsResponse, error) {
	query := searchText(req.GetQuery())
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())

	from := `
		FROM patients p
		WHERE $1 = ''
		   OR strpos(lower(p.first_name || ' ' || p.last_name), $1) > 0
		   OR strpos(lower(p.identity), $1) > 0 OR strpos(p.phone, $1) > 0 OR strpos(lower(p.email), $1) > 0`

	res := &dentalv1.ListPatientsResponse{}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*)`+from, query).Scan(&total); err != nil {
		return nil, internal(err)
	}
	res.TotalCount = uint32(total)

	rows, err := s.d.DB.Query(ctx, `
		SELECT `+patientListColumns+from+`
		ORDER BY p.created_at DESC, p.id DESC
		LIMIT $2 OFFSET $3`, query, limit, offset)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanPatientListItem(rows)
		if err != nil {
			return nil, internal(err)
		}
		res.Patients = append(res.Patients, item)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// GetPatient logs the view in the same transaction, so no medical alerts are shown
// without its log entry.
func (s *AdminService) GetPatient(ctx context.Context, req *dentalv1.GetPatientRequest) (*dentalv1.GetPatientResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	patient, err := scanPatientListItem(tx.QueryRow(ctx,
		`SELECT `+patientListColumns+` FROM patients p WHERE p.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonPatientNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO admin_patient_views (patient_id, admin_id) VALUES ($1, $2)`,
		id, adminSessionFrom(ctx).AdminID); err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.GetPatientResponse{Patient: patient}
	if res.MedicalAlerts, err = patientMedicalAlerts(ctx, tx, id); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}
