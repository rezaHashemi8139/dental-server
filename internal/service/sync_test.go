package service

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/releases"
)

// The desktop app derives the same id (src-tauri/src/patients.rs, patient_id_matches_the_server).
func TestPatientID(t *testing.T) {
	got := hex.EncodeToString(patientID("0012345679"))
	if got != "3cc05a27428a8621a9efab0ad5d2b80a" {
		t.Fatalf("patientID = %s", got)
	}
}

// clinicToken registers a clinic for a new owner, gives them a subscription and logs them in.
func (e *testEnv) clinicToken(machine byte, owner string) string {
	e.t.Helper()
	inst := e.register(machine, owner)
	e.subscribe(owner, 1, 2, 30)
	login, err := e.login(inst, owner, "Passw0rd-"+owner)
	if err != nil {
		e.t.Fatal(err)
	}
	return login.res.GetSessionToken()
}

func (e *testEnv) sync(token string) dentalv1connect.SyncServiceClient {
	return dentalv1connect.NewSyncServiceClient(e.server.Client(), e.server.URL, connect.WithGRPC(),
		connect.WithInterceptors(bearer(token)))
}

func (e *testEnv) patients(token string) dentalv1connect.PatientServiceClient {
	return dentalv1connect.NewPatientServiceClient(e.server.Client(), e.server.URL, connect.WithGRPC(),
		connect.WithInterceptors(bearer(token)))
}

func testPatient(code, firstName string, updatedAt time.Time) *dentalv1.Patient {
	return &dentalv1.Patient{
		Id:        patientID(code),
		Identity:  personIdentity(code),
		FirstName: firstName,
		LastName:  "Ahmadi",
		Gender:    dentalv1.Gender_GENDER_FEMALE,
		UpdatedAt: timestamppb.New(updatedAt),
	}
}

// testTreatmentTypeID is the treatment type newTestEnv creates for testTreatment.
var testTreatmentTypeID = []byte{0x7e, 0x57, 2, 3, 4, 5, 0x70, 7, 0x80, 9, 10, 11, 12, 13, 14, 15}

