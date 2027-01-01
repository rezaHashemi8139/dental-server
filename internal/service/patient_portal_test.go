package service

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

const testLoginCode = "123456"

// portal returns a PatientPortalService client that sends the given session token, if any.
func (e *testEnv) portal(token string) dentalv1connect.PatientPortalServiceClient {
	return dentalv1connect.NewPatientPortalServiceClient(e.server.Client(), e.server.URL,
		connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				if token != "" {
					req.Header().Add("Cookie", (&http.Cookie{Name: patientTokenCookie, Value: token}).String())
				}
				return next(ctx, req)
			}
		})))
}

// portalLogin logs a mobile number in and returns the session cookie as the server set it.
func (e *testEnv) portalLogin(mobile string) *http.Cookie {
	e.t.Helper()
	ctx, call := connect.NewClientContext(context.Background())
	if _, err := e.portal("").Login(ctx, &dentalv1.PatientPortalServiceLoginRequest{Mobile: mobile, Code: testLoginCode}); err != nil {
		e.t.Fatal(err)
	}
	return responseCookie(e.t, call.ResponseHeader(), patientTokenCookie)
}

// portalNames is the first names of the patients a session shows.
func (e *testEnv) portalNames(token string) []string {
	e.t.Helper()
	res, err := e.portal(token).GetProfile(context.Background(), &dentalv1.PatientPortalServiceGetProfileRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, p := range res.GetPatients() {
		names = append(names, p.GetFirstName())
	}
	return names
}

// portalIDs is the ids a session has for its patients, by first name.
func (e *testEnv) portalIDs(token string) map[string][]byte {
	e.t.Helper()
	res, err := e.portal(token).GetProfile(context.Background(), &dentalv1.PatientPortalServiceGetProfileRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	ids := map[string][]byte{}
	for _, p := range res.GetPatients() {
		ids[p.GetFirstName()] = p.GetId()
	}
	return ids
}

func TestPatientPortal(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now()
	clinicToken := e.clinicToken(1, "alice")
	alice := e.sync(clinicToken)

	// A family with one number, entered in every spelling, and somebody else.
	var patients []*dentalv1.Patient
	for i, p := range []struct{ name, phone string }{
		{"A", "09121234567"}, {"B", "+989121234567"}, {"C", "989121234567"}, {"D", "00989121234567"}, {"E", "9121234567"},
		{"Other", "09121234568"}, {"None", ""},
	} {
		patient := testPatient(personCode(8000+i), p.name, now.Add(-time.Hour))
		patient.Phone = p.phone
		patients = append(patients, patient)
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: patients}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.portal("").RequestLoginCode(ctx, &dentalv1.RequestLoginCodeRequest{Mobile: "09121234567"}); err != nil {
		t.Fatal(err)
	}
	cookie := e.portalLogin("09121234567")
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Path != "/dental.v1.PatientPortalService/" || cookie.MaxAge != int(patientSessionTTL/time.Second) {
		t.Fatalf("cookie = %v", cookie)
	}
	if got := e.portalNames(cookie.Value); len(got) != 5 || got[0] != "A" || got[4] != "E" {
		t.Fatalf("patients = %v", got)
	}

	// A number that is changed on a patient stops showing them at once.
	patients[0].Phone = "09121234569"
	patients[0].UpdatedAt = testPatient("", "", now).GetUpdatedAt()
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: patients[:1]}); err != nil {
		t.Fatal(err)
	}
	if got := e.portalNames(cookie.Value); len(got) != 4 {
		t.Fatalf("patients after the change = %v", got)
	}

	// A number no patient has logs in too, and sees nobody: nothing tells it apart before.
	if got := e.portalNames(e.portalLogin("09350000000").Value); len(got) != 0 {
		t.Fatalf("patients of an unknown number = %v", got)
	}

	// Sessions of the portal and of the apps do not work for each other.
	getProfile := func(token string) error {
		_, err := e.portal(token).GetProfile(ctx, &dentalv1.PatientPortalServiceGetProfileRequest{})
		return err
	}
	wantCode(t, getProfile(""), connect.CodeUnauthenticated, reasonUnauthenticated)
	wantCode(t, getProfile(clinicToken), connect.CodeUnauthenticated, reasonUnauthenticated)
	_, err := e.sync(cookie.Value).Pull(ctx, &dentalv1.PullRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)

	// A session ends on logout, and by itself.
	other := e.portalLogin("09121234567")
	if _, err := e.portal(cookie.Value).Logout(ctx, &dentalv1.PatientPortalServiceLogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, getProfile(cookie.Value), connect.CodeUnauthenticated, reasonUnauthenticated)
	if err := getProfile(other.Value); err != nil {
		t.Fatalf("another session of the number: %v", err)
	}
	e.deps.Now = func() time.Time { return now.Add(patientSessionTTL + time.Minute) }
	wantCode(t, getProfile(other.Value), connect.CodeUnauthenticated, reasonUnauthenticated)
}

