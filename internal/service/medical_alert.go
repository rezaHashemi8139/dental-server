package service

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// Medical alerts of patients (see MedicalAlert in proto/dental/v1/patient.proto):
// written by SyncService.Push, and by patients themselves
// (PatientPortalService.SaveMedicalAlert). Every version is a row of its own that is
// never changed. Clinics read only current versions (SyncService.Pull,
// PatientService.GetPatientHistory); the admin panel reads every version
// (AdminService.GetPatient).

// rejectEntryMismatch is a RejectedRecord.reason: the version does not fit the
// alert or patient it names.
const rejectEntryMismatch = "entry_mismatch"

var alertCategoryNames = map[dentalv1.MedicalAlertCategory]string{
	dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY:    "allergy",
	dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_MEDICATION: "medication",
	dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_CONDITION:  "condition",
	dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_NOTE:       "note",
}

var alertSeverityNames = map[dentalv1.MedicalAlertSeverity]string{
	dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_INFO:     "info",
	dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_WARNING:  "warning",
	dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL: "critical",
}

func alertCategoryFromName(name string) dentalv1.MedicalAlertCategory {
	for c, n := range alertCategoryNames {
		if n == name {
			return c
		}
	}
	return dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_UNSPECIFIED
}

func alertSeverityFromName(name string) dentalv1.MedicalAlertSeverity {
	for s, n := range alertSeverityNames {
		if n == name {
			return s
		}
	}
	return dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_UNSPECIFIED
}

// pushMedicalAlert stores a new version of a medical alert, with the session's
// clinic, installation and user and the names they have now, and links the
// patient to the clinic. A version the server already has is left as it is.
// Returns a reject reason, or "".
//
// Who recorded it need not be a member of the clinic any more, nor even an
// account: the version was recorded on one of the clinic's installations, maybe
// offline long before, and losing an allergy is worse than losing a name.
func pushMedicalAlert(ctx context.Context, tx pgx.Tx, session Session, a *dentalv1.MedicalAlert, now time.Time) (string, error) {
	id := optionalUUID(a.GetId())
	entry := optionalUUID(a.GetEntryId())
	replaces := optionalUUID(a.GetReplacesId())
	patient := optionalUUID(a.GetPatientId())

	// The version, the alert it belongs to and the version it replaces must all be
	// of this alert and this patient.
	var patientKnown, known, mismatch bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM patients WHERE id = $4),
		       EXISTS (SELECT 1 FROM medical_alerts WHERE id = $1),
		       EXISTS (SELECT 1 FROM medical_alerts
		               WHERE (id = $1 AND (entry_id <> $2 OR patient_id <> $4))
		                  OR (entry_id = $2 AND patient_id <> $4)
		                  OR (id = $3 AND entry_id <> $2))`,
		id, entry, replaces, patient,
	).Scan(&patientKnown, &known, &mismatch)
	switch {
	case err != nil:
		return "", err
	case !patientKnown:
		return rejectUnknownPatient, nil
	case mismatch:
		return rejectEntryMismatch, nil
	case known:
		return "", nil
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO medical_alerts (id, entry_id, replaces_id, patient_id, category, severity, title, details,
		                            removed, recorded_at, recorded_by, recorded_by_name, recorded_by_username,
		                            clinic_id, clinic_name, installation_id, installation_name, pushed_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
		        coalesce((SELECT full_name FROM users WHERE id = $11), ''),
		        coalesce((SELECT username FROM users WHERE id = $11), ''),
		        $12, coalesce((SELECT name FROM clinics WHERE id = $12), ''),
		        $13, coalesce((SELECT hostname FROM installations WHERE id = $13), ''),
		        $14)`,
		id, entry, replaces, patient, alertCategoryNames[a.GetCategory()], alertSeverityNames[a.GetSeverity()],
		a.GetTitle(), a.GetDetails(), a.GetRemoved(), clientTime(a.GetRecordedAt(), now), optionalUUID(a.GetRecordedBy()),
		session.ClinicID, session.InstallationID, session.UserID,
	)
	if err != nil {
		return "", err
	}
	return "", linkPatient(ctx, tx, session.ClinicID, patient)
}

// isCurrentAlertVersion and currentAlertOrder pick the current version of each
// alert (see MedicalAlert): `SELECT DISTINCT ON (a.entry_id) ... WHERE
// isCurrentAlertVersion ORDER BY currentAlertOrder`. A version another version
// replaces is never current, whatever its recorded_at: a client clock running
// ahead gives every version it sends the server's time (clientTime), so times
// cannot order a chain of edits. Times only choose between versions made at the
// same time on different installations.
const (
	isCurrentAlertVersion = `NOT EXISTS (SELECT 1 FROM medical_alerts r WHERE r.replaces_id = a.id)`
	currentAlertOrder     = `a.entry_id, a.recorded_at DESC, a.id DESC`
)

