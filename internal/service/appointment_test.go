package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

func testAppointment(id byte, patient *dentalv1.Patient, scheduledAt, updatedAt time.Time) *dentalv1.Appointment {
	return &dentalv1.Appointment{
		Id:          []byte{id, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
		PatientId:   patient.GetId(),
		ScheduledAt: timestamppb.New(scheduledAt),
		UpdatedAt:   timestamppb.New(updatedAt),
	}
}

func TestSyncAppointments(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	aliceID := e.userID("alice")
	e.signUp("drreza")
	reza := e.userID("drreza")
	now := time.Now()
	visit := now.Add(48 * time.Hour).Truncate(time.Minute)

	// Booked offline by Reza with a doctor, in the same request as its new patient.
	sara := testPatient(personCode(5000), "Sara", now)
	byReza := testAppointment(1, sara, visit, now.Add(-time.Hour))
	byReza.DoctorId, byReza.RecordedBy = aliceID, reza
	// No booker sent: the session's account booked it.
	noBooker := testAppointment(2, sara, visit.Add(time.Hour), now.Add(-time.Hour))
	// Booked by an account that no longer exists: stored without a booker.
	unknownBooker := testAppointment(3, sara, visit.Add(2*time.Hour), now.Add(-time.Hour))
	unknownBooker.RecordedBy = make([]byte, 16)
	res, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients:     []*dentalv1.Patient{sara},
		Appointments: []*dentalv1.Appointment{byReza, noBooker, unknownBooker},
	})
	if err != nil || res.GetAccepted() != 4 || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}
	first := pullAll(t, alice, 0)

	// Rescheduled later: the latest change wins, and who booked it stays.
	moved := testAppointment(1, sara, visit.Add(24*time.Hour), now)
	moved.DoctorId, moved.RecordedBy = aliceID, aliceID
	// An older change of another installation loses.
	stale := testAppointment(2, sara, visit.Add(-24*time.Hour), now.Add(-2*time.Hour))
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Appointments: []*dentalv1.Appointment{moved, stale}}); err != nil {
		t.Fatal(err)
	}

	wantBooker := map[byte][]byte{1: reza, 2: aliceID, 3: nil}
	wantAt := map[byte]time.Time{1: visit.Add(24 * time.Hour), 2: visit.Add(time.Hour), 3: visit.Add(2 * time.Hour)}
	pulled := pullAll(t, alice, 0).GetAppointments()
	if len(pulled) != len(wantBooker) {
		t.Fatalf("pulled %d appointments", len(pulled))
	}
	for _, a := range pulled {
		n := a.GetId()[0]
		if !bytes.Equal(a.GetRecordedBy(), wantBooker[n]) {
			t.Errorf("appointment %d: recorded_by = %x, want %x", n, a.GetRecordedBy(), wantBooker[n])
		}
		if !a.GetScheduledAt().AsTime().Equal(wantAt[n]) {
			t.Errorf("appointment %d: scheduled_at = %v, want %v", n, a.GetScheduledAt().AsTime(), wantAt[n])
		}
		if n == 1 && !bytes.Equal(a.GetDoctorId(), aliceID) {
			t.Errorf("doctor_id = %x, want %x", a.GetDoctorId(), aliceID)
		}
		if n != 1 && len(a.GetDoctorId()) != 0 {
			t.Errorf("appointment %d: doctor_id = %x, want empty", n, a.GetDoctorId())
		}
	}

	// Appointments belong to their clinic: another clinic that knows the patient
	// receives the patient but never the appointments, and cannot change them.
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	if b := pullAll(t, bob, 0); len(b.GetPatients()) != 1 || len(b.GetAppointments()) != 0 {
		t.Fatalf("B pulled %d patients, %d appointments", len(b.GetPatients()), len(b.GetAppointments()))
	}
	stranger := testPatient(personCode(5001), "Stranger", now)
	unknownPatient := testAppointment(4, stranger, visit, now)
	unknownDoctor := testAppointment(5, sara, visit, now)
	unknownDoctor.DoctorId = make([]byte, 16)
	stolen := testAppointment(1, sara, visit, now.Add(time.Second))
	res, err = bob.Push(ctx, &dentalv1.PushRequest{Appointments: []*dentalv1.Appointment{unknownPatient, unknownDoctor, stolen}})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, r := range res.GetRejected() {
		reasons[hex.EncodeToString(r.GetId())] = r.GetReason()
	}
	want := map[string]string{
		hex.EncodeToString(unknownPatient.GetId()): rejectUnknownPatient,
		hex.EncodeToString(unknownDoctor.GetId()):  rejectUnknownUser,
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

	// A cancellation travels as a tombstone to the clinic's installations.
	cancelled := testAppointment(2, sara, visit.Add(time.Hour), time.Now())
	cancelled.DeletedAt = timestamppb.Now()
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Appointments: []*dentalv1.Appointment{cancelled}}); err != nil {
		t.Fatal(err)
	}
	changed := pullAll(t, alice, first.GetRevision()).GetAppointments()
	var tombstone *dentalv1.Appointment
	for _, a := range changed {
		if a.GetId()[0] == 2 {
			tombstone = a
		}
	}
	if tombstone == nil || tombstone.GetDeletedAt() == nil {
		t.Fatalf("tombstone missing: %v", changed)
	}

	// Appointments count in the limit of 500 records per request.
	tooMany := make([]*dentalv1.Appointment, 501)
	for i := range tooMany {
		tooMany[i] = noBooker
	}
	_, err = alice.Push(ctx, &dentalv1.PushRequest{Appointments: tooMany})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	_, err = alice.Push(ctx, &dentalv1.PushRequest{
		Treatments:   []*dentalv1.Treatment{testTreatment(1, sara, "Filling", now)},
		Appointments: tooMany[:500],
	})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
}