func testTreatment(id byte, patient *dentalv1.Patient, procedure string, updatedAt time.Time) *dentalv1.Treatment {
	return &dentalv1.Treatment{
		Id:              []byte{id, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		PatientId:       patient.GetId(),
		PerformedAt:     timestamppb.New(updatedAt.Add(-time.Hour)),
		Tooth:           "36",
		Procedure:       procedure,
		UpdatedAt:       timestamppb.New(updatedAt),
		TreatmentTypeId: testTreatmentTypeID,
	}
}

func pullAll(t *testing.T, client dentalv1connect.SyncServiceClient, since int64) *dentalv1.PullResponse {
	t.Helper()
	all := &dentalv1.PullResponse{Revision: since}
	for range 100 {
		res, err := client.Pull(context.Background(), &dentalv1.PullRequest{SinceRevision: all.GetRevision()})
		if err != nil {
			t.Fatal(err)
		}
		all.Patients = append(all.Patients, res.GetPatients()...)
		all.Treatments = append(all.Treatments, res.GetTreatments()...)
		all.MedicalAlerts = append(all.MedicalAlerts, res.GetMedicalAlerts()...)
		all.Appointments = append(all.Appointments, res.GetAppointments()...)
		all.Suppliers = append(all.Suppliers, res.GetSuppliers()...)
		all.TreatmentTypes = append(all.TreatmentTypes, res.GetTreatmentTypes()...)
		all.Teeth = append(all.Teeth, res.GetTeeth()...)
		all.Revision = res.GetRevision()
		if !res.GetHasMore() {
			return all
		}
	}
	t.Fatal("pull never ended")
	return nil
}

func TestSyncBetweenClinics(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	now := time.Now()

	// Clinic A records a patient and a treatment.
	sara := testPatient(personCode(5000), "Sara", now.Add(-time.Hour))
	filling := testTreatment(1, sara, "Filling", now.Add(-time.Hour))
	res, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{filling}})
	if err != nil || res.GetAccepted() != 2 || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}

	// Clinic B knows the same person, with an older change: taken, but A's details stay.
	older := testPatient(personCode(5000), "S.", now.Add(-2*time.Hour))
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{older}}); err != nil {
		t.Fatal(err)
	}
	b := pullAll(t, bob, 0)
	if len(b.GetPatients()) != 1 || b.GetPatients()[0].GetFirstName() != "Sara" {
		t.Fatalf("B pulled %v", b.GetPatients())
	}
	if len(b.GetTreatments()) != 0 {
		t.Fatal("B received A's treatment: treatments belong to their clinic")
	}
	if got := b.GetPatients()[0].GetIdentity(); got.GetNumber() != personCode(5000) {
		t.Fatalf("identity = %v", got)
	}

	// A newer change from B wins, and A receives it from where it stopped.
	a := pullAll(t, alice, 0)
	if len(a.GetPatients()) != 1 || len(a.GetTreatments()) != 1 {
		t.Fatalf("A pulled %d patients, %d treatments", len(a.GetPatients()), len(a.GetTreatments()))
	}
	newer := testPatient(personCode(5000), "Sarah", now.Add(-time.Minute))
	newer.Phone, newer.Email = "09121234567", "sarah@example.com"
	newer.BloodType = dentalv1.BloodType_BLOOD_TYPE_AB_NEGATIVE
	newer.Landline = "+982188776655"
	newer.SupplementaryInsurance = "Dana"
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{newer}}); err != nil {
		t.Fatal(err)
	}
	next := pullAll(t, alice, a.GetRevision())
	if len(next.GetPatients()) != 1 || next.GetPatients()[0].GetFirstName() != "Sarah" ||
		next.GetPatients()[0].GetEmail() != "sarah@example.com" || len(next.GetTreatments()) != 0 ||
		next.GetPatients()[0].GetBloodType() != dentalv1.BloodType_BLOOD_TYPE_AB_NEGATIVE ||
		next.GetPatients()[0].GetLandline() != "+982188776655" || next.GetPatients()[0].GetSupplementaryInsurance() != "Dana" {
		t.Fatalf("A pulled after B's change: %v", next)
	}
	if again := pullAll(t, alice, next.GetRevision()); len(again.GetPatients())+len(again.GetTreatments()) != 0 {
		t.Fatal("nothing new, but the pull returned records")
	}

	// A change dated in the future counts as made now: it cannot win forever.
	future := testPatient(personCode(5000), "Future", now.Add(24*time.Hour))
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{future}}); err != nil {
		t.Fatal(err)
	}
	latest := testPatient(personCode(5000), "Later", time.Now().Add(time.Second))
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{latest}}); err != nil {
		t.Fatal(err)
	}
	if got := pullAll(t, alice, 0).GetPatients()[0].GetFirstName(); got != "Later" {
		t.Fatalf("first name = %q, want the later change", got)
	}

	// A deletion travels as a tombstone to the clinic's installations.
	deleted := testTreatment(1, sara, "Filling", time.Now())
	deleted.DeletedAt = timestamppb.Now()
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Treatments: []*dentalv1.Treatment{deleted}}); err != nil {
		t.Fatal(err)
	}
	tombstones := pullAll(t, alice, next.GetRevision()).GetTreatments()
	if len(tombstones) != 1 || tombstones[0].GetDeletedAt() == nil {
		t.Fatalf("tombstone = %v", tombstones)
	}
}

