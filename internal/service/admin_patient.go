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
// their medical alerts and treatments. Addresses and medical notes are never shown here,
// nor the notes of treatments.

// patientListColumns are the columns of a PatientListItem, read by scanPatientListItem.
const patientListColumns = `p.id, p.identity, p.first_name, p.last_name, p.birth_date, p.gender, p.blood_type, p.phone, p.email, p.landline,
	p.father_name,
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
		&gender, &bloodType, &item.Phone, &item.Email, &item.Landline, &item.FatherName, &clinics, &treatments, &alerts, &alertsUpdatedAt,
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
		   OR strpos(lower(p.identity), $1) > 0 OR strpos(p.phone, $1) > 0 OR strpos(lower(p.email), $1) > 0
		   OR strpos(p.landline, $1) > 0`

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

// ListPatientTreatments logs the view in the same transaction, so no treatments are
// shown without its log entry.
func (s *AdminService) ListPatientTreatments(ctx context.Context, req *dentalv1.ListPatientTreatmentsRequest) (*dentalv1.ListPatientTreatmentsResponse, error) {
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
	if _, err := tx.Exec(ctx, `INSERT INTO admin_treatment_views (patient_id, admin_id) VALUES ($1, $2)`,
		id, adminSessionFrom(ctx).AdminID); err != nil {
		return nil, internal(err)
	}

	rows, err := tx.Query(ctx, `
		SELECT `+treatmentColumns+`, c.id, c.name, c.city,
		       coalesce(p.full_name, ''), coalesce(p.username, ''), coalesce(r.full_name, ''), coalesce(r.username, ''),
		       coalesce(tt.name, '')
		FROM treatments t
		JOIN clinics c ON c.id = t.clinic_id
		LEFT JOIN users p ON p.id = t.performed_by
		LEFT JOIN users r ON r.id = t.recorded_by
		LEFT JOIN treatment_types tt ON tt.id = t.treatment_type_id
		WHERE t.patient_id = $1
		ORDER BY t.performed_at DESC, t.id`, id)
	if err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.ListPatientTreatmentsResponse{Patient: patient}
	for rows.Next() {
		var clinic pgtype.UUID
		r := &dentalv1.TreatmentRecord{}
		r.Treatment, err = scanTreatment(rows, &clinic, &r.ClinicName, &r.ClinicCity,
			&r.PerformedByName, &r.PerformedByUsername, &r.RecordedByName, &r.RecordedByUsername, &r.TreatmentTypeName)
		if err != nil {
			rows.Close()
			return nil, internal(err)
		}
		// Notes stay within the clinic.
		r.Treatment.Notes = ""
		r.ClinicId = uuidBytes(clinic)
		res.Treatments = append(res.Treatments, r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// ListPatientAppointments logs the view in the same transaction, so no appointments
// are shown without its log entry.
func (s *AdminService) ListPatientAppointments(ctx context.Context, req *dentalv1.ListPatientAppointmentsRequest) (*dentalv1.ListPatientAppointmentsResponse, error) {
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
	if _, err := tx.Exec(ctx, `INSERT INTO admin_appointment_views (patient_id, admin_id) VALUES ($1, $2)`,
		id, adminSessionFrom(ctx).AdminID); err != nil {
		return nil, internal(err)
	}

	rows, err := tx.Query(ctx, `
		SELECT `+appointmentColumns+`, c.id, c.name, c.city,
		       coalesce(d.full_name, ''), coalesce(d.username, ''), coalesce(r.full_name, ''), coalesce(r.username, ''),
		       a.updated_by, coalesce(u.full_name, ''), coalesce(u.username, ''),
		       a.created_at, a.recorded_installation_id, a.recorded_installation_name
		FROM appointments a
		JOIN clinics c ON c.id = a.clinic_id
		LEFT JOIN users d ON d.id = a.doctor_id
		LEFT JOIN users r ON r.id = a.recorded_by
		LEFT JOIN users u ON u.id = a.updated_by
		WHERE a.patient_id = $1
		ORDER BY a.scheduled_at DESC, a.id`, id)
	if err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.ListPatientAppointmentsResponse{Patient: patient}
	for rows.Next() {
		var clinic, updatedBy, installation pgtype.UUID
		var createdAt time.Time
		r := &dentalv1.AppointmentRecord{}
		r.Appointment, err = scanAppointment(rows, &clinic, &r.ClinicName, &r.ClinicCity,
			&r.DoctorName, &r.DoctorUsername, &r.RecordedByName, &r.RecordedByUsername,
			&updatedBy, &r.UpdatedByName, &r.UpdatedByUsername,
			&createdAt, &installation, &r.RecordedInstallationName)
		if err != nil {
			rows.Close()
			return nil, internal(err)
		}
		r.ClinicId = uuidBytes(clinic)
		if updatedBy.Valid {
			r.UpdatedBy = uuidBytes(updatedBy)
		}
		if installation.Valid {
			r.RecordedInstallationId = uuidBytes(installation)
		}
		r.CreatedAt = timestamppb.New(createdAt)
		res.Appointments = append(res.Appointments, r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}
