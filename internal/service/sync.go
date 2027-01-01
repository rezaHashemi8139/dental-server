package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// SyncService keeps a clinic's patients, their teeth, treatments, appointments and suppliers the same on all its
// installations, and gives them the treatment types (see proto/dental/v1/sync.proto). Request fields are checked by
// ValidateInterceptor; the handlers check what the rules there cannot.
type SyncService struct {
	d *Deps
}

var _ dentalv1connect.SyncServiceHandler = (*SyncService)(nil)

func NewSyncService(d *Deps) *SyncService {
	return &SyncService{d: d}
}

// Records per kind in one PullResponse. A variable so tests can page with small numbers.
var pullPageSize = 500

// afterPullPatients is set only by tests: it runs between the first query of a
// Pull and the others, to commit a push while the pull is under way.
var afterPullPatients func()

// syncWriteLock is the advisory lock every synced write holds until it commits.
// Revisions are taken inside it, so they become visible in the order they were
// taken: a Pull, which reads one snapshot, that saw revision N has also seen every
// revision below N, and an installation can safely continue from N next time. Patients are shared by
// clinics, so the lock is global rather than per clinic; pushes are small and short.
const syncWriteLock = 0x64656e74616c // "dental"

// Reasons for RejectedRecord.reason.
const (
	rejectInvalidPatientID = "invalid_patient_id"
	rejectUnknownPatient   = "unknown_patient"
	rejectUnknownUser      = "unknown_user"
	rejectOtherClinic      = "other_clinic"

	rejectTreatmentTypeRequired = "treatment_type_required"
	rejectUnknownTreatmentType  = "unknown_treatment_type"
)

// patientID derives a patient's id from their identification code (see Patient.id
// in patient.proto). Migration 00015_identity_code.sql computes the same in SQL.
func patientID(number string) []byte {
	sum := sha256.Sum256([]byte("dental/patient/v2\x00" + number))
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x80 // version 8
	id[8] = id[8]&0x3f | 0x80 // RFC 4122 variant
	return id
}

var genderNames = map[dentalv1.Gender]string{
	dentalv1.Gender_GENDER_UNSPECIFIED: "",
	dentalv1.Gender_GENDER_MALE:        "male",
	dentalv1.Gender_GENDER_FEMALE:      "female",
}

func genderFromName(name string) dentalv1.Gender {
	for g, n := range genderNames {
		if n == name {
			return g
		}
	}
	return dentalv1.Gender_GENDER_UNSPECIFIED
}

var bloodTypeNames = map[dentalv1.BloodType]string{
	dentalv1.BloodType_BLOOD_TYPE_UNSPECIFIED: "",
	dentalv1.BloodType_BLOOD_TYPE_A_POSITIVE:  "A+",
	dentalv1.BloodType_BLOOD_TYPE_A_NEGATIVE:  "A-",
	dentalv1.BloodType_BLOOD_TYPE_B_POSITIVE:  "B+",
	dentalv1.BloodType_BLOOD_TYPE_B_NEGATIVE:  "B-",
	dentalv1.BloodType_BLOOD_TYPE_AB_POSITIVE: "AB+",
	dentalv1.BloodType_BLOOD_TYPE_AB_NEGATIVE: "AB-",
	dentalv1.BloodType_BLOOD_TYPE_O_POSITIVE:  "O+",
	dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE:  "O-",
}

func bloodTypeFromName(name string) dentalv1.BloodType {
	for b, n := range bloodTypeNames {
		if n == name {
			return b
		}
	}
	return dentalv1.BloodType_BLOOD_TYPE_UNSPECIFIED
}

// appointmentStatusNames maps Appointment.status to appointments.status. UNSPECIFIED maps to "": the
// installation does not know the status, and the server keeps the one it has.
var appointmentStatusNames = map[dentalv1.AppointmentStatus]string{
	dentalv1.AppointmentStatus_APPOINTMENT_STATUS_UNSPECIFIED: "",
	dentalv1.AppointmentStatus_APPOINTMENT_STATUS_SCHEDULED:   "scheduled",
	dentalv1.AppointmentStatus_APPOINTMENT_STATUS_DONE:        "done",
}