const medicalAlertColumns = `a.id, a.entry_id, a.replaces_id, a.patient_id, a.category, a.severity, a.title,
	a.details, a.removed, a.recorded_at, a.recorded_by, a.recorded_by_name, a.recorded_by_username,
	a.clinic_id, a.clinic_name, a.installation_id, a.installation_name, a.created_at`

// patientMedicalAlerts is every version of every medical alert of a patient, the
// latest recorded first.
func patientMedicalAlerts(ctx context.Context, q querier, patientID pgtype.UUID) ([]*dentalv1.MedicalAlertRecord, error) {
	rows, err := q.Query(ctx, `
		SELECT `+medicalAlertColumns+`
		FROM medical_alerts a
		WHERE a.patient_id = $1
		ORDER BY a.recorded_at DESC, a.id DESC`, patientID)
	if err != nil {
		return nil, err
	}
	return collectMedicalAlerts(rows)
}

// clinicAlert is what clinics see of a version: the alert alone, without who
// recorded it or where (those are for the admin panel only).
func clinicAlert(r *dentalv1.MedicalAlertRecord) *dentalv1.MedicalAlert {
	a := r.GetAlert()
	a.RecordedBy = nil
	return a
}

// currentMedicalAlerts is the current version of each medical alert of a patient
// that still applies (removed ones left out), the latest recorded first, as
// clinics see them (clinicAlert).
func currentMedicalAlerts(ctx context.Context, q querier, patientID pgtype.UUID) ([]*dentalv1.MedicalAlert, error) {
	rows, err := q.Query(ctx, `
		SELECT `+medicalAlertColumns+`
		FROM (SELECT DISTINCT ON (a.entry_id) a.*
		      FROM medical_alerts a
		      WHERE a.patient_id = $1 AND `+isCurrentAlertVersion+`
		      ORDER BY `+currentAlertOrder+`) a
		WHERE NOT a.removed
		ORDER BY a.recorded_at DESC, a.id DESC`, patientID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.MedicalAlert, error) {
		r, err := scanMedicalAlert(row)
		return clinicAlert(r), err
	})
}

func collectMedicalAlerts(rows pgx.Rows) ([]*dentalv1.MedicalAlertRecord, error) {
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.MedicalAlertRecord, error) {
		return scanMedicalAlert(row)
	})
}

// queryMedicalAlerts runs a query selecting medicalAlertColumns plus one bigint (a
// revision), and returns the alerts as clinics see them (clinicAlert).
func queryMedicalAlerts(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.MedicalAlert, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var alerts []*dentalv1.MedicalAlert
	var revisions []int64
	for rows.Next() {
		var revision int64
		r, err := scanMedicalAlert(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		alerts = append(alerts, clinicAlert(r))
		revisions = append(revisions, revision)
	}
	return alerts, revisions, rows.Err()
}

// scanMedicalAlert reads medicalAlertColumns, then `extra`.
func scanMedicalAlert(row pgx.Row, extra ...any) (*dentalv1.MedicalAlertRecord, error) {
	var id, entry, replaces, patient, recordedBy, clinic, installation pgtype.UUID
	var category, severity string
	var recordedAt, receivedAt time.Time
	a := &dentalv1.MedicalAlert{}
	r := &dentalv1.MedicalAlertRecord{Alert: a}
	dest := append([]any{&id, &entry, &replaces, &patient, &category, &severity, &a.Title,
		&a.Details, &a.Removed, &recordedAt, &recordedBy, &r.RecordedByName, &r.RecordedByUsername,
		&clinic, &r.ClinicName, &installation, &r.InstallationName, &receivedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	a.Id, a.EntryId, a.PatientId = uuidBytes(id), uuidBytes(entry), uuidBytes(patient)
	if replaces.Valid {
		a.ReplacesId = uuidBytes(replaces)
	}
	a.Category = alertCategoryFromName(category)
	a.Severity = alertSeverityFromName(severity)
	a.RecordedAt = timestamppb.New(recordedAt)
	// None of them when the patient recorded it.
	a.RecordedBy, r.ClinicId, r.InstallationId = idBytes(recordedBy), idBytes(clinic), idBytes(installation)
	r.ReceivedAt = timestamppb.New(receivedAt)
	return r, nil
}
