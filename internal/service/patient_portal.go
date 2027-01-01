package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/secure"
)

// PatientPortalService is the website patients log in to with their mobile number (see
// proto/dental/v1/patient_portal.proto).
type PatientPortalService struct {
	d *Deps
}

var _ dentalv1connect.PatientPortalServiceHandler = (*PatientPortalService)(nil)

func NewPatientPortalService(d *Deps) *PatientPortalService {
	return &PatientPortalService{d: d}
}

const (
	// patientTokenCookie holds the token of a portal session.
	patientTokenCookie = "dental_patient_token"
	// patientSessionTTL is how long a portal session lasts.
	patientSessionTTL = 7 * 24 * time.Hour
	// maxPortalAppointments is how many appointments ListAppointments returns.
	maxPortalAppointments = 100
	// maxPortalAlertVersions is how many medical alert versions SaveMedicalAlert records for
	// one patient in portalAlertWindow: each is kept for good.
	maxPortalAlertVersions = 20
	portalAlertWindow      = 24 * time.Hour
)

// PatientSession is the logged-in number of a PatientPortalService request, set by
// PatientSessionInterceptor.
type PatientSession struct {
	// Never sent to the browser: it is the key of portalPatientID.
	ID     pgtype.UUID
	Mobile string
}

type patientSessionKey struct{}

// patientCookie returns the cookie that holds a portal session's token for maxAge
// seconds. A negative maxAge removes it.
func patientCookie(token string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:  patientTokenCookie,
		Value: token,
		// Sent only to PatientPortalService, never to the other services.
		Path:     "/" + dentalv1connect.PatientPortalServiceName + "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}
}

// PatientSessionInterceptor guards PatientPortalService, which is served with it instead
// of SessionInterceptor. Every call except RequestLoginCode and Login needs the cookie of
// a session that is not expired or revoked.
func PatientSessionInterceptor(d *Deps) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			switch req.Spec().Procedure {
			case dentalv1connect.PatientPortalServiceRequestLoginCodeProcedure, dentalv1connect.PatientPortalServiceLoginProcedure:
				return next(ctx, req)
			}
			token, ok := cookieValue(req.Header(), patientTokenCookie)
			if !ok {
				return nil, fail(connect.CodeUnauthenticated, reasonUnauthenticated)
			}
			var s PatientSession
			err := d.DB.QueryRow(ctx, `
				SELECT id, mobile FROM patient_sessions
				WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > $2`,
				secure.HashToken(token), d.Now(),
			).Scan(&s.ID, &s.Mobile)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fail(connect.CodeUnauthenticated, reasonUnauthenticated)
			}
			if err != nil {
				return nil, internal(err)
			}
			return next(context.WithValue(ctx, patientSessionKey{}, s), req)
		}
	}
}

// patientSessionFrom returns the session set by PatientSessionInterceptor.
func patientSessionFrom(ctx context.Context) PatientSession {
	s, ok := ctx.Value(patientSessionKey{}).(PatientSession)
	if !ok {
		panic("patientSessionFrom called on a procedure without PatientSessionInterceptor")
	}
	return s
}

// portalPatientID is the id that stands for a patient in a session (see PortalPatient.id in
// patient_portal.proto).
func portalPatientID(session PatientSession, patientID pgtype.UUID) []byte {
	mac := hmac.New(sha256.New, session.ID.Bytes[:])
	mac.Write(patientID.Bytes[:])
	return mac.Sum(nil)[:16]
}

// patientAccount is the name of a mobile number for Attempts. Not the number itself:
// Attempts writes the name to the log.
func patientAccount(mobile string) string {
	return "patient:" + hex.EncodeToString(secure.HashToken(mobile)[:8])
}

// RequestLoginCode sends nothing yet: the only code is the test code.
func (s *PatientPortalService) RequestLoginCode(_ context.Context, _ *dentalv1.RequestLoginCodeRequest) (*dentalv1.RequestLoginCodeResponse, error) {
	if s.d.PatientLoginTestCode == "" {
		return nil, fail(connect.CodeFailedPrecondition, reasonSMSUnavailable)
	}
	return &dentalv1.RequestLoginCodeResponse{}, nil
}