func TestSyncRejections(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	now := time.Now()

	sara := testPatient(personCode(5000), "Sara", now)
	alicesTreatment := testTreatment(1, sara, "Filling", now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{alicesTreatment}}); err != nil {
		t.Fatal(err)
	}

	wrongID := testPatient(personCode(5001), "Wrong", now)
	wrongID.Id = sara.GetId()
	stranger := testPatient(personCode(5002), "Stranger", now)
	unknownPatient := testTreatment(2, stranger, "Cleaning", now)
	unknownUser := testTreatment(3, sara, "Cleaning", now)
	unknownUser.PerformedBy = make([]byte, 16)
	stolen := testTreatment(1, sara, "Changed by another clinic", now.Add(time.Second))

	res, err := bob.Push(ctx, &dentalv1.PushRequest{
		Patients:   []*dentalv1.Patient{wrongID},
		Treatments: []*dentalv1.Treatment{unknownPatient, unknownUser, stolen},
	})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, r := range res.GetRejected() {
		reasons[hex.EncodeToString(r.GetId())] = r.GetReason()
	}
	want := map[string]string{
		hex.EncodeToString(wrongID.GetId()):        rejectInvalidPatientID,
		hex.EncodeToString(unknownPatient.GetId()): rejectUnknownPatient,
		hex.EncodeToString(unknownUser.GetId()):    rejectUnknownUser,
		hex.EncodeToString(stolen.GetId()):         rejectOtherClinic,
	}
	if len(reasons) != len(want) || res.GetAccepted() != 0 {
		t.Fatalf("rejected = %v, accepted %d", reasons, res.GetAccepted())
	}
	for id, reason := range want {
		if reasons[id] != reason {
			t.Errorf("%s: reason %q, want %q", id, reasons[id], reason)
		}
	}
	if got := pullAll(t, alice, 0).GetTreatments()[0].GetProcedure(); got != "Filling" {
		t.Fatalf("another clinic changed A's treatment: %q", got)
	}

	// Invalid input fails the whole request.
	tooMany := make([]*dentalv1.Patient, 501)
	for i := range tooMany {
		tooMany[i] = sara
	}
	_, err = bob.Push(ctx, &dentalv1.PushRequest{Patients: tooMany})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	unknownBloodType := testPatient(personCode(5003), "Unknown blood type", now)
	unknownBloodType.BloodType = 99
	_, err = bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{unknownBloodType}})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	badLandline := testPatient(personCode(5004), "Bad landline", now)
	badLandline.Landline = "021-8877"
	_, err = bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{badLandline}})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
}

func TestPullPages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	defer func(size int) { pullPageSize = size }(pullPageSize)
	pullPageSize = 2

	now := time.Now()
	var patients []*dentalv1.Patient
	var treatments []*dentalv1.Treatment
	for i := range 5 {
		p := testPatient(personCode(6000+i), "P", now)
		patients = append(patients, p)
		treatments = append(treatments, testTreatment(byte(10+i), p, "Check-up", now))
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: patients, Treatments: treatments}); err != nil {
		t.Fatal(err)
	}

	first, err := alice.Pull(ctx, &dentalv1.PullRequest{})
	if err != nil || !first.GetHasMore() {
		t.Fatalf("first page: %v %v", first, err)
	}
	all := pullAll(t, alice, 0)
	if len(all.GetPatients()) != 5 || len(all.GetTreatments()) != 5 {
		t.Fatalf("paged pull returned %d patients, %d treatments", len(all.GetPatients()), len(all.GetTreatments()))
	}
}

// A push that commits while a pull is under way must not make the pull return a
// revision above records it lacks: the installation continues from that revision
// and would never get them.
func TestPullDuringPush(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))

	now := time.Now()
	sara := testPatient(personCode(5000), "Sara", now)
	filling := testTreatment(1, sara, "Filling", now)
	var once sync.Once
	pushed := make(chan struct{})
	defer func() { afterPullPatients = nil }()
	afterPullPatients = func() {
		once.Do(func() {
			defer close(pushed)
			// The patient gets lower revisions than the treatment: the pull has already
			// read patients, and reads treatments next.
			if _, err := alice.Push(ctx, &dentalv1.PushRequest{
				Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{filling},
			}); err != nil {
				t.Error(err)
			}
		})
	}

	during, err := alice.Pull(ctx, &dentalv1.PullRequest{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-pushed:
	default:
		t.Fatal("the push did not run during the pull")
	}
	after := pullAll(t, alice, during.GetRevision())
	patients := append(during.GetPatients(), after.GetPatients()...)
	treatments := append(during.GetTreatments(), after.GetTreatments()...)
	if len(patients) != 1 || len(treatments) != 1 {
		t.Fatalf("pulled %d patients and %d treatments in all, want 1 and 1 (first pull: revision %d, %d treatments)",
			len(patients), len(treatments), during.GetRevision(), len(during.GetTreatments()))
	}
}