func TestAdminListPatientAppointments(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))
	aliceID := e.userID("alice")
	e.signUp("drreza")
	reza := e.userID("drreza")
	now := time.Now()
	visit := now.Add(48 * time.Hour).Truncate(time.Minute)

	sara := testPatient(personCode(5000), "Sara", now)
	later := testAppointment(1, sara, visit, now.Add(-time.Hour))
	later.DoctorId, later.RecordedBy = reza, aliceID
	cancelled := testAppointment(2, sara, visit.Add(-24*time.Hour), now.Add(-time.Hour))
	cancelled.DeletedAt = timestamppb.New(now.Add(-time.Hour))
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara}, Appointments: []*dentalv1.Appointment{later, cancelled},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := admin.ListPatientAppointments(ctx, &dentalv1.ListPatientAppointmentsRequest{Id: sara.GetId()})
	if err != nil || len(res.GetAppointments()) != 2 || res.GetPatient().GetFirstName() != "Sara" {
		t.Fatalf("list: %v %v", res, err)
	}
	first, second := res.GetAppointments()[0], res.GetAppointments()[1]
	if !bytes.Equal(first.GetAppointment().GetId(), later.GetId()) || second.GetAppointment().GetDeletedAt() == nil {
		t.Fatalf("order or cancelled: %v", res.GetAppointments())
	}
	if first.GetDoctorName() != "Dr. drreza" || first.GetDoctorUsername() != "drreza" ||
		first.GetRecordedByName() != "Dr. alice" || first.GetRecordedByUsername() != "alice" ||
		!bytes.Equal(first.GetUpdatedBy(), aliceID) || first.GetUpdatedByUsername() != "alice" ||
		first.GetClinicName() != "Clinic alice" || len(first.GetClinicId()) != 16 ||
		first.GetCreatedAt() == nil || len(first.GetRecordedInstallationId()) != 16 ||
		first.GetRecordedInstallationName() != "clinic-pc" {
		t.Errorf("record: %v", first)
	}
	if second.GetDoctorName() != "" || second.GetRecordedByUsername() != "alice" {
		t.Errorf("cancelled record: %v", second)
	}
	if views := e.count(`admin_appointment_views v JOIN admins a ON a.id = v.admin_id WHERE a.username = 'root'`); views != 1 {
		t.Errorf("%d views logged", views)
	}
	if views := e.count(`admin_patient_views`) + e.count(`admin_treatment_views`); views != 0 {
		t.Errorf("%d other views logged", views)
	}

	_, err = admin.ListPatientAppointments(ctx, &dentalv1.ListPatientAppointmentsRequest{Id: make([]byte, 16)})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
}

func TestPullAppointmentPages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	defer func(size int) { pullPageSize = size }(pullPageSize)
	pullPageSize = 2

	now := time.Now()
	sara := testPatient(personCode(5000), "Sara", now)
	var appointments []*dentalv1.Appointment
	for i := range 5 {
		appointments = append(appointments, testAppointment(byte(10+i), sara, now.Add(time.Duration(i)*time.Hour), now))
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, Appointments: appointments}); err != nil {
		t.Fatal(err)
	}
	first, err := alice.Pull(ctx, &dentalv1.PullRequest{})
	if err != nil || !first.GetHasMore() {
		t.Fatalf("first page: %v %v", first, err)
	}
	if all := pullAll(t, alice, 0); len(all.GetAppointments()) != 5 {
		t.Fatalf("paged pull returned %d appointments", len(all.GetAppointments()))
	}
}
