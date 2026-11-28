package service

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// alertID is a 16-byte id ending in n.
func alertID(n byte) []byte {
	return []byte{0xa1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, n}
}

// testAlert is version `id` of alert `entry`, replacing version `replaces` (0: the first version).
func testAlert(id, entry, replaces byte, patient *dentalv1.Patient, recordedBy []byte, title string, at time.Time) *dentalv1.MedicalAlert {
	a := &dentalv1.MedicalAlert{
		Id:         alertID(id),
		EntryId:    alertID(entry),
		PatientId:  patient.GetId(),
		Category:   dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY,
		Severity:   dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_WARNING,
		Title:      title,
		RecordedAt: timestamppb.New(at),
		RecordedBy: recordedBy,
	}
	if replaces != 0 {
		a.ReplacesId = alertID(replaces)
	}
	return a
}

func (e *testEnv) userID(username string) []byte {
	e.t.Helper()
	var id [16]byte
	if err := e.deps.DB.QueryRow(context.Background(), `SELECT id FROM users WHERE username = $1`, username).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id[:]
}

func alertTitles(alerts []*dentalv1.MedicalAlert) []string {
	var titles []string
	for _, a := range alerts {
		titles = append(titles, a.GetTitle())
	}
	return titles
}

func recordTitles(records []*dentalv1.MedicalAlertRecord) []string {
	var alerts []*dentalv1.MedicalAlert
	for _, r := range records {
		alerts = append(alerts, r.GetAlert())
	}
	return alertTitles(alerts)
}

// noRecorder fails when clinics were told who recorded an alert: only the admin panel sees that.
func noRecorder(t *testing.T, alerts []*dentalv1.MedicalAlert) {
	t.Helper()
	for _, a := range alerts {
		if len(a.GetRecordedBy()) != 0 {
			t.Fatalf("a clinic received who recorded %q", a.GetTitle())
		}
	}
}

