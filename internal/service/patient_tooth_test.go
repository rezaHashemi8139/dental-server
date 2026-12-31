package service

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// The desktop app derives the same id.
func TestToothID(t *testing.T) {
	for number, want := range map[int32]string{
		36: "8ce83ce0fb138c00892d9452f6d8a701",
		11: "f2c3c5d40566889d825f71c01b6321aa",
	} {
		if got := hex.EncodeToString(toothID(patientID("0012345679"), number)); got != want {
			t.Errorf("toothID of %d = %s, want %s", number, got, want)
		}
	}
}

// testTooth is a tooth with the default values.
func testTooth(patient *dentalv1.Patient, number int32, updatedAt time.Time) *dentalv1.PatientTooth {
	return &dentalv1.PatientTooth{
		Id:        toothID(patient.GetId(), number),
		PatientId: patient.GetId(),
		Number:    number,
		Status:    dentalv1.ToothStatus_TOOTH_STATUS_PRESENT,
		UpdatedAt: timestamppb.New(updatedAt),
	}
}

func TestPatientTeeth(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	carol := e.sync(e.clinicToken(3, "carol"))
	// The database keeps microseconds.
	now := time.Now().Truncate(time.Microsecond)
	pushTeeth := func(client dentalv1connect.SyncServiceClient, teeth ...*dentalv1.PatientTooth) {
		t.Helper()
		res, err := client.Push(ctx, &dentalv1.PushRequest{Teeth: teeth})
		if err != nil || res.GetAccepted() != uint32(len(teeth)) || len(res.GetRejected()) != 0 {
			t.Fatalf("push: %v %v", res, err)
		}
	}

	// Clinic A records two teeth together with the patient. Every field is kept as sent,
	// the findings of a missing tooth too.
	sara := testPatient(personCode(5000), "Sara", now.Add(-time.Hour))
	full := testTooth(sara, 36, now.Add(-time.Hour))
	full.Status = dentalv1.ToothStatus_TOOTH_STATUS_MISSING
	full.Caries, full.Filled, full.RootCanal, full.Crown = true, true, true, true
	full.MesialTilt, full.BuccalTilt, full.Depth, full.Notes = -90, 45, 140, stringOf('پ', 1000)
	res, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara},
		Teeth:    []*dentalv1.PatientTooth{full, testTooth(sara, 11, now.Add(-time.Hour))},
	})
	if err != nil || res.GetAccepted() != 3 || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}
	a := pullAll(t, alice, 0)
	if len(a.GetTeeth()) != 2 || !equalMessages(a.GetTeeth()[0], full) {
		t.Fatalf("A pulled %v", a.GetTeeth())
	}
	if n := e.count(`patient_teeth t JOIN users u ON u.id = t.updated_by JOIN clinics c ON c.id = t.updated_in
		WHERE u.username = 'alice' AND c.name = 'Clinic alice'`); n != 2 {
		t.Fatalf("%d teeth stored with who changed them and where, want 2", n)
	}

	// Clinics without the patient get nothing. Once B has the patient, it gets all of the
	// teeth, though they are older than what B already pulled.
	b := pullAll(t, bob, 0)
	if len(b.GetTeeth()) != 0 {
		t.Fatalf("B pulled %v before it had the patient", b.GetTeeth())
	}
	mina := testPatient(personCode(5001), "Mina", now)
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{mina}}); err != nil {
		t.Fatal(err)
	}
	b = pullAll(t, bob, 0)
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	b = pullAll(t, bob, b.GetRevision())
	if len(b.GetTeeth()) != 2 {
		t.Fatalf("B pulled %v", b.GetTeeth())
	}

	// B changes one tooth: A gets that one alone. An older change is accepted, but does
	// not replace it and is no news to anyone.
	implant := testTooth(sara, 36, now.Add(-30*time.Minute))
	implant.Status = dentalv1.ToothStatus_TOOTH_STATUS_IMPLANT
	pushTeeth(bob, implant)
	a = pullAll(t, alice, a.GetRevision())
	if len(a.GetTeeth()) != 1 || !equalMessages(a.GetTeeth()[0], implant) {
		t.Fatalf("A pulled %v", a.GetTeeth())
	}
	pushTeeth(alice, testTooth(sara, 36, now.Add(-40*time.Minute)))
	if got := pullAll(t, alice, a.GetRevision()).GetTeeth(); len(got) != 0 {
		t.Fatalf("A pulled %v after an older change", got)
	}

	// Resetting a tooth is an ordinary change.
	reset := testTooth(sara, 36, now.Add(-20*time.Minute))
	pushTeeth(alice, reset)
	b = pullAll(t, bob, b.GetRevision())
	if len(b.GetTeeth()) != 1 || !equalMessages(b.GetTeeth()[0], reset) {
		t.Fatalf("B pulled %v", b.GetTeeth())
	}

	// A clock running ahead gets the server's time, so it does not win forever.
	pushTeeth(alice, testTooth(sara, 11, now.Add(24*time.Hour)))
	if got := pullAll(t, bob, b.GetRevision()).GetTeeth(); len(got) != 1 || got[0].GetUpdatedAt().AsTime().After(time.Now()) {
		t.Fatalf("B pulled %v", got)
	}

	// A tooth links its patient to the clinic: C gets the patient and the other teeth.
	pushTeeth(carol, testTooth(sara, 48, now))
	c := pullAll(t, carol, 0)
	if len(c.GetPatients()) != 1 || len(c.GetTeeth()) != 3 {
		t.Fatalf("C pulled %d patients, %v", len(c.GetPatients()), c.GetTeeth())
	}

	// Teeth of unknown patients, and ids of another tooth or patient, are refused alone.
	stranger := testPatient(personCode(5002), "Stranger", now)
	unknownPatient := testTooth(stranger, 11, now)
	otherTooth := testTooth(sara, 12, now)
	otherTooth.Id = toothID(sara.GetId(), 13)
	otherPatient := testTooth(sara, 14, now)
	otherPatient.Id = toothID(mina.GetId(), 14)
	res, err = alice.Push(ctx, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{unknownPatient, otherTooth, otherPatient, testTooth(sara, 15, now)}})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, r := range res.GetRejected() {
		reasons[hex.EncodeToString(r.GetId())] = r.GetReason()
	}
	want := map[string]string{
		hex.EncodeToString(unknownPatient.GetId()): rejectUnknownPatient,
		hex.EncodeToString(otherTooth.GetId()):     rejectInvalidToothID,
		hex.EncodeToString(otherPatient.GetId()):   rejectInvalidToothID,
	}
	if len(reasons) != len(want) || res.GetAccepted() != 1 {
		t.Fatalf("rejected = %v, accepted %d", reasons, res.GetAccepted())
	}
	for id, reason := range want {
		if reasons[id] != reason {
			t.Errorf("%s: reason %q, want %q", id, reasons[id], reason)
		}
	}

	// Deleting the patient deletes the teeth.
	if _, err := e.deps.DB.Exec(ctx, `DELETE FROM patients WHERE id = $1`, optionalUUID(sara.GetId())); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`patient_teeth`); n != 0 {
		t.Fatalf("%d teeth left without their patient", n)
	}
}

