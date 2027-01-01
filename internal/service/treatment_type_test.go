package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// pullTypeNames returns the names of the treatment types in a pull, by id.
func pullTypeNames(res *dentalv1.PullResponse) map[string]string {
	names := map[string]string{}
	for _, tt := range res.GetTreatmentTypes() {
		names[string(tt.GetId())] = tt.GetName()
	}
	return names
}

// Administrators keep the list; every installation gets it, changes included.
func TestTreatmentTypeAdminAndPull(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))

	created, err := admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "Root canal"})
	if err != nil {
		t.Fatal(err)
	}
	rootCanal := created.GetTreatmentType()
	if len(rootCanal.GetId()) != 16 || rootCanal.GetName() != "Root canal" || !rootCanal.GetActive() {
		t.Fatalf("created %v", rootCanal)
	}

	// Names are unique as name keys: case and spacing do not make another type.
	_, err = admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "root   CANAL"})
	wantCode(t, err, connect.CodeAlreadyExists, reasonTreatmentTypeNameTaken)
	_, err = admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "ـ"}) // only a tatweel
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidTreatmentTypeName)
	_, err = admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: " Scaling"})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	_, err = admin.UpdateTreatmentType(ctx, &dentalv1.UpdateTreatmentTypeRequest{Id: rootCanal.GetId(), Name: "Test treatment", Active: true})
	wantCode(t, err, connect.CodeAlreadyExists, reasonTreatmentTypeNameTaken)
	_, err = admin.UpdateTreatmentType(ctx, &dentalv1.UpdateTreatmentTypeRequest{Id: make([]byte, 16), Name: "Crown", Active: true})
	wantCode(t, err, connect.CodeNotFound, reasonTreatmentTypeNotFound)

	// A pull from 0 sends the whole list.
	a := pullAll(t, alice, 0)
	if names := pullTypeNames(a); len(names) != 2 || names[string(rootCanal.GetId())] != "Root canal" ||
		names[string(testTreatmentTypeID)] != "Test treatment" {
		t.Fatalf("pulled %v", a.GetTreatmentTypes())
	}

	// Renamed and deactivated: only that change comes next, still sent while inactive.
	updated, err := admin.UpdateTreatmentType(ctx, &dentalv1.UpdateTreatmentTypeRequest{
		Id: rootCanal.GetId(), Name: "Root canal therapy", Active: false,
	})
	if err != nil || updated.GetTreatmentType().GetActive() || updated.GetTreatmentType().GetName() != "Root canal therapy" {
		t.Fatalf("update: %v %v", updated, err)
	}
	a = pullAll(t, alice, a.GetRevision())
	if len(a.GetTreatmentTypes()) != 1 || a.GetTreatmentTypes()[0].GetName() != "Root canal therapy" ||
		a.GetTreatmentTypes()[0].GetActive() {
		t.Fatalf("pulled %v", a.GetTreatmentTypes())
	}
	if a := pullAll(t, alice, a.GetRevision()); len(a.GetTreatmentTypes()) != 0 {
		t.Fatalf("pulled again %v", a.GetTreatmentTypes())
	}

	// Active ones first, then by name, with how many treatments use each.
	sara := testPatient(personCode(8001), "Sara", time.Now())
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{testTreatment(1, sara, "", time.Now())},
	}); err != nil {
		t.Fatal(err)
	}
	list, err := admin.ListTreatmentTypes(ctx, &dentalv1.ListTreatmentTypesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	items := list.GetTreatmentTypes()
	if len(items) != 2 || items[0].GetTreatmentType().GetName() != "Test treatment" || items[0].GetTreatmentCount() != 1 ||
		items[1].GetTreatmentType().GetName() != "Root canal therapy" || items[1].GetTreatmentCount() != 0 ||
		items[1].GetCreatedAt() == nil || items[1].GetUpdatedAt() == nil {
		t.Fatalf("list %v", items)
	}
}