func TestMedicalAlerts(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	aliceToken := e.clinicToken(1, "alice")
	alice := e.sync(aliceToken)
	bob := e.sync(e.clinicToken(2, "bob"))
	aliceID := e.userID("alice")
	now := time.Now()

	// Clinic A records an allergy, then edits it: the edit is a new version.
	sara := testPatient(personCode(5000), "Sara", now.Add(-time.Hour))
	first := testAlert(1, 1, 0, sara, aliceID, "Penicillin", now.Add(-time.Hour))
	edit := testAlert(2, 1, 1, sara, aliceID, "Penicillin and amoxicillin", now.Add(-30*time.Minute))
	edit.Severity = dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL
	res, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, MedicalAlerts: []*dentalv1.MedicalAlert{first, edit}})
	if err != nil || res.GetAccepted() != 3 || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}

	// Versions never change: sending one again with other text is accepted and ignored.
	changed := testAlert(1, 1, 0, sara, aliceID, "Changed afterwards", now)
	if res, err := alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{changed}}); err != nil || res.GetAccepted() != 1 {
		t.Fatalf("push again: %v %v", res, err)
	}

	// Clinic B gets the patient, and with it only the current version of the alert,
	// without who recorded it or where.
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	b := pullAll(t, bob, 0)
	if got := alertTitles(b.GetMedicalAlerts()); len(got) != 1 || got[0] != "Penicillin and amoxicillin" {
		t.Fatalf("B pulled %v", got)
	}
	noRecorder(t, b.GetMedicalAlerts())
	if a := b.GetMedicalAlerts()[0]; hex.EncodeToString(a.GetReplacesId()) != hex.EncodeToString(alertID(1)) ||
		a.GetSeverity() != dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL ||
		a.GetCategory() != dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY || a.GetRecordedAt() == nil {
		t.Fatalf("alert = %v", a)
	}

	// B records a second alert and removes the first; A receives the current version
	// of both from where it stopped. Who recorded it need not be an account the server
	// knows: the version is kept, without a name.
	a := pullAll(t, alice, 0)
	if len(a.GetMedicalAlerts()) != 1 {
		t.Fatalf("A pulled %v", alertTitles(a.GetMedicalAlerts()))
	}
	removal := testAlert(3, 1, 2, sara, make([]byte, 16), "Penicillin and amoxicillin", now.Add(-time.Minute))
	removal.Removed = true
	latex := testAlert(5, 5, 0, sara, e.userID("bob"), "Latex", now.Add(-2*time.Minute))
	if res, err := bob.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{removal, latex}}); err != nil || res.GetAccepted() != 2 {
		t.Fatalf("removal: %v %v", res, err)
	}
	next := pullAll(t, alice, a.GetRevision())
	if got := alertTitles(next.GetMedicalAlerts()); len(got) != 2 {
		t.Fatalf("A pulled %v", got)
	}
	noRecorder(t, next.GetMedicalAlerts())
	for _, a := range next.GetMedicalAlerts() {
		if removed := hex.EncodeToString(a.GetEntryId()) == hex.EncodeToString(alertID(1)); a.GetRemoved() != removed {
			t.Errorf("alert = %v", a)
		}
	}

	// An edit of the current version is current, even with an earlier time (a clock
	// running behind). Of two edits of the same version (made at the same time on two
	// computers), the later recorded one is current. Either way the clinic gets the
	// entry again, with its current version.
	offline := testAlert(6, 5, 5, sara, aliceID, "Latex gloves", now.Add(-3*time.Minute))
	conflicting := testAlert(7, 5, 5, sara, aliceID, "Latex (older edit)", now.Add(-4*time.Minute))
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{offline, conflicting}}); err != nil {
		t.Fatal(err)
	}
	if got := alertTitles(pullAll(t, bob, b.GetRevision()).GetMedicalAlerts()); len(got) != 2 || got[0] != "Penicillin and amoxicillin" || got[1] != "Latex gloves" {
		t.Fatalf("B pulled %v", got)
	}

	// A clock running ahead: a chain of edits recorded "in the future" all get the
	// server's time. The chain still decides: the last edit (a removal) is current,
	// even though the oldest version has the largest id.
	ahead := now.Add(10 * time.Minute)
	chainStart := testAlert(0xf0, 0xf0, 0, sara, aliceID, "Ibuprofen", ahead)
	chainEdit := testAlert(0x30, 0xf0, 0xf0, sara, aliceID, "Ibuprofen and aspirin", ahead.Add(time.Millisecond))
	chainEnd := testAlert(0x20, 0xf0, 0x30, sara, aliceID, "Ibuprofen and aspirin", ahead.Add(2*time.Millisecond))
	chainEnd.Removed = true
	beforeChain := pullAll(t, bob, 0).GetRevision()
	if res, err := alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{chainStart, chainEdit, chainEnd}}); err != nil || res.GetAccepted() != 3 {
		t.Fatalf("chain: %v %v", res, err)
	}
	if got := pullAll(t, bob, beforeChain).GetMedicalAlerts(); len(got) != 1 || !got[0].GetRemoved() ||
		hex.EncodeToString(got[0].GetId()) != hex.EncodeToString(alertID(0x20)) {
		t.Fatalf("B pulled %v, want the removal", got)
	}

	// The history shows only the alerts that apply now, in their current version.
	history, err := e.patients(aliceToken).GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: personIdentity(personCode(5000))})
	if err != nil {
		t.Fatal(err)
	}
	if got := alertTitles(history.GetMedicalAlerts()); len(got) != 1 || got[0] != "Latex gloves" {
		t.Fatalf("history alerts = %v", got)
	}
	noRecorder(t, history.GetMedicalAlerts())

	// Versions that do not fit their alert or patient are refused.
	mina := testPatient(personCode(5001), "Mina", now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{mina}}); err != nil {
		t.Fatal(err)
	}
	stranger := testPatient(personCode(5002), "Stranger", now)
	unknownPatient := testAlert(10, 10, 0, stranger, aliceID, "Latex", now)
	otherPatientsEntry := testAlert(11, 1, 3, mina, aliceID, "Latex", now)
	reusedID := testAlert(2, 12, 1, sara, aliceID, "Latex", now)
	otherEntryReplaced := testAlert(13, 14, 2, sara, aliceID, "Latex", now)
	res, err = alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{unknownPatient, otherPatientsEntry, reusedID, otherEntryReplaced}})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, r := range res.GetRejected() {
		reasons[hex.EncodeToString(r.GetId())] = r.GetReason()
	}
	want := map[string]string{
		hex.EncodeToString(alertID(10)): rejectUnknownPatient,
		hex.EncodeToString(alertID(11)): rejectEntryMismatch,
		hex.EncodeToString(alertID(2)):  rejectEntryMismatch,
		hex.EncodeToString(alertID(13)): rejectEntryMismatch,
	}
	if len(reasons) != len(want) || res.GetAccepted() != 0 {
		t.Fatalf("rejected = %v, accepted %d", reasons, res.GetAccepted())
	}
	for id, reason := range want {
		if reasons[id] != reason {
			t.Errorf("%s: reason %q, want %q", id, reasons[id], reason)
		}
	}

	// Invalid input fails the whole request.
	for name, bad := range map[string]*dentalv1.MedicalAlert{
		"padded title":        testAlert(20, 20, 0, sara, aliceID, " Latex", now),
		"first replaces":      testAlert(20, 20, 1, sara, aliceID, "Latex", now),
		"later replaces none": testAlert(20, 1, 0, sara, aliceID, "Latex", now),
		"replaces itself":     testAlert(20, 1, 20, sara, aliceID, "Latex", now),
		"no recorder":         testAlert(20, 20, 0, sara, nil, "Latex", now),
		"no category": func() *dentalv1.MedicalAlert {
			a := testAlert(20, 20, 0, sara, aliceID, "Latex", now)
			a.Category = dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_UNSPECIFIED
			return a
		}(),
	} {
		_, err := alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{bad}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid argument", name, err)
		}
	}
	// Lengths count characters: 200 Persian letters (400 bytes) fit in a title.
	long := testAlert(21, 21, 0, sara, aliceID, stringOf('پ', 200), now)
	if res, err := alice.Push(ctx, &dentalv1.PushRequest{MedicalAlerts: []*dentalv1.MedicalAlert{long}}); err != nil || res.GetAccepted() != 1 {
		t.Fatalf("200-character title: %v %v", res, err)
	}
}