func TestPatientPortalLoginRefused(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	login := func(mobile, code string) error {
		_, err := e.portal("").Login(ctx, &dentalv1.PatientPortalServiceLoginRequest{Mobile: mobile, Code: code})
		return err
	}

	// Without the test code nobody can log in: no code can be sent.
	_, err := e.portal("").RequestLoginCode(ctx, &dentalv1.RequestLoginCodeRequest{Mobile: "09121234567"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonSMSUnavailable)
	wantCode(t, login("09121234567", testLoginCode), connect.CodeFailedPrecondition, reasonSMSUnavailable)

	e.deps.PatientLoginTestCode = testLoginCode
	for _, mobile := range []string{"", "9121234567", "+989121234567", "02188776655", "0912123456", "091212345678", "۰۹۱۲۱۲۳۴۵۶۷"} {
		wantCode(t, login(mobile, testLoginCode), connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	for _, code := range []string{"", "12345", "1234567", "12345a"} {
		wantCode(t, login("09121234567", code), connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	// After too many wrong codes the right one does not work either, for this number only.
	for range e.deps.Attempts.PerAccount {
		wantCode(t, login("09121234567", "000000"), connect.CodeUnauthenticated, reasonInvalidLoginCode)
	}
	wantCode(t, login("09121234567", testLoginCode), connect.CodeResourceExhausted, reasonTooManyAttempts)
	if err := login("09121234568", testLoginCode); err != nil {
		t.Fatalf("another number: %v", err)
	}
	if n := e.count(`patient_sessions`); n != 1 {
		t.Fatalf("%d sessions, want 1", n)
	}
}

func TestPatientPortalAppointments(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now()
	push := func(clinic dentalv1connect.SyncServiceClient, req *dentalv1.PushRequest) {
		t.Helper()
		if _, err := clinic.Push(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	patient := func(n int, name, phone string) *dentalv1.Patient {
		p := testPatient(personCode(n), name, now.Add(-time.Hour))
		p.Phone = phone
		return p
	}
	list := func(token string) ([]*dentalv1.PortalAppointment, error) {
		res, err := e.portal(token).ListAppointments(ctx, &dentalv1.PatientPortalServiceListAppointmentsRequest{})
		return res.GetAppointments(), err
	}
	alice, bob := e.sync(e.clinicToken(1, "alice")), e.sync(e.clinicToken(2, "bob"))

	// Two patients with one number, at two clinics, and somebody else.
	parent, child := patient(8100, "Parent", "09121234567"), patient(8101, "Child", "+989121234567")
	other := patient(8102, "Other", "09121234568")
	past := testAppointment(1, parent, now.Add(-24*time.Hour), now)
	past.DoctorId, past.Status = e.userID("alice"), dentalv1.AppointmentStatus_APPOINTMENT_STATUS_DONE
	canceled := testAppointment(2, parent, now.Add(time.Hour), now)
	canceled.DeletedAt = timestamppb.New(now)
	push(alice, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{parent, other}, Appointments: []*dentalv1.Appointment{
		past, canceled, testAppointment(3, other, now.Add(2*time.Hour), now),
	}})
	next := testAppointment(4, child, now.Add(48*time.Hour), now)
	push(bob, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{child}, Appointments: []*dentalv1.Appointment{next}})

	if _, err := e.deps.DB.Exec(ctx, `UPDATE clinics SET latitude = NULL, longitude = NULL WHERE name = 'Clinic bob'`); err != nil {
		t.Fatal(err)
	}

	token := e.portalLogin("09121234567").Value
	ids := e.portalIDs(token)
	got, err := list(token)
	if err != nil || len(got) != 2 {
		t.Fatalf("appointments = %v, %v", got, err)
	}
	if a := got[0]; !bytes.Equal(a.GetId(), next.GetId()) || !bytes.Equal(a.GetPatientId(), ids["Child"]) ||
		a.GetStatus() != dentalv1.AppointmentStatus_APPOINTMENT_STATUS_SCHEDULED || a.GetDoctorName() != "" || a.GetClinicName() != "Clinic bob" ||
		a.GetClinicLocation() != nil {
		t.Errorf("next appointment = %v", a)
	}
	if a := got[1]; !bytes.Equal(a.GetId(), past.GetId()) || !bytes.Equal(a.GetPatientId(), ids["Parent"]) ||
		a.GetStatus() != dentalv1.AppointmentStatus_APPOINTMENT_STATUS_DONE || a.GetDoctorName() != "Dr. alice" ||
		a.GetClinicName() != "Clinic alice" || a.GetClinicPhone() != "02112345678" || a.GetClinicCity() == "" || a.GetClinicAddress() != "1 Test Street" ||
		a.GetClinicLocation().GetLatitude() != 35.6892 || a.GetClinicLocation().GetLongitude() != 51.3890 ||
		a.GetScheduledAt().AsTime().Sub(past.GetScheduledAt().AsTime()).Abs() > time.Millisecond {
		t.Errorf("past appointment = %v", a)
	}
	if got, err := list(e.portalLogin("09350000000").Value); err != nil || len(got) != 0 {
		t.Fatalf("appointments of an unknown number = %v, %v", got, err)
	}

	// With the number, the appointments of a patient are gone from the session too.
	parent.Phone, parent.UpdatedAt = "09121234569", timestamppb.New(now)
	push(alice, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{parent}})
	if got, err := list(token); err != nil || len(got) != 1 {
		t.Fatalf("appointments after the change = %v, %v", got, err)
	}

	// At most maxPortalAppointments, the latest ones.
	var many []*dentalv1.Appointment
	for i := range maxPortalAppointments {
		many = append(many, testAppointment(byte(10+i), child, now.Add(time.Duration(i+72)*time.Hour), now))
	}
	push(bob, &dentalv1.PushRequest{Appointments: many})
	got, err = list(token)
	if err != nil || len(got) != maxPortalAppointments || !bytes.Equal(got[0].GetId(), many[len(many)-1].GetId()) {
		t.Fatalf("%d appointments, %v", len(got), err)
	}

	// Only with a session that is open.
	_, err = list("")
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	expiring := e.portalLogin("09121234567").Value
	if _, err := e.portal(token).Logout(ctx, &dentalv1.PatientPortalServiceLogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	_, err = list(token)
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	e.deps.Now = func() time.Time { return now.Add(patientSessionTTL + time.Minute) }
	_, err = list(expiring)
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
}

func TestPatientPortalRecord(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)
	record := func(token string, id []byte) (*dentalv1.PatientPortalServiceGetRecordResponse, error) {
		return e.portal(token).GetRecord(ctx, &dentalv1.PatientPortalServiceGetRecordRequest{PatientId: id})
	}
	alice := e.sync(e.clinicToken(1, "alice"))
	aliceID := e.userID("alice")

	sara := testPatient(personCode(8200), "Sara", now.Add(-time.Hour))
	sara.Phone, sara.Landline, sara.Email, sara.Address = "09121234567", "02112345678", "sara@example.com", "2 Test Street"
	sara.BirthDate, sara.BloodType, sara.FatherName = "1990-01-02", dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE, "Ali"
	sara.SupplementaryInsurance, sara.MedicalNotes = "Insurance", "Asthma"
	empty := testPatient(personCode(8201), "Empty", now.Add(-time.Hour))
	empty.Phone = "09121234567"
	other := testPatient(personCode(8202), "Other", now.Add(-time.Hour))
	other.Phone = "09121234568"

	older, newer := testTreatment(1, sara, "Filling", now.Add(-2*time.Hour)), testTreatment(2, sara, "Crown", now.Add(-time.Hour))
	newer.PerformedBy, newer.Notes, newer.RecordedBy = aliceID, "Come back in a year", aliceID
	deleted := testTreatment(3, sara, "Mistake", now.Add(-time.Hour))
	deleted.DeletedAt = timestamppb.New(now)
	removed := testAlert(5, 4, 4, sara, aliceID, "Removed", now.Add(-time.Hour))
	removed.Removed = true
	tooth := testTooth(sara, 36, now.Add(-time.Hour))
	tooth.Status, tooth.Caries, tooth.Filled = dentalv1.ToothStatus_TOOTH_STATUS_IMPLANT, true, true
	tooth.RootCanal, tooth.Crown, tooth.MesialTilt, tooth.BuccalTilt, tooth.Depth, tooth.Notes = true, true, -10, 5, 12, "Check"
	res, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients:   []*dentalv1.Patient{sara, empty, other},
		Treatments: []*dentalv1.Treatment{older, newer, deleted, testTreatment(4, other, "Other", now)},
		MedicalAlerts: []*dentalv1.MedicalAlert{
			testAlert(1, 1, 0, sara, aliceID, "Old title", now.Add(-3*time.Hour)),
			testAlert(2, 1, 1, sara, aliceID, "Penicillin", now.Add(-2*time.Hour)),
			testAlert(4, 4, 0, sara, aliceID, "Removed", now.Add(-2*time.Hour)), removed,
		},
		Teeth: []*dentalv1.PatientTooth{tooth, testTooth(sara, 11, now.Add(-time.Hour))},
	})
	if err != nil || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}

	token := e.portalLogin("09121234567").Value
	ids := e.portalIDs(token)
	got, err := record(token, ids["Sara"])
	if err != nil {
		t.Fatal(err)
	}
	if want := (&dentalv1.PortalPatientDetails{
		BirthDate: "1990-01-02", Gender: dentalv1.Gender_GENDER_FEMALE, BloodType: dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE,
		FatherName: "Ali", Phone: "09121234567", Landline: "02112345678", Email: "sara@example.com", Address: "2 Test Street",
		SupplementaryInsurance: "Insurance", MedicalNotes: "Asthma",
	}); !equalMessages(got.GetPatient(), want) {
		t.Errorf("patient = %v, want %v", got.GetPatient(), want)
	}
	if len(got.GetTreatments()) != 2 || !bytes.Equal(got.GetTreatments()[1].GetId(), older.GetId()) || got.GetTreatments()[1].GetPerformedByName() != "" {
		t.Fatalf("treatments = %v", got.GetTreatments())
	}
	if tr := got.GetTreatments()[0]; !bytes.Equal(tr.GetId(), newer.GetId()) || !tr.GetPerformedAt().AsTime().Equal(newer.GetPerformedAt().AsTime()) ||
		tr.GetTreatmentTypeName() == "" || tr.GetProcedure() != "Crown" || tr.GetTooth() != "36" || tr.GetNotes() != "Come back in a year" ||
		tr.GetPerformedByName() != "Dr. alice" || tr.GetClinicName() != "Clinic alice" || tr.GetClinicCity() == "" {
		t.Errorf("treatment = %v", tr)
	}
	if len(got.GetMedicalAlerts()) != 1 || !equalMessages(got.GetMedicalAlerts()[0], &dentalv1.PortalMedicalAlert{
		Id: alertID(2), Category: dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY,
		Severity: dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_WARNING, Title: "Penicillin",
		RecordedAt: timestamppb.New(now.Add(-2 * time.Hour)),
	}) {
		t.Errorf("alerts = %v", got.GetMedicalAlerts())
	}
	if len(got.GetTeeth()) != 2 || got.GetTeeth()[0].GetNumber() != 11 || !equalMessages(got.GetTeeth()[1], &dentalv1.PortalTooth{
		Number: 36, Status: dentalv1.ToothStatus_TOOTH_STATUS_IMPLANT, Caries: true, Filled: true, RootCanal: true, Crown: true,
		MesialTilt: -10, BuccalTilt: 5, Depth: 12, Notes: "Check",
	}) {
		t.Errorf("teeth = %v", got.GetTeeth())
	}

	// Nothing recorded, nothing shown.
	if got, err := record(token, ids["Empty"]); err != nil || len(got.GetTreatments())+len(got.GetMedicalAlerts())+len(got.GetTeeth()) != 0 {
		t.Errorf("record of a patient without any = %v, %v", got, err)
	}

	// The ids are the session's own: not Patient.id, and another session's do not work, nor
	// does another number's patient. All are refused alike.
	otherToken := e.portalLogin("09121234568").Value
	again := e.portalLogin("09121234567").Value
	for name, id := range map[string][]byte{
		"Patient.id": sara.GetId(), "another number": e.portalIDs(otherToken)["Other"], "its Patient.id": other.GetId(),
		"another session": e.portalIDs(again)["Sara"], "unknown": make([]byte, 16),
	} {
		t.Log(name)
		_, err := record(token, id)
		wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	}
	_, err = record("", ids["Sara"])
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)

	// A number that a clinic changes closes the record at once.
	sara.Phone, sara.UpdatedAt = "09121234569", timestamppb.New(now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	_, err = record(token, ids["Sara"])
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
}

func TestPatientPortalUpdateDetails(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)
	e.deps.Now = func() time.Time { return now }
	type request = dentalv1.PatientPortalServiceUpdateDetailsRequest
	update := func(token string, req *request) (*dentalv1.PortalPatientDetails, error) {
		res, err := e.portal(token).UpdateDetails(ctx, req)
		return res.GetPatient(), err
	}
	alice, bob := e.sync(e.clinicToken(1, "alice")), e.sync(e.clinicToken(2, "bob"))
	push := func(clinic dentalv1connect.SyncServiceClient, patients ...*dentalv1.Patient) {
		t.Helper()
		if res, err := clinic.Push(ctx, &dentalv1.PushRequest{Patients: patients}); err != nil || len(res.GetRejected()) != 0 {
			t.Fatalf("push: %v, %v", res, err)
		}
	}
	// pull is the patients a clinic receives after a revision, and the next one.
	pull := func(clinic dentalv1connect.SyncServiceClient, since int64) ([]*dentalv1.Patient, int64) {
		t.Helper()
		res, err := clinic.Pull(ctx, &dentalv1.PullRequest{SinceRevision: since})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetPatients(), res.GetRevision()
	}

	sara := testPatient(personCode(8300), "Sara", now.Add(-2*time.Hour))
	sara.Phone, sara.Landline, sara.Address, sara.MedicalNotes = "09121234567", "02112345678", "2 Test Street", "Asthma"
	other := testPatient(personCode(8301), "Other", now.Add(-2*time.Hour))
	other.Phone = "09121234568"
	push(alice, sara, other)
	push(bob, sara)
	_, aliceRevision := pull(alice, 0)
	_, bobRevision := pull(bob, 0)

	token := e.portalLogin("09121234567").Value
	id := e.portalIDs(token)["Sara"]

	// A clinic changes the address while the patient's form is open: it stays, as the
	// patient does not send it.
	sara.Address, sara.UpdatedAt = "3 Test Street", timestamppb.New(now.Add(-time.Hour))
	push(alice, sara)
	got, err := update(token, &request{
		PatientId: id, FirstName: proto.String("سارا"), LastName: proto.String("Karimi Rad"), BirthDate: proto.String("1990-01-02"),
		Gender: dentalv1.Gender_GENDER_MALE.Enum(), BloodType: dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE.Enum(),
		FatherName: proto.String("Ali"), Landline: proto.String(""), Email: proto.String("sara@example.com"),
		SupplementaryInsurance: proto.String("Insurance"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := (&dentalv1.PortalPatientDetails{
		BirthDate: "1990-01-02", Gender: dentalv1.Gender_GENDER_MALE, BloodType: dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE,
		FatherName: "Ali", Phone: "09121234567", Email: "sara@example.com", Address: "3 Test Street",
		SupplementaryInsurance: "Insurance", MedicalNotes: "Asthma",
	}); !equalMessages(got, want) {
		t.Errorf("details = %v, want %v", got, want)
	}

	// Every clinic that has the patient receives it as the latest change, and only this patient.
	want := proto.CloneOf(sara)
	want.FirstName, want.LastName, want.BirthDate, want.Gender = "سارا", "Karimi Rad", "1990-01-02", dentalv1.Gender_GENDER_MALE
	want.BloodType, want.FatherName, want.Landline = dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE, "Ali", ""
	want.Email, want.SupplementaryInsurance, want.UpdatedAt = "sara@example.com", "Insurance", timestamppb.New(now)
	patients, aliceRevision := pull(alice, aliceRevision)
	if len(patients) != 1 || !equalMessages(patients[0], want) {
		t.Errorf("alice pulled %v, want %v", patients, want)
	}
	if patients, _ := pull(bob, bobRevision); len(patients) != 1 || !equalMessages(patients[0], want) {
		t.Errorf("bob pulled %v, want %v", patients, want)
	}
	if n := e.count(`patients WHERE first_name = 'سارا' AND updated_by IS NULL AND updated_in IS NULL`); n != 1 {
		t.Error("the change is recorded as made by a clinic")
	}

	// An older change of a clinic loses, a later one wins.
	sara.Address, sara.UpdatedAt = "4 Test Street", timestamppb.New(now.Add(-time.Minute))
	push(alice, sara)
	if got, err := update(token, &request{PatientId: id}); err != nil || got.GetAddress() != "3 Test Street" || got.GetFatherName() != "Ali" {
		t.Errorf("details after an older change = %v, %v", got, err)
	}

	// What changes nothing is not sent to the clinics again.
	if _, err := update(token, &request{PatientId: id, FatherName: proto.String("Ali")}); err != nil {
		t.Fatal(err)
	}
	if patients, _ := pull(alice, aliceRevision); len(patients) != 0 {
		t.Errorf("pulled without a change: %v", patients)
	}

	// Every optional detail can be removed.
	got, err = update(token, &request{
		PatientId: id, BirthDate: proto.String(""), Gender: dentalv1.Gender_GENDER_UNSPECIFIED.Enum(),
		BloodType: dentalv1.BloodType_BLOOD_TYPE_UNSPECIFIED.Enum(), FatherName: proto.String(""), Email: proto.String(""),
		Address: proto.String(""), SupplementaryInsurance: proto.String(""),
	})
	if err != nil || !equalMessages(got, &dentalv1.PortalPatientDetails{Phone: "09121234567", MedicalNotes: "Asthma"}) {
		t.Errorf("details after removing = %v, %v", got, err)
	}

	for name, req := range map[string]*request{
		"no first name": {FirstName: proto.String("")}, "blank last name": {LastName: proto.String(" ")},
		"untrimmed name": {FirstName: proto.String("Sara ")}, "two lines": {FirstName: proto.String("Sa\nra")},
		"long name":  {LastName: proto.String(strings.Repeat("a", 101))},
		"birth date": {BirthDate: proto.String("1990/01/02")}, "no such date": {BirthDate: proto.String("1990-02-30")},
		"gender": {Gender: dentalv1.Gender(9).Enum()}, "blood type": {BloodType: dentalv1.BloodType(99).Enum()},
		"father's name": {FatherName: proto.String(strings.Repeat("a", 101))}, "landline": {Landline: proto.String("123")},
		"email": {Email: proto.String("sara")}, "address": {Address: proto.String(strings.Repeat("a", 501))},
		"insurance": {SupplementaryInsurance: proto.String(strings.Repeat("a", 101))},
	} {
		t.Log(name)
		req.PatientId = id
		_, err := update(token, req)
		wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	// Only the session's own patients, as in GetRecord.
	otherToken := e.portalLogin("09121234568").Value
	for name, id := range map[string][]byte{
		"Patient.id": sara.GetId(), "another number": e.portalIDs(otherToken)["Other"], "its Patient.id": other.GetId(),
	} {
		t.Log(name)
		_, err := update(token, &request{PatientId: id, FirstName: proto.String("Changed")})
		wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	}
	_, err = update("", &request{PatientId: id, FirstName: proto.String("Changed")})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	sara.Phone, sara.UpdatedAt = "09121234569", timestamppb.New(now.Add(time.Minute))
	e.deps.Now = func() time.Time { return now.Add(time.Hour) }
	push(alice, sara)
	_, err = update(token, &request{PatientId: id, FirstName: proto.String("Changed")})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	if n := e.count(`patients WHERE first_name = 'Changed'`); n != 0 {
		t.Errorf("%d patients changed by refused calls", n)
	}
}

func TestPatientPortalSaveMedicalAlert(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)
	e.deps.Now = func() time.Time { return now }
	type request = dentalv1.PatientPortalServiceSaveMedicalAlertRequest
	const allergy, condition = dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY, dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_CONDITION
	const warning, critical = dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_WARNING, dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL
	// save sends a WARNING unless the request has a severity.
	save := func(token string, req *request) (*dentalv1.PortalMedicalAlert, error) {
		if req.Severity == 0 {
			req.Severity = warning
		}
		res, err := e.portal(token).SaveMedicalAlert(ctx, req)
		return res.GetAlert(), err
	}
	alice, bob := e.sync(e.clinicToken(1, "alice")), e.sync(e.clinicToken(2, "bob"))
	aliceID := e.userID("alice")
	push := func(clinic dentalv1connect.SyncServiceClient, req *dentalv1.PushRequest) {
		t.Helper()
		if res, err := clinic.Push(ctx, req); err != nil || len(res.GetRejected()) != 0 {
			t.Fatalf("push: %v, %v", res, err)
		}
	}

	sara := testPatient(personCode(8400), "Sara", now.Add(-3*time.Hour))
	sara.Phone = "09121234567"
	other := testPatient(personCode(8401), "Other", now.Add(-3*time.Hour))
	other.Phone = "09121234568"
	penicillin := testAlert(1, 1, 0, sara, aliceID, "Penicillin", now.Add(-2*time.Hour))
	penicillin.Severity = critical
	removed := testAlert(3, 2, 2, sara, aliceID, "Aspirin", now.Add(-time.Hour))
	removed.Removed = true
	push(alice, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara, other}, MedicalAlerts: []*dentalv1.MedicalAlert{
		penicillin, testAlert(2, 2, 0, sara, aliceID, "Aspirin", now.Add(-2*time.Hour)), removed,
		testAlert(4, 4, 0, other, aliceID, "Latex", now.Add(-2*time.Hour)),
	}})
	push(bob, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}})
	aliceRevision, bobRevision := pullAll(t, alice, 0).GetRevision(), pullAll(t, bob, 0).GetRevision()

	token := e.portalLogin("09121234567").Value
	id := e.portalIDs(token)["Sara"]

	// The severity is the one the patient sends, also when it is lower than the clinic's.
	added, err := save(token, &request{PatientId: id, Category: condition, Title: "دیابت", Details: "Type 2", Severity: critical})
	if err != nil {
		t.Fatal(err)
	}
	if !equalMessages(added, &dentalv1.PortalMedicalAlert{
		Id: added.GetId(), Category: condition, Severity: critical, Title: "دیابت", Details: "Type 2", RecordedAt: timestamppb.New(now),
	}) || len(added.GetId()) != 16 {
		t.Errorf("added = %v", added)
	}
	edited, err := save(token, &request{PatientId: id, AlertId: alertID(1), Category: allergy, Title: "Penicillin and amoxicillin"})
	if err != nil || edited.GetSeverity() != warning || bytes.Equal(edited.GetId(), alertID(1)) {
		t.Fatalf("edited = %v, %v", edited, err)
	}
	record, err := e.portal(token).GetRecord(ctx, &dentalv1.PatientPortalServiceGetRecordRequest{PatientId: id})
	if err != nil || len(record.GetMedicalAlerts()) != 2 {
		t.Fatalf("record = %v, %v", record, err)
	}
	for _, a := range record.GetMedicalAlerts() {
		if !equalMessages(a, added) && !equalMessages(a, edited) {
			t.Errorf("alert in the record = %v", a)
		}
	}

	// Every clinic that has the patient receives both, as versions like any other.
	for name, pulled := range map[string][]*dentalv1.MedicalAlert{
		"alice": pullAll(t, alice, aliceRevision).GetMedicalAlerts(), "bob": pullAll(t, bob, bobRevision).GetMedicalAlerts(),
	} {
		if len(pulled) != 2 {
			t.Fatalf("%s pulled %v", name, pulled)
		}
		noRecorder(t, pulled)
		if a := pulled[0]; !bytes.Equal(a.GetEntryId(), added.GetId()) || len(a.GetReplacesId()) != 0 || !bytes.Equal(a.GetPatientId(), sara.GetId()) {
			t.Errorf("%s pulled the new alert as %v", name, a)
		}
		if a := pulled[1]; !bytes.Equal(a.GetId(), edited.GetId()) || !bytes.Equal(a.GetEntryId(), alertID(1)) || !bytes.Equal(a.GetReplacesId(), alertID(1)) ||
			a.GetSeverity() != warning {
			t.Errorf("%s pulled the edit as %v", name, a)
		}
	}

	// The admin panel sees every version, and which ones no clinic recorded.
	res, err := e.admin(e.newAdmin("root")).GetPatient(ctx, &dentalv1.GetPatientRequest{Id: sara.GetId()})
	if err != nil || len(res.GetMedicalAlerts()) != 5 {
		t.Fatalf("admin alerts = %v, %v", res.GetMedicalAlerts(), err)
	}
	for _, r := range res.GetMedicalAlerts() {
		byPatient := bytes.Equal(r.GetAlert().GetId(), added.GetId()) || bytes.Equal(r.GetAlert().GetId(), edited.GetId())
		want := 16
		if byPatient {
			want = 0
		}
		if len(r.GetAlert().GetRecordedBy()) != want || len(r.GetClinicId()) != want || len(r.GetInstallationId()) != want ||
			(r.GetRecordedByName() == "") != byPatient {
			t.Errorf("admin alert = %v", r)
		}
	}

	// What changes nothing records nothing.
	same, err := save(token, &request{PatientId: id, AlertId: edited.GetId(), Category: allergy, Title: "Penicillin and amoxicillin"})
	if err != nil || !equalMessages(same, edited) || e.count(`medical_alerts WHERE recorded_by IS NULL`) != 2 {
		t.Errorf("saved again = %v, %v", same, err)
	}

	// A new severity alone is a change.
	edited, err = save(token, &request{PatientId: id, AlertId: edited.GetId(), Category: allergy, Title: "Penicillin and amoxicillin",
		Severity: dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_INFO})
	if err != nil || edited.GetSeverity() != dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_INFO {
		t.Fatalf("edited severity = %v, %v", edited, err)
	}

	// A version that is not current any more cannot be edited, nor a removed alert, nor
	// another patient's.
	for alert, want := range map[byte]struct {
		code   connect.Code
		reason string
	}{
		1:  {connect.CodeFailedPrecondition, reasonAlertChanged},
		2:  {connect.CodeFailedPrecondition, reasonAlertChanged},
		3:  {connect.CodeFailedPrecondition, reasonAlertChanged},
		4:  {connect.CodeNotFound, reasonAlertNotFound},
		99: {connect.CodeNotFound, reasonAlertNotFound},
	} {
		_, err := save(token, &request{PatientId: id, AlertId: alertID(alert), Category: allergy, Title: "Changed"})
		wantCode(t, err, want.code, want.reason)
	}

	// A clinic edits the patient's version like any other.
	push(bob, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{func() *dentalv1.MedicalAlert {
		a := testAlert(5, 1, 0, sara, e.userID("bob"), "Penicillin, checked", now)
		a.ReplacesId = edited.GetId()
		return a
	}()}})
	_, err = save(token, &request{PatientId: id, AlertId: edited.GetId(), Category: allergy, Title: "Changed"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonAlertChanged)

	for name, req := range map[string]*request{
		"no category": {Title: "Latex"}, "unknown category": {Category: 9, Title: "Latex"}, "no title": {Category: allergy},
		"padded title": {Category: allergy, Title: " Latex"}, "two lines": {Category: allergy, Title: "La\ntex"},
		"long title":   {Category: allergy, Title: strings.Repeat("a", 201)},
		"long details": {Category: allergy, Title: "Latex", Details: strings.Repeat("a", 2001)},
		"alert id":     {Category: allergy, Title: "Latex", AlertId: []byte{1}}, "unknown severity": {Category: allergy, Title: "Latex", Severity: 9},
	} {
		t.Log(name)
		req.PatientId = id
		_, err := save(token, req)
		wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	_, err = e.portal(token).SaveMedicalAlert(ctx, &request{PatientId: id, Category: allergy, Title: "Latex"})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)

	// Only the session's own patients.
	otherToken := e.portalLogin("09121234568").Value
	otherID := e.portalIDs(otherToken)["Other"]
	for name, id := range map[string][]byte{"Patient.id": sara.GetId(), "another number": otherID} {
		t.Log(name)
		_, err := save(token, &request{PatientId: id, Category: allergy, Title: "Changed"})
		wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	}
	_, err = save("", &request{PatientId: id, Category: allergy, Title: "Changed"})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	if n := e.count(`medical_alerts WHERE title = 'Changed'`); n != 0 {
		t.Errorf("%d versions recorded by refused calls", n)
	}

	// At most maxPortalAlertVersions in a day, for each patient on their own.
	for range maxPortalAlertVersions - 3 {
		if _, err := save(token, &request{PatientId: id, Category: allergy, Title: "Latex"}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = save(e.portalLogin("09121234567").Value, &request{PatientId: id, Category: allergy, Title: "Latex"})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	again := e.portalLogin("09121234567").Value
	_, err = save(again, &request{PatientId: e.portalIDs(again)["Sara"], Category: allergy, Title: "Latex"})
	wantCode(t, err, connect.CodeResourceExhausted, reasonTooManyChanges)
	if _, err := save(otherToken, &request{PatientId: otherID, Category: allergy, Title: "Latex"}); err != nil {
		t.Errorf("another patient: %v", err)
	}
	now = now.Add(portalAlertWindow)
	if _, err := save(token, &request{PatientId: id, Category: allergy, Title: "Latex"}); err != nil {
		t.Errorf("a day later: %v", err)
	}
}