func (s *PatientPortalService) Login(ctx context.Context, req *dentalv1.PatientPortalServiceLoginRequest) (*dentalv1.PatientPortalServiceLoginResponse, error) {
	if s.d.PatientLoginTestCode == "" {
		return nil, fail(connect.CodeFailedPrecondition, reasonSMSUnavailable)
	}
	now := s.d.Now()
	account := patientAccount(req.GetMobile())
	if err := s.d.Attempts.check(ctx, account, now); err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(req.GetCode()), []byte(s.d.PatientLoginTestCode)) != 1 {
		s.d.Attempts.failed(ctx, account, now)
		return nil, fail(connect.CodeUnauthenticated, reasonInvalidLoginCode)
	}
	s.d.Attempts.succeeded(account)

	token, tokenHash := secure.NewToken()
	expires := now.Add(patientSessionTTL)
	if _, err := s.d.DB.Exec(ctx, `
		INSERT INTO patient_sessions (token_hash, mobile, created_at, expires_at) VALUES ($1, $2, $3, $4)`,
		tokenHash, req.GetMobile(), now, expires); err != nil {
		return nil, internal(err)
	}
	if err := setCookie(ctx, patientCookie(token, int(patientSessionTTL/time.Second))); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceLoginResponse{SessionExpiresAt: timestamppb.New(expires)}, nil
}

func (s *PatientPortalService) Logout(ctx context.Context, _ *dentalv1.PatientPortalServiceLogoutRequest) (*dentalv1.PatientPortalServiceLogoutResponse, error) {
	session := patientSessionFrom(ctx)
	if err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE patient_sessions SET revoked_at = $2 WHERE id = $1`, session.ID, s.d.Now()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM patient_push_subscriptions WHERE session_id = $1`, session.ID)
		return err
	}); err != nil {
		return nil, internal(err)
	}
	if err := setCookie(ctx, patientCookie("", -1)); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceLogoutResponse{}, nil
}

func (s *PatientPortalService) GetProfile(ctx context.Context, _ *dentalv1.PatientPortalServiceGetProfileRequest) (*dentalv1.PatientPortalServiceGetProfileResponse, error) {
	session := patientSessionFrom(ctx)
	rows, err := s.d.DB.Query(ctx, `
		SELECT id, first_name, last_name FROM patients
		WHERE phone = ANY($1) ORDER BY first_name, last_name, id`, mobileSpellings(session.Mobile))
	if err != nil {
		return nil, internal(err)
	}
	patients, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.PortalPatient, error) {
		var id pgtype.UUID
		p := &dentalv1.PortalPatient{}
		err := row.Scan(&id, &p.FirstName, &p.LastName)
		p.Id = portalPatientID(session, id)
		return p, err
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceGetProfileResponse{Mobile: session.Mobile, Patients: patients}, nil
}

func (s *PatientPortalService) ListAppointments(ctx context.Context, _ *dentalv1.PatientPortalServiceListAppointmentsRequest) (*dentalv1.PatientPortalServiceListAppointmentsResponse, error) {
	session := patientSessionFrom(ctx)
	rows, err := s.d.DB.Query(ctx, `
		SELECT a.id, a.patient_id, a.scheduled_at, a.status, coalesce(d.full_name, ''), c.name, c.phone, c.city, c.address, c.latitude, c.longitude
		FROM patients p
		JOIN appointments a ON a.patient_id = p.id
		JOIN clinics c ON c.id = a.clinic_id
		LEFT JOIN users d ON d.id = a.doctor_id
		WHERE p.phone = ANY($1) AND a.deleted_at IS NULL
		ORDER BY a.scheduled_at DESC, a.id LIMIT $2`, mobileSpellings(session.Mobile), maxPortalAppointments)
	if err != nil {
		return nil, internal(err)
	}
	appointments, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.PortalAppointment, error) {
		var id, patientID pgtype.UUID
		var scheduledAt time.Time
		var status string
		var latitude, longitude pgtype.Float8
		a := &dentalv1.PortalAppointment{}
		err := row.Scan(&id, &patientID, &scheduledAt, &status, &a.DoctorName, &a.ClinicName, &a.ClinicPhone, &a.ClinicCity, &a.ClinicAddress,
			&latitude, &longitude)
		a.Id, a.PatientId, a.ScheduledAt = uuidBytes(id), portalPatientID(session, patientID), timestamppb.New(scheduledAt)
		a.Status = appointmentStatusFromName(status)
		if latitude.Valid && longitude.Valid {
			a.ClinicLocation = &dentalv1.GeoLocation{Latitude: latitude.Float64, Longitude: longitude.Float64}
		}
		return a, err
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceListAppointmentsResponse{Appointments: appointments}, nil
}