// The pull queries before they were made index-driven: they read every patient of
// the clinic on each pull. Kept to check that the new ones return the same.
const (
	scanAllPullPatientsQuery = `
		SELECT ` + patientColumns + `, GREATEST(p.revision, cp.revision) AS changed
		FROM clinic_patients cp JOIN patients p ON p.id = cp.patient_id
		WHERE cp.clinic_id = $1 AND GREATEST(p.revision, cp.revision) > $2
		ORDER BY changed LIMIT $3`
	scanAllPullMedicalAlertsQuery = `
		WITH changes AS (
			SELECT a.entry_id, GREATEST(max(a.revision), max(cp.revision)) AS changed
			FROM clinic_patients cp JOIN medical_alerts a ON a.patient_id = cp.patient_id
			WHERE cp.clinic_id = $1
			  AND (cp.revision > $2 OR a.entry_id IN (SELECT entry_id FROM medical_alerts WHERE revision > $2))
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
	scanAllPullTeethQuery = `
		WITH changes AS (
			SELECT t.id, GREATEST(t.revision, cp.revision) AS changed
			FROM clinic_patients cp JOIN patient_teeth t ON t.patient_id = cp.patient_id
			WHERE cp.clinic_id = $1 AND GREATEST(t.revision, cp.revision) > $2)
		SELECT ` + toothColumns + `, changes.changed
		FROM changes JOIN patient_teeth t ON t.id = changes.id
		WHERE changes.changed <= (SELECT max(changed) FROM (SELECT changed FROM changes ORDER BY changed LIMIT $3) first)
		ORDER BY changes.changed, t.number`
)

// The pull queries return the same records, in the same order and with the same
// revisions, as the queries that read every patient of the clinic, from every
// revision and for any page size.
func TestPullQueriesMatchFullScan(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	carol := e.sync(e.clinicToken(3, "carol"))
	aliceID, bobID, carolID := e.userID("alice"), e.userID("bob"), e.userID("carol")
	now := time.Now().Add(-time.Hour)
	at := func(minutes int) time.Time { return now.Add(time.Duration(minutes) * time.Minute) }
	push := func(client dentalv1connect.SyncServiceClient, req *dentalv1.PushRequest) {
		t.Helper()
		res, err := client.Push(ctx, req)
		if err != nil || len(res.GetRejected()) != 0 {
			t.Fatalf("push: %v %v", res, err)
		}
	}

	sara := testPatient(personCode(7000), "Sara", at(0))
	reza := testPatient(personCode(7001), "Reza", at(0))
	mina := testPatient(personCode(7002), "Mina", at(0))
	// Each clinic records its patients and their alerts.
	push(alice, &dentalv1.PushRequest{
		Patients:      []*dentalv1.Patient{sara, mina},
		MedicalAlerts: []*dentalv1.MedicalAlert{testAlert(1, 1, 0, sara, aliceID, "Penicillin", at(1)), testAlert(2, 2, 0, mina, aliceID, "Latex", at(1))},
	})
	push(bob, &dentalv1.PushRequest{
		Patients:      []*dentalv1.Patient{reza},
		MedicalAlerts: []*dentalv1.MedicalAlert{testAlert(3, 3, 0, reza, bobID, "Aspirin", at(1))},
	})
	// Bob links a patient of Alice's with an older copy, then changes her details and alerts.
	push(bob, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{testPatient(personCode(7000), "S.", at(-10))}})
	push(bob, &dentalv1.PushRequest{
		Patients:      []*dentalv1.Patient{testPatient(personCode(7000), "Sarah", at(2))},
		MedicalAlerts: []*dentalv1.MedicalAlert{testAlert(4, 1, 1, sara, bobID, "Penicillin and amoxicillin", at(2)), testAlert(5, 5, 0, sara, bobID, "Diabetes", at(2))},
	})
	// Carol links a patient that already has alerts, through an alert of her own.
	push(carol, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{testAlert(6, 6, 0, reza, carolID, "Heart condition", at(3))}})
	// Changes only Alice's clinic sees, then a removal.
	push(alice, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{testPatient(personCode(7002), "Mina", at(4))}})
	removed := testAlert(7, 2, 2, mina, aliceID, "Latex", at(5))
	removed.Removed = true
	push(alice, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{removed}})
	// Teeth of patients of one clinic and of two; then Carol links Sara, whose teeth all
	// become news to her at once, and one of them changes again.
	push(alice, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{testTooth(sara, 11, at(1)), testTooth(sara, 36, at(1)), testTooth(mina, 21, at(1))}})
	push(bob, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{testTooth(reza, 48, at(1)), testTooth(sara, 12, at(2))}})
	push(carol, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{testPatient(personCode(7000), "S.", at(-10))}})
	push(alice, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{testTooth(sara, 36, at(3))}})

	// Results change only at a revision: pulling from each one and from just below
	// it covers every cursor.
	rows, err := e.deps.DB.Query(ctx, `
		SELECT r - d FROM (SELECT revision FROM patients UNION SELECT revision FROM clinic_patients
		                   UNION SELECT revision FROM medical_alerts UNION SELECT revision FROM patient_teeth) revisions (r), (VALUES (0), (1)) offsets (d)
		UNION SELECT 0 ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	cursors, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	rows, err = e.deps.DB.Query(ctx, `SELECT id FROM clinics`)
	if err != nil {
		t.Fatal(err)
	}
	clinics, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil || len(clinics) < 3 {
		t.Fatalf("clinics: %v %v", clinics, err)
	}

	compared, comparedTeeth := 0, 0
	for _, clinic := range clinics {
		for _, since := range cursors {
			for _, size := range []int{1, 2, 500} {
				gotPatients, gotRevisions, err := queryPatients(ctx, e.deps.DB, pullPatientsQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				wantPatients, wantRevisions, err := queryPatients(ctx, e.deps.DB, scanAllPullPatientsQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(gotRevisions, wantRevisions) || !slices.EqualFunc(gotPatients, wantPatients, equalMessages) {
					t.Fatalf("patients from %d, page %d: %v %v, want %v %v", since, size, gotRevisions, gotPatients, wantRevisions, wantPatients)
				}
				gotAlerts, gotRevisions, err := queryMedicalAlerts(ctx, e.deps.DB, pullMedicalAlertsQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				wantAlerts, wantRevisions, err := queryMedicalAlerts(ctx, e.deps.DB, scanAllPullMedicalAlertsQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(gotRevisions, wantRevisions) || !slices.EqualFunc(gotAlerts, wantAlerts, equalMessages) {
					t.Fatalf("alerts from %d, page %d: %v %v, want %v %v", since, size, gotRevisions, gotAlerts, wantRevisions, wantAlerts)
				}
				gotTeeth, gotRevisions, err := queryTeeth(ctx, e.deps.DB, pullTeethQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				wantTeeth, wantRevisions, err := queryTeeth(ctx, e.deps.DB, scanAllPullTeethQuery, clinic, since, size)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(gotRevisions, wantRevisions) || !slices.EqualFunc(gotTeeth, wantTeeth, equalMessages) {
					t.Fatalf("teeth from %d, page %d: %v %v, want %v %v", since, size, gotRevisions, gotTeeth, wantRevisions, wantTeeth)
				}
				comparedTeeth += len(wantTeeth)
				compared += len(wantPatients) + len(wantAlerts)
			}
		}
	}
	if compared == 0 || comparedTeeth == 0 {
		t.Fatal("no record compared")
	}
}

func equalMessages[M proto.Message](a, b M) bool {
	return proto.Equal(a, b)
}

// Patients and alerts changed in other clinics only are not news to a clinic.
func TestPullIgnoresOtherClinicsPatients(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	now := time.Now()

	sara := testPatient(personCode(7000), "Sara", now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	pulled := pullAll(t, alice, 0)
	if len(pulled.GetPatients()) != 1 {
		t.Fatalf("pulled %d patients, want 1", len(pulled.GetPatients()))
	}

	reza := testPatient(personCode(7001), "Reza", now)
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{
		Patients:      []*dentalv1.Patient{reza, testPatient(personCode(7002), "Mina", now)},
		MedicalAlerts: []*dentalv1.MedicalAlert{testAlert(1, 1, 0, reza, e.userID("bob"), "Penicillin", now)},
	}); err != nil {
		t.Fatal(err)
	}
	if next := pullAll(t, alice, pulled.GetRevision()); len(next.GetPatients())+len(next.GetMedicalAlerts()) != 0 {
		t.Fatalf("pulled another clinic's patients: %v", next)
	}
}

func TestPatientHistory(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	aliceToken := e.clinicToken(1, "alice")
	bobToken := e.clinicToken(2, "bob")
	now := time.Now()

	sara := testPatient(personCode(5000), "Sara", now)
	done := testTreatment(1, sara, "Root canal", now)
	var aliceID [16]byte
	if err := e.deps.DB.QueryRow(ctx, `SELECT id FROM users WHERE username = 'alice'`).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	done.PerformedBy = aliceID[:]
	removed := testTreatment(2, sara, "Wrong entry", now)
	removed.DeletedAt = timestamppb.Now()
	if _, err := e.sync(aliceToken).Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{done, removed},
	}); err != nil {
		t.Fatal(err)
	}

	// Another clinic looks the patient up by identification code.
	history, err := e.patients(bobToken).GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: personIdentity(personCode(5000))})
	if err != nil {
		t.Fatal(err)
	}
	if history.GetPatient().GetFirstName() != "Sara" || len(history.GetTreatments()) != 1 {
		t.Fatalf("history = %v", history)
	}
	entry := history.GetTreatments()[0]
	if entry.GetTreatment().GetProcedure() != "Root canal" || entry.GetClinicName() != "Clinic alice" || entry.GetPerformedByName() != "Dr. alice" {
		t.Fatalf("entry = %v", entry)
	}

	// The view is logged: who, from which clinic.
	var views int
	if err := e.deps.DB.QueryRow(ctx, `
		SELECT count(*) FROM patient_history_views v JOIN users u ON u.id = v.user_id
		WHERE u.username = 'bob' AND v.clinic_id = (SELECT clinic_id FROM clinic_members WHERE user_id = u.id)`,
	).Scan(&views); err != nil {
		t.Fatal(err)
	}
	if views != 1 {
		t.Fatalf("%d logged views, want 1", views)
	}

	_, err = e.patients(bobToken).GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: personIdentity(personCode(5999))})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
	_, err = e.patients("not-a-token").GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: personIdentity(personCode(5000))})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
}