// Every permanent tooth is accepted, by the rules of the message and by the checks of
// the table; anything else fails the whole request.
func TestPatientToothLimits(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	now := time.Now()
	sara := testPatient(personCode(5000), "Sara", now)

	var teeth []*dentalv1.PatientTooth
	for quadrant := range int32(4) {
		for tooth := range int32(8) {
			teeth = append(teeth, testTooth(sara, (quadrant+1)*10+tooth+1, now))
		}
	}
	res, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, Teeth: teeth})
	if err != nil || res.GetAccepted() != 33 {
		t.Fatalf("push: %v %v", res, err)
	}
	for status := range toothStatusNames {
		low, high := testTooth(sara, 11, now), testTooth(sara, 12, now)
		low.Status, low.MesialTilt, low.BuccalTilt, low.Depth = status, -90, -45, 0
		high.Status, high.MesialTilt, high.BuccalTilt, high.Depth = status, 90, 45, 140
		if res, err := alice.Push(ctx, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{low, high}}); err != nil || res.GetAccepted() != 2 {
			t.Fatalf("%v: %v %v", status, res, err)
		}
	}

	for name, change := range map[string]func(*dentalv1.PatientTooth){
		"no status":            func(p *dentalv1.PatientTooth) { p.Status = dentalv1.ToothStatus_TOOTH_STATUS_UNSPECIFIED },
		"unknown status":       func(p *dentalv1.PatientTooth) { p.Status = 99 },
		"mesial tilt too low":  func(p *dentalv1.PatientTooth) { p.MesialTilt = -91 },
		"mesial tilt too high": func(p *dentalv1.PatientTooth) { p.MesialTilt = 91 },
		"buccal tilt too low":  func(p *dentalv1.PatientTooth) { p.BuccalTilt = -46 },
		"buccal tilt too high": func(p *dentalv1.PatientTooth) { p.BuccalTilt = 46 },
		"negative depth":       func(p *dentalv1.PatientTooth) { p.Depth = -1 },
		"too deep":             func(p *dentalv1.PatientTooth) { p.Depth = 141 },
		"long notes":           func(p *dentalv1.PatientTooth) { p.Notes = stringOf('پ', 1001) },
		"no time":              func(p *dentalv1.PatientTooth) { p.UpdatedAt = nil },
		"short id":             func(p *dentalv1.PatientTooth) { p.Id = p.Id[:15] },
		"no patient":           func(p *dentalv1.PatientTooth) { p.PatientId = nil },
	} {
		bad := testTooth(sara, 11, now)
		change(bad)
		_, err := alice.Push(ctx, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{bad}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid argument", name, err)
		}
	}
	// The last one is 36 modulo 256: only the low byte is part of the id.
	for _, number := range []int32{-11, 0, 10, 19, 20, 29, 30, 39, 40, 49, 51, 55, 85, 292} {
		_, err := alice.Push(ctx, &dentalv1.PushRequest{Teeth: []*dentalv1.PatientTooth{testTooth(sara, number, now)}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("tooth %d: %v, want invalid argument", number, err)
		}
	}

	// Teeth count towards the size of a request.
	many := make([]*dentalv1.PatientTooth, 500)
	for i := range many {
		many[i] = teeth[0]
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Teeth: many}); err != nil {
		t.Fatalf("500 teeth: %v", err)
	}
	_, err = alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}, Teeth: many})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
}