func (s *PatientPortalService) GetRecord(ctx context.Context, req *dentalv1.PatientPortalServiceGetRecordRequest) (*dentalv1.PatientPortalServiceGetRecordResponse, error) {
	patient, err := portalPatient(ctx, s.d.DB, req.GetPatientId())
	if err != nil {
		return nil, err
	}
	patientID := optionalUUID(patient.GetId())
	res := &dentalv1.PatientPortalServiceGetRecordResponse{Patient: portalPatientDetails(patient)}

	treatments, err := patientTreatments(ctx, s.d.DB, patientID)
	if err != nil {
		return nil, internal(err)
	}
	for _, e := range treatments {
		t := e.GetTreatment()
		res.Treatments = append(res.Treatments, &dentalv1.PortalTreatment{
			Id: t.GetId(), PerformedAt: t.GetPerformedAt(), TreatmentTypeName: e.GetTreatmentTypeName(),
			Procedure: t.GetProcedure(), Tooth: t.GetTooth(), Notes: t.GetNotes(),
			PerformedByName: e.GetPerformedByName(), ClinicName: e.GetClinicName(), ClinicCity: e.GetClinicCity(),
		})
	}

	alerts, err := currentMedicalAlerts(ctx, s.d.DB, patientID)
	if err != nil {
		return nil, internal(err)
	}
	for _, a := range alerts {
		res.MedicalAlerts = append(res.MedicalAlerts, portalMedicalAlert(a))
	}

	rows, err := s.d.DB.Query(ctx, `
		SELECT `+toothColumns+` FROM patient_teeth t WHERE t.patient_id = $1 ORDER BY t.number`, patientID)
	if err != nil {
		return nil, internal(err)
	}
	res.Teeth, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.PortalTooth, error) {
		t, err := scanTooth(row)
		return &dentalv1.PortalTooth{
			Number: t.GetNumber(), Status: t.GetStatus(), Caries: t.GetCaries(), Filled: t.GetFilled(),
			RootCanal: t.GetRootCanal(), Crown: t.GetCrown(), MesialTilt: t.GetMesialTilt(),
			BuccalTilt: t.GetBuccalTilt(), Depth: t.GetDepth(), Notes: t.GetNotes(),
		}, err
	})
	if err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// UpdateDetails is a synced write like those of SyncService.Push: it holds syncWriteLock, so
// no clinic changes the patient between reading and writing them, and takes a new revision,
// so every clinic that has the patient pulls the change.
func (s *PatientPortalService) UpdateDetails(ctx context.Context, req *dentalv1.PatientPortalServiceUpdateDetailsRequest) (*dentalv1.PatientPortalServiceUpdateDetailsResponse, error) {
	if date := req.GetBirthDate(); date != "" {
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
		}
	}

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(syncWriteLock)); err != nil {
		return nil, internal(err)
	}
	stored, err := portalPatient(ctx, tx, req.GetPatientId())
	if err != nil {
		return nil, err
	}

	p := proto.CloneOf(stored)
	setIfSent(&p.FirstName, req.FirstName)
	setIfSent(&p.LastName, req.LastName)
	setIfSent(&p.BirthDate, req.BirthDate)
	setIfSent(&p.Gender, req.Gender)
	setIfSent(&p.BloodType, req.BloodType)
	setIfSent(&p.FatherName, req.FatherName)
	setIfSent(&p.Landline, req.Landline)
	setIfSent(&p.Email, req.Email)
	setIfSent(&p.Address, req.Address)
	setIfSent(&p.SupplementaryInsurance, req.SupplementaryInsurance)
	res := &dentalv1.PatientPortalServiceUpdateDetailsResponse{Patient: portalPatientDetails(p)}
	if proto.Equal(p, stored) {
		return res, nil
	}

	// The time is read while holding the lock, so it is never before the stored change's.
	// Without updated_by and updated_in: nobody in a clinic made the change.
	if _, err := tx.Exec(ctx, `
		UPDATE patients SET
			first_name = $2, last_name = $3, birth_date = $4, gender = $5, blood_type = $6, father_name = $7,
			landline = $8, email = $9, address = $10, supplementary_insurance = $11,
			updated_at = $12, updated_by = NULL, updated_in = NULL, revision = nextval('sync_revision_seq')
		WHERE id = $1`,
		optionalUUID(p.GetId()), p.GetFirstName(), p.GetLastName(), p.GetBirthDate(), genderNames[p.GetGender()],
		bloodTypeNames[p.GetBloodType()], p.GetFatherName(), p.GetLandline(), p.GetEmail(), p.GetAddress(),
		p.GetSupplementaryInsurance(), s.d.Now(),
	); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