// Apps older than the release's minimum version are refused everything but the
// health check (which tells them to update) and languages.
func TestAppVersionInterceptor(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "setup.exe"), []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := `{"version": "0.3.0", "minimumVersion": "0.2.0",
		"platforms": {"windows-x86_64": {"file": "setup.exe", "signature": "c2ln"}}}`
	if err := os.WriteFile(filepath.Join(dir, releases.FileName), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := releases.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	errReached := errors.New("reached")
	reached := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Spec().Procedure == dentalv1connect.HealthServiceCheckProcedure {
				return next(ctx, req)
			}
			return nil, connect.NewError(connect.CodeUnimplemented, errReached)
		}
	})
	interceptors := connect.WithInterceptors(AppVersionInterceptor(store), reached)
	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewHealthServiceHandler(NewHealthService(nil, "test", func() error { return errReached }, store), interceptors))
	mux.Handle(dentalv1connect.NewSyncServiceHandler(NewSyncService(nil), interceptors))
	server := httptest.NewServer(mux)
	defer server.Close()

	withVersion := func(version string) connect.ClientOption {
		return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				if version != "" {
					req.Header().Set(AppVersionHeader, version)
				}
				return next(ctx, req)
			}
		}))
	}
	pull := func(version string) error {
		client := dentalv1connect.NewSyncServiceClient(server.Client(), server.URL, withVersion(version))
		_, err := client.Pull(context.Background(), &dentalv1.PullRequest{})
		return err
	}

	wantCode(t, pull("0.1.9"), connect.CodeFailedPrecondition, reasonUpdateRequired)
	wantCode(t, pull(""), connect.CodeFailedPrecondition, reasonUpdateRequired)
	if err := pull("0.2.0"); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("minimum version refused: %v", err)
	}

	// The release is for Windows: an app that says it is for another system is not held up by it.
	linux := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(AppPlatformHeader, "linux-x86_64")
			return next(ctx, req)
		}
	}))
	if _, err := dentalv1connect.NewSyncServiceClient(server.Client(), server.URL, withVersion("0.1.0"), linux).
		Pull(context.Background(), &dentalv1.PullRequest{}); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("an app for another system: %v", err)
	}
	if res, err := dentalv1connect.NewHealthServiceClient(server.Client(), server.URL, withVersion("0.1.0"), linux).
		Check(context.Background(), &dentalv1.CheckRequest{}); err != nil || res.GetMinimumAppVersion() != "" {
		t.Errorf("health check of an app for another system: %v %v", res, err)
	}

	health := dentalv1connect.NewHealthServiceClient(server.Client(), server.URL, withVersion("0.1.0"))
	res, err := health.Check(context.Background(), &dentalv1.CheckRequest{})
	if err != nil || res.GetMinimumAppVersion() != "0.2.0" {
		t.Fatalf("health check of an outdated app: %v %v", res, err)
	}
}