// All teeth of a patient that a clinic just got share one revision: a page must never
// end inside them.
func TestPullTeethPages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	defer func(size int) { pullPageSize = size }(pullPageSize)
	pullPageSize = 2

	now := time.Now()
	sara := testPatient(personCode(5000), "Sara", now)
	mina := testPatient(personCode(5001), "Mina", now)
	var teeth []*dentalv1.PatientTooth
	for i := range int32(5) {
		teeth = append(teeth, testTooth(sara, 11+i, now), testTooth(mina, 21+i, now))
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara, mina}, Teeth: teeth}); err != nil {
		t.Fatal(err)
	}
	everyTooth := func(who string, got []*dentalv1.PatientTooth) {
		t.Helper()
		ids := map[string]bool{}
		for _, tooth := range got {
			ids[hex.EncodeToString(tooth.GetId())] = true
		}
		if len(got) != len(teeth) || len(ids) != len(teeth) {
			t.Fatalf("%s pulled %d teeth, %d different ones, want %d", who, len(got), len(ids), len(teeth))
		}
	}
	everyTooth("A", pullAll(t, alice, 0).GetTeeth())

	// B gets the patients later: the teeth of each come with its link's revision.
	if _, err := bob.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara, mina}}); err != nil {
		t.Fatal(err)
	}
	everyTooth("B", pullAll(t, bob, 0).GetTeeth())
}