// errUnknownAppointmentStatus refuses a status missing from appointmentStatusNames, so a value added to the
// enum without a stored name is never taken for UNSPECIFIED.
var errUnknownAppointmentStatus = errors.New("unknown appointment status")

func appointmentStatusName(status dentalv1.AppointmentStatus) (string, error) {
	name, ok := appointmentStatusNames[status]
	if !ok {
		return "", errUnknownAppointmentStatus
	}
	return name, nil
}

func appointmentStatusFromName(name string) dentalv1.AppointmentStatus {
	for s, n := range appointmentStatusNames {
		if n != "" && n == name {
			return s
		}
	}
	return dentalv1.AppointmentStatus_APPOINTMENT_STATUS_SCHEDULED
}

// clientTime is a time set on a client's clock, never later than the server's:
// a clock running ahead must not let its changes win forever.
func clientTime(t *timestamppb.Timestamp, now time.Time) time.Time {
	if at := t.AsTime(); at.Before(now) {
		return at
	}
	return now
}

func optionalUUID(b []byte) pgtype.UUID {
	id, _ := toUUID(b)
	return id
}

func (s *SyncService) Push(ctx context.Context, req *dentalv1.PushRequest) (*dentalv1.PushResponse, error) {
	session := sessionFrom(ctx)
	now := s.d.Now()

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(syncWriteLock)); err != nil {
		return nil, internal(err)
	}

	res := &dentalv1.PushResponse{}
	reject := func(id []byte, reason string) {
		res.Rejected = append(res.Rejected, &dentalv1.RejectedRecord{Id: id, Reason: reason})
	}
	for _, p := range req.GetPatients() {
		reason, err := pushPatient(ctx, tx, session, p, now)
		switch {
		case err != nil:
			return nil, internal(err)
		case reason != "":
			reject(p.GetId(), reason)
		default:
			res.Accepted++
		}
	}
	for _, t := range req.GetTreatments() {
		reason, err := pushTreatment(ctx, tx, session, t, now)
		switch {
		case err != nil:
			return nil, internal(err)
		case reason != "":
			reject(t.GetId(), reason)
		default:
			res.Accepted++
		}
	}
	for _, a := range req.GetMedicalAlerts() {
		reason, err := pushMedicalAlert(ctx, tx, session, a, now)
		switch {
		case err != nil:
			return nil, internal(err)
		case reason != "":
			reject(a.GetId(), reason)
		default:
			res.Accepted++
		}
	}
	for _, a := range req.GetAppointments() {
		reason, err := pushAppointment(ctx, tx, session, a, now)
		switch {
		case errors.Is(err, errUnknownAppointmentStatus):
			return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
		case err != nil:
			return nil, internal(err)
		case reason != "":
			reject(a.GetId(), reason)
		default:
			res.Accepted++
		}
	}
	for _, s := range req.GetSuppliers() {
		reason, existing, err := pushSupplier(ctx, tx, session, s, now)
		switch {
		case err != nil:
			return nil, internal(err)
		case reason != "":
			res.Rejected = append(res.Rejected, &dentalv1.RejectedRecord{Id: s.GetId(), Reason: reason, ExistingId: existing})
		default:
			res.Accepted++
		}
	}
	for _, t := range req.GetTeeth() {
		reason, err := pushTooth(ctx, tx, session, t, now)
		switch {
		case err != nil:
			return nil, internal(err)
		case reason != "":
			reject(t.GetId(), reason)
		default:
			res.Accepted++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// pushPatient stores a patient's details if they are newer than the server's, and
// links the patient to the session's clinic. Returns a reject reason, or "".
func pushPatient(ctx context.Context, tx pgx.Tx, session Session, p *dentalv1.Patient, now time.Time) (string, error) {
	number := p.GetIdentity().GetNumber()
	if string(patientID(number)) != string(p.GetId()) {
		return rejectInvalidPatientID, nil
	}
	id := optionalUUID(p.GetId())

	// The identification code never changes: it is what the id is made from.
	_, err := tx.Exec(ctx, `
		INSERT INTO patients (id, identity, first_name, last_name, birth_date,
		                      gender, phone, email, address, medical_notes, blood_type, landline, father_name,
		                      supplementary_insurance, updated_at, updated_by, updated_in)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		ON CONFLICT (id) DO UPDATE SET
			first_name = EXCLUDED.first_name, last_name = EXCLUDED.last_name,
			birth_date = EXCLUDED.birth_date, gender = EXCLUDED.gender, phone = EXCLUDED.phone, email = EXCLUDED.email,
			address = EXCLUDED.address, medical_notes = EXCLUDED.medical_notes, blood_type = EXCLUDED.blood_type,
			landline = EXCLUDED.landline, father_name = EXCLUDED.father_name,
			supplementary_insurance = EXCLUDED.supplementary_insurance,
			updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by, updated_in = EXCLUDED.updated_in,
			revision = nextval('sync_revision_seq')
		WHERE patients.updated_at < EXCLUDED.updated_at`,
		id, number, p.GetFirstName(), p.GetLastName(),
		p.GetBirthDate(), genderNames[p.GetGender()], p.GetPhone(), p.GetEmail(), p.GetAddress(), p.GetMedicalNotes(),
		bloodTypeNames[p.GetBloodType()], p.GetLandline(), p.GetFatherName(), p.GetSupplementaryInsurance(),
		clientTime(p.GetUpdatedAt(), now), session.UserID, session.ClinicID,
	)
	if err != nil {
		return "", err
	}
	return "", linkPatient(ctx, tx, session.ClinicID, id)
}

// linkPatient makes sure the clinic receives the patient's record from now on.
func linkPatient(ctx context.Context, tx pgx.Tx, clinicID, patientID pgtype.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO clinic_patients (clinic_id, patient_id) VALUES ($1, $2)
		ON CONFLICT (clinic_id, patient_id) DO NOTHING`, clinicID, patientID)
	return err
}

// pushTreatment stores a treatment of the session's clinic if it is newer than the
// server's copy. Returns a reject reason, or "".
//
// Who recorded it and on which installation are set only when the server first
// receives it: the installation that first sends a treatment is the one it was
// recorded on, as no other installation has it before the server does. An unknown
// recorder (e.g. an account deleted since it was recorded offline) is left empty
// rather than rejected, so the treatment is not lost for want of a name.
//
// The treatment type is required, except on a treatment the server already has
// without one (recorded before treatment types existed) and on a deletion; once
// set, it is never cleared (see Treatment.treatment_type_id). Inactive types are
// accepted, like doctors who stopped being doctors: the treatment may have been
// recorded offline before.
func pushTreatment(ctx context.Context, tx pgx.Tx, session Session, t *dentalv1.Treatment, now time.Time) (string, error) {
	id := optionalUUID(t.GetId())
	patient := optionalUUID(t.GetPatientId())
	performedBy := optionalUUID(t.GetPerformedBy())
	treatmentType := optionalUUID(t.GetTreatmentTypeId())
	recordedBy := optionalUUID(t.GetRecordedBy())
	if !recordedBy.Valid {
		// A client older than Treatment.recorded_by.
		recordedBy = session.UserID
	}

	var patientKnown, userKnown, typeKnown, storedWithoutType bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM patients WHERE id = $1),
		       $2::uuid IS NULL OR EXISTS (SELECT 1 FROM users WHERE id = $2),
		       $3::uuid IS NULL OR EXISTS (SELECT 1 FROM treatment_types WHERE id = $3),
		       EXISTS (SELECT 1 FROM treatments WHERE id = $4 AND treatment_type_id IS NULL)`,
		patient, performedBy, treatmentType, id,
	).Scan(&patientKnown, &userKnown, &typeKnown, &storedWithoutType)
	switch {
	case err != nil:
		return "", err
	case !patientKnown:
		return rejectUnknownPatient, nil
	case !userKnown:
		return rejectUnknownUser, nil
	case !typeKnown:
		return rejectUnknownTreatmentType, nil
	case !treatmentType.Valid && t.GetDeletedAt() == nil && !storedWithoutType:
		return rejectTreatmentTypeRequired, nil
	}

	var deletedAt pgtype.Timestamptz
	if t.GetDeletedAt() != nil {
		deletedAt = pgtype.Timestamptz{Time: clientTime(t.GetDeletedAt(), now), Valid: true}
	}
	var stored bool
	err = tx.QueryRow(ctx, `
		INSERT INTO treatments (id, patient_id, clinic_id, performed_by, performed_at, tooth, procedure,
		                        notes, updated_at, deleted_at, updated_by,
		                        recorded_by, recorded_installation_id, recorded_installation_name, treatment_type_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
		        (SELECT id FROM users WHERE id = $12),
		        $13, coalesce((SELECT hostname FROM installations WHERE id = $13), ''), $14)
		ON CONFLICT (id) DO UPDATE SET
			patient_id = EXCLUDED.patient_id, performed_by = EXCLUDED.performed_by,
			performed_at = EXCLUDED.performed_at, tooth = EXCLUDED.tooth, procedure = EXCLUDED.procedure,
			notes = EXCLUDED.notes, updated_at = EXCLUDED.updated_at, deleted_at = EXCLUDED.deleted_at,
			updated_by = EXCLUDED.updated_by,
			treatment_type_id = coalesce(EXCLUDED.treatment_type_id, treatments.treatment_type_id),
			revision = nextval('sync_revision_seq')
		WHERE treatments.clinic_id = EXCLUDED.clinic_id AND treatments.updated_at < EXCLUDED.updated_at
		RETURNING true`,
		id, patient, session.ClinicID, performedBy, t.GetPerformedAt().AsTime(), t.GetTooth(), t.GetProcedure(),
		t.GetNotes(), clientTime(t.GetUpdatedAt(), now), deletedAt, session.UserID,
		recordedBy, session.InstallationID, treatmentType,
	).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		// Not stored: the server's copy is newer, or it is another clinic's treatment.
		var owner pgtype.UUID
		if err := tx.QueryRow(ctx, `SELECT clinic_id FROM treatments WHERE id = $1`, id).Scan(&owner); err != nil {
			return "", err
		}
		if owner != session.ClinicID {
			return rejectOtherClinic, nil
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "", linkPatient(ctx, tx, session.ClinicID, patient)
}

// pushAppointment stores an appointment of the session's clinic if it is newer than
// the server's copy. Returns a reject reason, or "". Who booked it is set only when
// the server first receives it, and an unknown booker is left empty rather than
// rejected, as for treatments (see pushTreatment); so is the installation it was
// booked on, which only the admin panel sees. The status follows the same latest-change rule,
// except that UNSPECIFIED (an installation that does not know it) keeps the stored one; it is
// written only by this guarded statement, so another clinic's appointment is never touched.
func pushAppointment(ctx context.Context, tx pgx.Tx, session Session, a *dentalv1.Appointment, now time.Time) (string, error) {
	status, err := appointmentStatusName(a.GetStatus())
	if err != nil {
		return "", err
	}
	id := optionalUUID(a.GetId())
	patient := optionalUUID(a.GetPatientId())
	doctor := optionalUUID(a.GetDoctorId())
	recordedBy := optionalUUID(a.GetRecordedBy())
	if !recordedBy.Valid {
		recordedBy = session.UserID
	}

	var patientKnown, userKnown bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM patients WHERE id = $1),
		       $2::uuid IS NULL OR EXISTS (SELECT 1 FROM users WHERE id = $2)`,
		patient, doctor,
	).Scan(&patientKnown, &userKnown)
	switch {
	case err != nil:
		return "", err
	case !patientKnown:
		return rejectUnknownPatient, nil
	case !userKnown:
		return rejectUnknownUser, nil
	}

	var deletedAt pgtype.Timestamptz
	if a.GetDeletedAt() != nil {
		deletedAt = pgtype.Timestamptz{Time: clientTime(a.GetDeletedAt(), now), Valid: true}
	}
	var before, after appointmentState
	err = tx.QueryRow(ctx, `
		INSERT INTO appointments (id, patient_id, clinic_id, doctor_id, scheduled_at, updated_at, deleted_at,
		                          updated_by, recorded_by, recorded_installation_id, recorded_installation_name, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8,
		        (SELECT id FROM users WHERE id = $9),
		        $10, coalesce((SELECT hostname FROM installations WHERE id = $10), ''),
		        coalesce(nullif($11::text, ''), 'scheduled'))
		ON CONFLICT (id) DO UPDATE SET
			patient_id = EXCLUDED.patient_id, doctor_id = EXCLUDED.doctor_id,
			scheduled_at = EXCLUDED.scheduled_at, updated_at = EXCLUDED.updated_at,
			deleted_at = EXCLUDED.deleted_at, updated_by = EXCLUDED.updated_by,
			status = CASE WHEN $11::text = '' THEN appointments.status ELSE EXCLUDED.status END,
			revision = nextval('sync_revision_seq')
		WHERE appointments.clinic_id = EXCLUDED.clinic_id AND appointments.updated_at < EXCLUDED.updated_at
		RETURNING old.patient_id, old.scheduled_at, old.deleted_at, coalesce(old.status, ''),
		          new.patient_id, new.scheduled_at, new.deleted_at, new.status`,
		id, patient, session.ClinicID, doctor, a.GetScheduledAt().AsTime(),
		clientTime(a.GetUpdatedAt(), now), deletedAt, session.UserID, recordedBy, session.InstallationID, status,
	).Scan(&before.PatientID, &before.ScheduledAt, &before.DeletedAt, &before.Status,
		&after.PatientID, &after.ScheduledAt, &after.DeletedAt, &after.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		// Not stored: the server's copy is newer, or it is another clinic's appointment.
		var owner pgtype.UUID
		if err := tx.QueryRow(ctx, `SELECT clinic_id FROM appointments WHERE id = $1`, id).Scan(&owner); err != nil {
			return "", err
		}
		if owner != session.ClinicID {
			return rejectOtherClinic, nil
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := queueAppointmentPush(ctx, tx, id, before, after, clientTime(a.GetUpdatedAt(), now), now); err != nil {
		return "", err
	}
	return "", linkPatient(ctx, tx, session.ClinicID, patient)
}

// pullPatientsQuery is the first pullPageSize patients ($3) new to a clinic ($1)
// since a revision ($2), each with its revision. A patient is new to the clinic
// when its details changed, or when it was just linked to the clinic (its details
// may be older than what the clinic pulled).
//
// Each condition has its own index-driven branch, so an incremental pull reads
// what changed rather than every patient of the clinic: the links made since
// (clinic_patients_revision_idx), and the patients changed since
// (patients_revision_idx) that the clinic has.
const pullPatientsQuery = `
	WITH candidates AS (
		SELECT cp.patient_id FROM clinic_patients cp
		WHERE cp.clinic_id = $1 AND cp.revision > $2
		UNION
		SELECT p.id FROM patients p
		WHERE p.revision > $2
		  AND EXISTS (SELECT 1 FROM clinic_patients cp WHERE cp.clinic_id = $1 AND cp.patient_id = p.id))
	SELECT ` + patientColumns + `, GREATEST(p.revision, cp.revision) AS changed
	FROM candidates c
	JOIN patients p ON p.id = c.patient_id
	JOIN clinic_patients cp ON cp.clinic_id = $1 AND cp.patient_id = c.patient_id
	ORDER BY changed LIMIT $3`

// pullMedicalAlertsQuery is the current version of the medical alerts (entries)
// new to a clinic ($1) since a revision ($2), each with its revision, a page of
// about pullPageSize ($3). Like patients, an entry is new to the clinic when one of
// its versions was received or when its patient was just linked to the clinic; its
// revision is the latest of those. All entries of a patient linked at once share
// that link's revision, so a page never ends inside such a group: it takes every
// entry up to the last revision of the first pullPageSize entries.
//
// As for patients, each condition has its own index-driven branch: the alerts of
// the patients linked since (medical_alerts_patient_id_idx), and the versions
// received since (medical_alerts_revision_idx) for patients the clinic has. Every
// version of an entry has the same patient (pushMedicalAlert).
const pullMedicalAlertsQuery = `
	WITH entries AS (
		SELECT a.entry_id FROM clinic_patients cp JOIN medical_alerts a ON a.patient_id = cp.patient_id
		WHERE cp.clinic_id = $1 AND cp.revision > $2
		UNION
		SELECT a.entry_id FROM medical_alerts a
		WHERE a.revision > $2
		  AND EXISTS (SELECT 1 FROM clinic_patients cp WHERE cp.clinic_id = $1 AND cp.patient_id = a.patient_id)),
	changes AS (
		SELECT a.entry_id, GREATEST(max(a.revision), max(cp.revision)) AS changed
		FROM entries e
		JOIN medical_alerts a ON a.entry_id = e.entry_id
		JOIN clinic_patients cp ON cp.clinic_id = $1 AND cp.patient_id = a.patient_id
		GROUP BY a.entry_id),
	page AS (
		SELECT * FROM changes
		WHERE changed <= (SELECT max(changed) FROM (SELECT changed FROM changes ORDER BY changed LIMIT $3) first))
	SELECT ` + medicalAlertColumns + `, a.changed
	FROM (SELECT DISTINCT ON (a.entry_id) a.*, page.changed
	      FROM page JOIN medical_alerts a ON a.entry_id = page.entry_id
	      WHERE ` + isCurrentAlertVersion + `
	      ORDER BY ` + currentAlertOrder + `) a
	ORDER BY a.changed, a.entry_id`

func (s *SyncService) Pull(ctx context.Context, req *dentalv1.PullRequest) (*dentalv1.PullResponse, error) {
	session := sessionFrom(ctx)
	since := req.GetSinceRevision()

	// Every query reads the same snapshot. In separate ones a push could commit
	// between two of them: the response would then carry a revision above records it
	// lacks, and the installation, continuing from that revision, would never get
	// them. A read-only REPEATABLE READ transaction never fails to serialize.
	tx, err := s.d.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	patients, patientRevisions, err := queryPatients(ctx, tx, pullPatientsQuery, session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	if afterPullPatients != nil {
		afterPullPatients()
	}
	treatments, treatmentRevisions, err := queryTreatments(ctx, tx, `
		SELECT `+treatmentColumns+`, t.revision
		FROM treatments t
		WHERE t.clinic_id = $1 AND t.revision > $2
		ORDER BY t.revision LIMIT $3`,
		session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	alerts, alertRevisions, err := queryMedicalAlerts(ctx, tx, pullMedicalAlertsQuery, session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	appointments, appointmentRevisions, err := queryAppointments(ctx, tx, `
		SELECT `+appointmentColumns+`, a.revision
		FROM appointments a
		WHERE a.clinic_id = $1 AND a.revision > $2
		ORDER BY a.revision LIMIT $3`,
		session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	// Like patients: new to the clinic when its details changed or when it was just
	// linked. Once the clinic stopped using one, only that (its tombstone) is news,
	// and only to installations that may still have it: not to a pull from 0.
	suppliers, supplierRevisions, err := querySuppliers(ctx, tx, `
		SELECT * FROM (
			SELECT `+supplierColumns+`, cs.deleted_at,
			       CASE WHEN cs.deleted_at IS NULL THEN GREATEST(s.revision, cs.revision) ELSE cs.revision END AS changed
			FROM clinic_suppliers cs JOIN suppliers s ON s.id = cs.supplier_id
			WHERE cs.clinic_id = $1 AND (cs.deleted_at IS NULL OR $2::bigint > 0)) changes
		WHERE changed > $2::bigint
		ORDER BY changed LIMIT $3`,
		session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	// The same list for every clinic, inactive types included: treatments refer to them.
	treatmentTypes, treatmentTypeRevisions, err := queryTreatmentTypes(ctx, tx, `
		SELECT `+treatmentTypeColumns+`, tt.revision
		FROM treatment_types tt
		WHERE tt.revision > $1
		ORDER BY tt.revision LIMIT $2`,
		since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}
	teeth, toothRevisions, err := queryTeeth(ctx, tx, pullTeethQuery, session.ClinicID, since, pullPageSize)
	if err != nil {
		return nil, internal(err)
	}

	// A full page may have more after it. Only what is below the end of every full
	// page is complete, so the response stops there and the client asks again.
	res := &dentalv1.PullResponse{Revision: since}
	upTo := int64(math.MaxInt64)
	for _, revisions := range [][]int64{patientRevisions, treatmentRevisions, alertRevisions, appointmentRevisions,
		supplierRevisions, treatmentTypeRevisions, toothRevisions} {
		if len(revisions) >= pullPageSize {
			upTo = min(upTo, revisions[len(revisions)-1])
			res.HasMore = true
		}
	}
	for i, p := range patients {
		if patientRevisions[i] <= upTo {
			res.Patients = append(res.Patients, p)
			res.Revision = max(res.Revision, patientRevisions[i])
		}
	}
	for i, t := range treatments {
		if treatmentRevisions[i] <= upTo {
			res.Treatments = append(res.Treatments, t)
			res.Revision = max(res.Revision, treatmentRevisions[i])
		}
	}
	for i, a := range alerts {
		if alertRevisions[i] <= upTo {
			res.MedicalAlerts = append(res.MedicalAlerts, a)
			res.Revision = max(res.Revision, alertRevisions[i])
		}
	}
	for i, a := range appointments {
		if appointmentRevisions[i] <= upTo {
			res.Appointments = append(res.Appointments, a)
			res.Revision = max(res.Revision, appointmentRevisions[i])
		}
	}
	for i, sup := range suppliers {
		if supplierRevisions[i] <= upTo {
			res.Suppliers = append(res.Suppliers, sup)
			res.Revision = max(res.Revision, supplierRevisions[i])
		}
	}
	for i, tt := range treatmentTypes {
		if treatmentTypeRevisions[i] <= upTo {
			res.TreatmentTypes = append(res.TreatmentTypes, tt)
			res.Revision = max(res.Revision, treatmentTypeRevisions[i])
		}
	}
	for i, t := range teeth {
		if toothRevisions[i] <= upTo {
			res.Teeth = append(res.Teeth, t)
			res.Revision = max(res.Revision, toothRevisions[i])
		}
	}
	return res, nil
}

const patientColumns = `p.id, p.identity, p.first_name, p.last_name, p.birth_date,
	p.gender, p.phone, p.email, p.address, p.medical_notes, p.blood_type, p.landline, p.father_name,
	p.supplementary_insurance, p.updated_at`

// queryPatients runs a query selecting patientColumns plus one bigint (a revision).
func queryPatients(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.Patient, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var patients []*dentalv1.Patient
	var revisions []int64
	for rows.Next() {
		var revision int64
		p, err := scanPatient(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		patients = append(patients, p)
		revisions = append(revisions, revision)
	}
	return patients, revisions, rows.Err()
}

// scanPatient reads patientColumns, then `extra`.
func scanPatient(row pgx.Row, extra ...any) (*dentalv1.Patient, error) {
	var id pgtype.UUID
	var gender, bloodType string
	var updatedAt time.Time
	p := &dentalv1.Patient{Identity: &dentalv1.PersonIdentity{}}
	dest := append([]any{&id, &p.Identity.Number, &p.FirstName, &p.LastName, &p.BirthDate,
		&gender, &p.Phone, &p.Email, &p.Address, &p.MedicalNotes, &bloodType, &p.Landline, &p.FatherName,
		&p.SupplementaryInsurance, &updatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	p.Id = uuidBytes(id)
	p.Gender = genderFromName(gender)
	p.BloodType = bloodTypeFromName(bloodType)
	p.UpdatedAt = timestamppb.New(updatedAt)
	return p, nil
}

const treatmentColumns = `t.id, t.patient_id, t.performed_by, t.performed_at, t.tooth, t.procedure,
	t.notes, t.updated_at, t.deleted_at, t.recorded_by, t.recorded_installation_id, t.recorded_installation_name,
	t.treatment_type_id`

// queryTreatments runs a query selecting treatmentColumns plus one bigint (a revision).
func queryTreatments(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.Treatment, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var treatments []*dentalv1.Treatment
	var revisions []int64
	for rows.Next() {
		var revision int64
		t, err := scanTreatment(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		treatments = append(treatments, t)
		revisions = append(revisions, revision)
	}
	return treatments, revisions, rows.Err()
}

// scanTreatment reads treatmentColumns, then `extra`.
func scanTreatment(row pgx.Row, extra ...any) (*dentalv1.Treatment, error) {
	var id, patient, performedBy, recordedBy, recordedInstallation, treatmentType pgtype.UUID
	var performedAt, updatedAt time.Time
	var deletedAt pgtype.Timestamptz
	t := &dentalv1.Treatment{}
	dest := append([]any{&id, &patient, &performedBy, &performedAt, &t.Tooth, &t.Procedure,
		&t.Notes, &updatedAt, &deletedAt, &recordedBy, &recordedInstallation, &t.RecordedInstallationName,
		&treatmentType}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	t.Id = uuidBytes(id)
	t.PatientId = uuidBytes(patient)
	if performedBy.Valid {
		t.PerformedBy = uuidBytes(performedBy)
	}
	if treatmentType.Valid {
		t.TreatmentTypeId = uuidBytes(treatmentType)
	}
	if recordedBy.Valid {
		t.RecordedBy = uuidBytes(recordedBy)
	}
	if recordedInstallation.Valid {
		t.RecordedInstallationId = uuidBytes(recordedInstallation)
	}
	t.PerformedAt = timestamppb.New(performedAt)
	t.UpdatedAt = timestamppb.New(updatedAt)
	if deletedAt.Valid {
		t.DeletedAt = timestamppb.New(deletedAt.Time)
	}
	return t, nil
}

const appointmentColumns = `a.id, a.patient_id, a.doctor_id, a.scheduled_at, a.updated_at, a.deleted_at, a.recorded_by,
	a.status`

// queryAppointments runs a query selecting appointmentColumns plus one bigint (a revision).
func queryAppointments(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.Appointment, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var appointments []*dentalv1.Appointment
	var revisions []int64
	for rows.Next() {
		var revision int64
		a, err := scanAppointment(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		appointments = append(appointments, a)
		revisions = append(revisions, revision)
	}
	return appointments, revisions, rows.Err()
}

// scanAppointment reads appointmentColumns, then `extra`.
func scanAppointment(row pgx.Row, extra ...any) (*dentalv1.Appointment, error) {
	var id, patient, doctor, recordedBy pgtype.UUID
	var scheduledAt, updatedAt time.Time
	var deletedAt pgtype.Timestamptz
	var status string
	dest := append([]any{&id, &patient, &doctor, &scheduledAt, &updatedAt, &deletedAt, &recordedBy, &status}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	a := &dentalv1.Appointment{
		Id:          uuidBytes(id),
		PatientId:   uuidBytes(patient),
		ScheduledAt: timestamppb.New(scheduledAt),
		UpdatedAt:   timestamppb.New(updatedAt),
		Status:      appointmentStatusFromName(status),
	}
	if doctor.Valid {
		a.DoctorId = uuidBytes(doctor)
	}
	if recordedBy.Valid {
		a.RecordedBy = uuidBytes(recordedBy)
	}
	if deletedAt.Valid {
		a.DeletedAt = timestamppb.New(deletedAt.Time)
	}
	return a, nil
}