func stringOf(r rune, n int) string {
	s := make([]rune, n)
	for i := range s {
		s[i] = r
	}
	return string(s)
}

// All alerts of a patient that a clinic just got share one revision: a page must
// never end inside them.
func TestPullMedicalAlertPages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	aliceID := e.userID("alice")
	defer func(size int) { pullPageSize = size }(pullPageSize)
	pullPageSize = 2

	now := time.Now()
	sara := testPatient(personCode(5000), "Sara", now)
	// Five alerts, each edited once: only the edits are current.
	var alerts []*dentalv1.MedicalAlert
	for i := range byte(5) {
		alerts = append(alerts, testAlert(i+1, i+1, 0, sara, aliceID, "Alert", now.Add(-time.Hour)),
			testAlert(i+11, i+1, i+1, sara, aliceID, "Edited", now))
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, MedicalAlerts: alerts}); err != nil {
		t.Fatal(err)
	}
	onlyEdits := func(who string, alerts []*dentalv1.MedicalAlert) {
		t.Helper()
		titles := alertTitles(alerts)
		if len(titles) != 5 {
			t.Fatalf("%s pulled %v, want 5 alerts", who, titles)
		}
		for _, title := range titles {
			if title != "Edited" {
				t.Fatalf("%s pulled %v, want the current versions only", who, titles)
			}
		}
	}
	onlyEdits("A", pullAll(t, alice, 0).GetMedicalAlerts())

	// B gets the patient later: all five alerts come with the link's revision.
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	onlyEdits("B", pullAll(t, bob, 0).GetMedicalAlerts())
}

func TestAdminGetPatient(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))
	aliceID := e.userID("alice")
	now := time.Now()

	sara := testPatient(personCode(5000), "Sara", now)
	mina := testPatient(personCode(5001), "Mina", now)
	removal := testAlert(4, 3, 3, sara, aliceID, "Aspirin", now.Add(-time.Minute))
	removal.Removed = true
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara, mina},
		MedicalAlerts: []*dentalv1.MedicalAlert{
			testAlert(1, 1, 0, sara, aliceID, "Penicillin", now.Add(-time.Hour)),
			testAlert(2, 1, 1, sara, aliceID, "Penicillin and amoxicillin", now.Add(-30*time.Minute)),
			testAlert(3, 3, 0, sara, aliceID, "Aspirin", now.Add(-20*time.Minute)),
			removal,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// The list counts the alerts that apply now: Aspirin was removed.
	list, err := admin.ListPatients(ctx, &dentalv1.ListPatientsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list.GetPatients() {
		switch p.GetFirstName() {
		case "Sara":
			if p.GetMedicalAlertCount() != 1 || !p.GetMedicalAlertsUpdatedAt().AsTime().Equal(removal.GetRecordedAt().AsTime().Truncate(time.Microsecond)) {
				t.Errorf("Sara: %d alerts, updated %v", p.GetMedicalAlertCount(), p.GetMedicalAlertsUpdatedAt())
			}
		case "Mina":
			if p.GetMedicalAlertCount() != 0 || p.GetMedicalAlertsUpdatedAt() != nil {
				t.Errorf("Mina: %d alerts, updated %v", p.GetMedicalAlertCount(), p.GetMedicalAlertsUpdatedAt())
			}
		}
	}

	// One patient with every version, and the view is logged.
	res, err := admin.GetPatient(ctx, &dentalv1.GetPatientRequest{Id: sara.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetPatient().GetFirstName() != "Sara" || res.GetPatient().GetMedicalAlertCount() != 1 {
		t.Fatalf("patient = %v", res.GetPatient())
	}
	if got := recordTitles(res.GetMedicalAlerts()); len(got) != 4 || got[0] != "Aspirin" || got[3] != "Penicillin" {
		t.Fatalf("alerts = %v", got)
	}
	// Only the admin panel sees who recorded each version and where.
	if r := res.GetMedicalAlerts()[0]; !r.GetAlert().GetRemoved() || r.GetRecordedByUsername() != "alice" ||
		r.GetRecordedByName() != "Dr. alice" || hex.EncodeToString(r.GetAlert().GetRecordedBy()) != hex.EncodeToString(aliceID) ||
		r.GetClinicName() != "Clinic alice" || len(r.GetClinicId()) != 16 ||
		r.GetInstallationName() != "clinic-pc" || len(r.GetInstallationId()) != 16 || r.GetReceivedAt() == nil {
		t.Fatalf("latest = %v", r)
	}
	if views := e.count(`admin_patient_views v JOIN admins a ON a.id = v.admin_id WHERE a.username = 'root'`); views != 1 {
		t.Fatalf("%d logged views, want 1", views)
	}

	_, err = admin.GetPatient(ctx, &dentalv1.GetPatientRequest{Id: alertID(99)})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
}