// SaveMedicalAlert is a synced write like UpdateDetails. The version it records has no
// recorder, clinic or installation: that is how it is told from a clinic's.
func (s *PatientPortalService) SaveMedicalAlert(ctx context.Context, req *dentalv1.PatientPortalServiceSaveMedicalAlertRequest) (*dentalv1.PatientPortalServiceSaveMedicalAlertResponse, error) {
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(syncWriteLock)); err != nil {
		return nil, internal(err)
	}
	patient, err := portalPatient(ctx, tx, req.GetPatientId())
	if err != nil {
		return nil, err
	}
	patientID := optionalUUID(patient.GetId())
	// Read while holding the lock, so the version is the latest recorded.
	now := s.d.Now()

	id := secure.RandomBytes(16)
	a := &dentalv1.MedicalAlert{
		Id: id, EntryId: id, Category: req.GetCategory(), Severity: req.GetSeverity(),
		Title: req.GetTitle(), Details: req.GetDetails(), RecordedAt: timestamppb.New(now),
	}
	if len(req.GetAlertId()) > 0 {
		replaced, err := currentPortalAlert(ctx, tx, patientID, req.GetAlertId())
		if err != nil {
			return nil, err
		}
		if replaced.GetCategory() == a.GetCategory() && replaced.GetSeverity() == a.GetSeverity() &&
			replaced.GetTitle() == a.GetTitle() && replaced.GetDetails() == a.GetDetails() {
			return &dentalv1.PatientPortalServiceSaveMedicalAlertResponse{Alert: portalMedicalAlert(replaced)}, nil
		}
		a.EntryId, a.ReplacesId = replaced.GetEntryId(), replaced.GetId()
	}

	var recent int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM medical_alerts WHERE patient_id = $1 AND recorded_by IS NULL AND recorded_at > $2`,
		patientID, now.Add(-portalAlertWindow)).Scan(&recent); err != nil {
		return nil, internal(err)
	}
	if recent >= maxPortalAlertVersions {
		return nil, fail(connect.CodeResourceExhausted, reasonTooManyChanges)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO medical_alerts (id, entry_id, replaces_id, patient_id, category, severity, title, details, recorded_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		optionalUUID(a.GetId()), optionalUUID(a.GetEntryId()), optionalUUID(a.GetReplacesId()), patientID,
		alertCategoryNames[a.GetCategory()], alertSeverityNames[a.GetSeverity()], a.GetTitle(), a.GetDetails(), now,
	); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceSaveMedicalAlertResponse{Alert: portalMedicalAlert(a)}, nil
}

// currentPortalAlert is the alert of a patient whose current version has this id.
func currentPortalAlert(ctx context.Context, q querier, patientID pgtype.UUID, id []byte) (*dentalv1.MedicalAlert, error) {
	current, err := currentMedicalAlerts(ctx, q, patientID)
	if err != nil {
		return nil, internal(err)
	}
	for _, a := range current {
		if bytes.Equal(a.GetId(), id) {
			return a, nil
		}
	}
	var known bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM medical_alerts WHERE id = $1 AND patient_id = $2)`,
		optionalUUID(id), patientID).Scan(&known); err != nil {
		return nil, internal(err)
	}
	if known {
		return nil, fail(connect.CodeFailedPrecondition, reasonAlertChanged)
	}
	return nil, fail(connect.CodeNotFound, reasonAlertNotFound)
}

func portalMedicalAlert(a *dentalv1.MedicalAlert) *dentalv1.PortalMedicalAlert {
	return &dentalv1.PortalMedicalAlert{
		Id: a.GetId(), Category: a.GetCategory(), Severity: a.GetSeverity(), Title: a.GetTitle(),
		Details: a.GetDetails(), RecordedAt: a.GetRecordedAt(),
	}
}

// setIfSent sets a field to the value of an optional request field, if the client sent it.
func setIfSent[T any](field, sent *T) {
	if sent != nil {
		*field = *sent
	}
}

func portalPatientDetails(p *dentalv1.Patient) *dentalv1.PortalPatientDetails {
	return &dentalv1.PortalPatientDetails{
		BirthDate: p.GetBirthDate(), Gender: p.GetGender(), BloodType: p.GetBloodType(),
		FatherName: p.GetFatherName(), Phone: p.GetPhone(), Landline: p.GetLandline(),
		Email: p.GetEmail(), Address: p.GetAddress(),
		SupplementaryInsurance: p.GetSupplementaryInsurance(), MedicalNotes: p.GetMedicalNotes(),
	}
}

// portalPatient is the patient that id stands for in the session (portalPatientID), if they
// have the session's number now.
func portalPatient(ctx context.Context, q querier, id []byte) (*dentalv1.Patient, error) {
	session := patientSessionFrom(ctx)
	rows, err := q.Query(ctx,
		`SELECT `+patientColumns+` FROM patients p WHERE p.phone = ANY($1)`, mobileSpellings(session.Mobile))
	if err != nil {
		return nil, internal(err)
	}
	patients, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*dentalv1.Patient, error) { return scanPatient(row) })
	if err != nil {
		return nil, internal(err)
	}
	for _, p := range patients {
		if hmac.Equal(portalPatientID(session, optionalUUID(p.GetId())), id) {
			return p, nil
		}
	}
	return nil, fail(connect.CodeNotFound, reasonPatientNotFound)
}

// mobileSpellings is every way Patient.phone may hold an Iranian mobile number given as
// 09xxxxxxxxx: clinics enter it with or without the country code.
func mobileSpellings(mobile string) []string {
	number := mobile[1:]
	return []string{mobile, number, "98" + number, "+98" + number, "0098" + number}
}
