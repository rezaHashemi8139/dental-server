package service

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// Teeth of patients (see PatientTooth in proto/dental/v1/patient.proto): one row per
// patient and tooth with its current state, written by SyncService.Push and read by
// SyncService.Pull. Shared by the clinics linked to the patient, like the patient's
// own details.

// rejectInvalidToothID is a RejectedRecord.reason: the id does not match the patient
// and the number.
const rejectInvalidToothID = "invalid_tooth_id"

var toothStatusNames = map[dentalv1.ToothStatus]string{
	dentalv1.ToothStatus_TOOTH_STATUS_PRESENT: "present",
	dentalv1.ToothStatus_TOOTH_STATUS_IMPLANT: "implant",
	dentalv1.ToothStatus_TOOTH_STATUS_MISSING: "missing",
	dentalv1.ToothStatus_TOOTH_STATUS_ABSENT:  "absent",
}

func toothStatusFromName(name string) dentalv1.ToothStatus {
	for s, n := range toothStatusNames {
		if n == name {
			return s
		}
	}
	return dentalv1.ToothStatus_TOOTH_STATUS_UNSPECIFIED
}

// toothID derives a tooth's id from its patient and FDI number (see PatientTooth.id in
// patient.proto).
func toothID(patientID []byte, number int32) []byte {
	data := append([]byte("dental/tooth/v1\x00"), patientID...)
	sum := sha256.Sum256(append(data, byte(number)))
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x80 // version 8
	id[8] = id[8]&0x3f | 0x80 // RFC 4122 variant
	return id
}

// pushTooth stores the state of a patient's tooth if it is newer than the server's, and
// links the patient to the session's clinic. Returns a reject reason, or "".
func pushTooth(ctx context.Context, tx pgx.Tx, session Session, t *dentalv1.PatientTooth, now time.Time) (string, error) {
	if string(toothID(t.GetPatientId(), t.GetNumber())) != string(t.GetId()) {
		return rejectInvalidToothID, nil
	}
	patient := optionalUUID(t.GetPatientId())

	var patientKnown bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM patients WHERE id = $1)`, patient).Scan(&patientKnown)
	switch {
	case err != nil:
		return "", err
	case !patientKnown:
		return rejectUnknownPatient, nil
	}

	// The patient and the number never change: they are what the id is made from.
	_, err = tx.Exec(ctx, `
		INSERT INTO patient_teeth (id, patient_id, number, status, caries, filled, root_canal, crown,
		                           mesial_tilt, buccal_tilt, depth, notes, updated_at, updated_by, updated_in)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status, caries = EXCLUDED.caries, filled = EXCLUDED.filled,
			root_canal = EXCLUDED.root_canal, crown = EXCLUDED.crown, mesial_tilt = EXCLUDED.mesial_tilt,
			buccal_tilt = EXCLUDED.buccal_tilt, depth = EXCLUDED.depth, notes = EXCLUDED.notes,
			updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by, updated_in = EXCLUDED.updated_in,
			revision = nextval('sync_revision_seq')
		WHERE patient_teeth.updated_at < EXCLUDED.updated_at`,
		optionalUUID(t.GetId()), patient, t.GetNumber(), toothStatusNames[t.GetStatus()],
		t.GetCaries(), t.GetFilled(), t.GetRootCanal(), t.GetCrown(),
		t.GetMesialTilt(), t.GetBuccalTilt(), t.GetDepth(), t.GetNotes(),
		clientTime(t.GetUpdatedAt(), now), session.UserID, session.ClinicID,
	)
	if err != nil {
		return "", err
	}
	return "", linkPatient(ctx, tx, session.ClinicID, patient)
}

const toothColumns = `t.id, t.patient_id, t.number, t.status, t.caries, t.filled, t.root_canal, t.crown,
	t.mesial_tilt, t.buccal_tilt, t.depth, t.notes, t.updated_at`

// pullTeethQuery is the teeth new to a clinic ($1) since a revision ($2), each with its
// revision, a page of about pullPageSize ($3). Like patients, a tooth is new to the
// clinic when it changed or when its patient was just linked to the clinic; its revision
// is the latest of those. All teeth of a patient linked at once share that link's
// revision, so a page never ends inside such a group (see pullMedicalAlertsQuery).
//
// As for patients, each condition has its own index-driven branch: the teeth of the
// patients linked since (patient_teeth_patient_number_key), and the teeth changed since
// (patient_teeth_revision_idx) of patients the clinic has.
const pullTeethQuery = `
	WITH candidates AS (
		SELECT t.id FROM clinic_patients cp JOIN patient_teeth t ON t.patient_id = cp.patient_id
		WHERE cp.clinic_id = $1 AND cp.revision > $2
		UNION
		SELECT t.id FROM patient_teeth t
		WHERE t.revision > $2
		  AND EXISTS (SELECT 1 FROM clinic_patients cp WHERE cp.clinic_id = $1 AND cp.patient_id = t.patient_id)),
	changes AS (
		SELECT t.id, GREATEST(t.revision, cp.revision) AS changed
		FROM candidates c
		JOIN patient_teeth t ON t.id = c.id
		JOIN clinic_patients cp ON cp.clinic_id = $1 AND cp.patient_id = t.patient_id)
	SELECT ` + toothColumns + `, changes.changed
	FROM changes JOIN patient_teeth t ON t.id = changes.id
	WHERE changes.changed <= (SELECT max(changed) FROM (SELECT changed FROM changes ORDER BY changed LIMIT $3) first)
	ORDER BY changes.changed, t.number`

// queryTeeth runs a query selecting toothColumns plus one bigint (a revision).
func queryTeeth(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.PatientTooth, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var teeth []*dentalv1.PatientTooth
	var revisions []int64
	for rows.Next() {
		var revision int64
		t, err := scanTooth(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		teeth = append(teeth, t)
		revisions = append(revisions, revision)
	}
	return teeth, revisions, rows.Err()
}

// scanTooth reads toothColumns, then `extra`.
func scanTooth(row pgx.Row, extra ...any) (*dentalv1.PatientTooth, error) {
	var id, patient pgtype.UUID
	var status string
	var updatedAt time.Time
	t := &dentalv1.PatientTooth{}
	dest := append([]any{&id, &patient, &t.Number, &status, &t.Caries, &t.Filled, &t.RootCanal, &t.Crown,
		&t.MesialTilt, &t.BuccalTilt, &t.Depth, &t.Notes, &updatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	t.Id, t.PatientId = uuidBytes(id), uuidBytes(patient)
	t.Status = toothStatusFromName(status)
	t.UpdatedAt = timestamppb.New(updatedAt)
	return t, nil
}