// What a type leaves on the teeth is set with it, changed with it and sent to every installation.
func TestTreatmentTypeToothEffect(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))

	for effect, name := range toothEffectNames {
		created, err := admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "Type " + effect.String(), ToothEffect: effect})
		if err != nil || created.GetTreatmentType().GetToothEffect() != effect {
			t.Fatalf("%q: %v %v", name, created, err)
		}
	}
	a := pullAll(t, alice, 0)
	pulled := map[dentalv1.ToothEffect]*dentalv1.TreatmentType{}
	for _, tt := range a.GetTreatmentTypes() {
		pulled[tt.GetToothEffect()] = tt
	}
	if len(pulled) != len(toothEffectNames) {
		t.Fatalf("pulled %v", a.GetTreatmentTypes())
	}

	crown := pulled[dentalv1.ToothEffect_TOOTH_EFFECT_CROWN]
	if _, err := admin.UpdateTreatmentType(ctx, &dentalv1.UpdateTreatmentTypeRequest{
		Id: crown.GetId(), Name: crown.GetName(), Active: true, ToothEffect: dentalv1.ToothEffect_TOOTH_EFFECT_FILLING,
	}); err != nil {
		t.Fatal(err)
	}
	changed := pullAll(t, alice, a.GetRevision()).GetTreatmentTypes()
	if len(changed) != 1 || changed[0].GetToothEffect() != dentalv1.ToothEffect_TOOTH_EFFECT_FILLING {
		t.Fatalf("pulled %v", changed)
	}

	_, err := admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "Unknown effect", ToothEffect: 99})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
}

// Every new treatment names a known type; old treatments without one still sync.
func TestTreatmentTypeOnPush(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	aliceToken := e.clinicToken(1, "alice")
	alice := e.sync(aliceToken)
	now := time.Now()

	retired, err := admin.CreateTreatmentType(ctx, &dentalv1.CreateTreatmentTypeRequest{Name: "Amalgam filling"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.UpdateTreatmentType(ctx, &dentalv1.UpdateTreatmentTypeRequest{
		Id: retired.GetTreatmentType().GetId(), Name: "Amalgam filling", Active: false,
	}); err != nil {
		t.Fatal(err)
	}

	sara := testPatient(personCode(8101), "Sara", now)
	withoutType := testTreatment(1, sara, "Filling", now)
	withoutType.TreatmentTypeId = nil
	unknownType := testTreatment(2, sara, "Filling", now)
	unknownType.TreatmentTypeId = make([]byte, 16)
	inactiveType := testTreatment(3, sara, "", now)
	inactiveType.TreatmentTypeId = retired.GetTreatmentType().GetId()
	legacy := testTreatment(4, sara, "Scaling", now.Add(-time.Hour))
	typed := testTreatment(5, sara, "Crown", now.Add(-time.Hour))
	res, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients:   []*dentalv1.Patient{sara},
		Treatments: []*dentalv1.Treatment{withoutType, unknownType, inactiveType, legacy, typed},
	})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[byte]string{}
	for _, r := range res.GetRejected() {
		reasons[r.GetId()[0]] = r.GetReason()
	}
	if res.GetAccepted() != 4 || len(reasons) != 2 || reasons[1] != rejectTreatmentTypeRequired || reasons[2] != rejectUnknownTreatmentType {
		t.Fatalf("push: %v", res)
	}

	// A treatment recorded before treatment types existed may change without one...
	if _, err := e.deps.DB.Exec(ctx, `UPDATE treatments SET treatment_type_id = NULL WHERE id = $1`,
		optionalUUID(legacy.GetId())); err != nil {
		t.Fatal(err)
	}
	legacy.TreatmentTypeId, legacy.UpdatedAt = nil, timestamppb.New(now)
	// ...but one that has a type may not lose it, except when deleted, which keeps it.
	cleared := testTreatment(5, sara, "Crown", now)
	cleared.TreatmentTypeId = nil
	res, err = alice.Push(ctx, &dentalv1.PushRequest{Treatments: []*dentalv1.Treatment{legacy, cleared}})
	if err != nil || res.GetAccepted() != 1 || len(res.GetRejected()) != 1 ||
		res.GetRejected()[0].GetReason() != rejectTreatmentTypeRequired || !bytes.Equal(res.GetRejected()[0].GetId(), cleared.GetId()) {
		t.Fatalf("push: %v %v", res, err)
	}
	cleared.DeletedAt = timestamppb.New(now)
	if res, err := alice.Push(ctx, &dentalv1.PushRequest{Treatments: []*dentalv1.Treatment{cleared}}); err != nil ||
		res.GetAccepted() != 1 {
		t.Fatalf("push deletion: %v %v", res, err)
	}

	got := map[byte]*dentalv1.Treatment{}
	for _, tr := range pullAll(t, alice, 0).GetTreatments() {
		got[tr.GetId()[0]] = tr
	}
	if len(got) != 3 || len(got[4].GetTreatmentTypeId()) != 0 || got[4].GetProcedure() != "Scaling" ||
		!bytes.Equal(got[3].GetTreatmentTypeId(), retired.GetTreatmentType().GetId()) ||
		!bytes.Equal(got[5].GetTreatmentTypeId(), testTreatmentTypeID) || got[5].GetDeletedAt() == nil {
		t.Fatalf("pulled %v", got)
	}

	// The type's name comes with the treatment in the history and the admin panel.
	history, err := e.patients(aliceToken).GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: sara.GetIdentity()})
	if err != nil {
		t.Fatal(err)
	}
	names := map[byte]string{}
	for _, entry := range history.GetTreatments() {
		names[entry.GetTreatment().GetId()[0]] = entry.GetTreatmentTypeName()
	}
	if len(names) != 2 || names[3] != "Amalgam filling" || names[4] != "" {
		t.Fatalf("history %v", names)
	}
	records, err := admin.ListPatientTreatments(ctx, &dentalv1.ListPatientTreatmentsRequest{Id: sara.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	names = map[byte]string{}
	for _, r := range records.GetTreatments() {
		names[r.GetTreatment().GetId()[0]] = r.GetTreatmentTypeName()
	}
	if len(names) != 3 || names[3] != "Amalgam filling" || names[4] != "" || names[5] != "Test treatment" {
		t.Fatalf("admin treatments %v", names)
	}
}

// The father's name is optional and synced like the other details.
func TestPatientFatherName(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))
	now := time.Now()

	sara := testPatient(personCode(8201), "Sara", now.Add(-time.Hour))
	sara.FatherName = "Ali"
	reza := testPatient(personCode(8202), "Reza", now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara, reza}}); err != nil {
		t.Fatal(err)
	}
	fathers := map[string]string{}
	for _, p := range pullAll(t, alice, 0).GetPatients() {
		fathers[p.GetFirstName()] = p.GetFatherName()
	}
	if len(fathers) != 2 || fathers["Sara"] != "Ali" || fathers["Reza"] != "" {
		t.Fatalf("pulled %v", fathers)
	}
	res, err := admin.GetPatient(ctx, &dentalv1.GetPatientRequest{Id: sara.GetId()})
	if err != nil || res.GetPatient().GetFatherName() != "Ali" {
		t.Fatalf("admin: %v %v", res, err)
	}

	// The latest change wins, an empty one too.
	sara.FatherName, sara.UpdatedAt = "", timestamppb.New(now)
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}}); err != nil {
		t.Fatal(err)
	}
	if res, err := admin.GetPatient(ctx, &dentalv1.GetPatientRequest{Id: sara.GetId()}); err != nil || res.GetPatient().GetFatherName() != "" {
		t.Fatalf("admin: %v %v", res, err)
	}

	tooLong := testPatient(personCode(8203), "Mina", now)
	tooLong.FatherName = string(bytes.Repeat([]byte("a"), 101))
	_, err = alice.Push(ctx, &dentalv1.PushRequest{Patients: []*dentalv1.Patient{tooLong}})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
}
