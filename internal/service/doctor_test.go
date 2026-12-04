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

func TestDoctorFlag(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	members := e.members(e.clinicToken(1, "alice"))
	otherClinic := e.members(e.clinicToken(2, "bob"))

	// A new account can be created as a doctor, with a medical council code;
	// asking again returns it as it is.
	request := &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(7000)), FullName: "Dr. Sara", Phone: "09121234567", IsDoctor: true,
	}
	_, err := members.CreateUser(ctx, request)
	wantCode(t, err, connect.CodeInvalidArgument, reasonMedicalCodeRequired)
	request.MedicalCode = "ab"
	_, err = members.CreateUser(ctx, request)
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	request.MedicalCode = "MC-7000"
	created, err := members.CreateUser(ctx, request)
	if err != nil || !created.GetCreated() || !created.GetIsDoctor() {
		t.Fatalf("create: %v %v", created, err)
	}
	request.IsDoctor, request.MedicalCode = false, ""
	again, err := otherClinic.CreateUser(ctx, request)
	if err != nil || again.GetCreated() || !again.GetIsDoctor() {
		t.Fatalf("create again: %v %v", again, err)
	}
	found, err := members.FindUser(ctx, &dentalv1.FindUserRequest{Identity: request.GetIdentity()})
	if err != nil || !found.GetIsDoctor() {
		t.Fatalf("find: %v %v", found, err)
	}
	sara := created.GetUser().GetId()

	// Only members of the admin's own clinic can be changed.
	_, err = members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara, IsDoctor: false})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)
	if _, err := members.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: sara}); err != nil {
		t.Fatal(err)
	}
	list, err := members.ListMembers(ctx, &dentalv1.ListMembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list.GetMembers() {
		if want := bytes.Equal(m.GetUser().GetId(), sara); m.GetIsDoctor() != want {
			t.Errorf("%s: is_doctor = %v", m.GetUser().GetUsername(), m.GetIsDoctor())
		}
	}
	// Turning it off keeps the code; turning it on again uses the one on file.
	set, err := members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara, IsDoctor: false})
	if err != nil || set.GetMember().GetIsDoctor() || set.GetMember().GetMedicalCode() != "MC-7000" {
		t.Fatalf("set: %v %v", set, err)
	}
	if set, err := members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara, IsDoctor: true}); err != nil ||
		!set.GetMember().GetIsDoctor() {
		t.Fatalf("set again: %v %v", set, err)
	}
	// A clinic never replaces a code on file; the same one, in any case, is fine.
	_, err = members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara, IsDoctor: true, MedicalCode: "MC-1"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonMedicalCodeMismatch)
	if _, err := members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{
		UserId: sara, IsDoctor: false, MedicalCode: "mc-7000",
	}); err != nil {
		t.Fatal(err)
	}

	// A member without a code needs one to become a doctor, and it must be free.
	e.signUp("reza")
	reza := e.userID("reza")
	if _, err := members.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: reza}); err != nil {
		t.Fatal(err)
	}
	_, err = members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: reza, IsDoctor: true})
	wantCode(t, err, connect.CodeInvalidArgument, reasonMedicalCodeRequired)
	_, err = members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: reza, IsDoctor: true, MedicalCode: "Mc-7000"})
	wantCode(t, err, connect.CodeAlreadyExists, reasonMedicalCodeTaken)
	if set, err := members.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{
		UserId: reza, IsDoctor: true, MedicalCode: "MC-42",
	}); err != nil || set.GetMember().GetMedicalCode() != "MC-42" {
		t.Fatalf("set reza: %v %v", set, err)
	}

	// A doctor from before the rule keeps the flag, but is not marked again without a code.
	if _, err := e.deps.DB.Exec(ctx, `UPDATE users SET is_doctor = true, medical_code = NULL WHERE username = 'alice'`); err != nil {
		t.Fatal(err)
	}
	_, err = admin.SetUserDoctor(ctx, &dentalv1.SetUserDoctorRequest{Id: e.userID("alice"), IsDoctor: true})
	wantCode(t, err, connect.CodeInvalidArgument, reasonMedicalCodeRequired)

	// The admin panel sees and changes the same flag, and may correct the code.
	if res, err := admin.SetUserDoctor(ctx, &dentalv1.SetUserDoctorRequest{Id: sara, IsDoctor: true}); err != nil ||
		res.GetMedicalCode() != "MC-7000" {
		t.Fatalf("admin set: %v %v", res, err)
	}
	if res, err := admin.SetUserDoctor(ctx, &dentalv1.SetUserDoctorRequest{Id: sara, IsDoctor: true, MedicalCode: "MC-7001"}); err != nil ||
		res.GetMedicalCode() != "MC-7001" {
		t.Fatalf("admin correct: %v %v", res, err)
	}
	_, err = admin.SetUserDoctor(ctx, &dentalv1.SetUserDoctorRequest{Id: sara, IsDoctor: true, MedicalCode: "mc-42"})
	wantCode(t, err, connect.CodeAlreadyExists, reasonMedicalCodeTaken)
	user, err := admin.GetUser(ctx, &dentalv1.GetUserRequest{Identity: request.GetIdentity()})
	if err != nil || !user.GetIsDoctor() || user.GetMedicalCode() != "MC-7001" {
		t.Fatalf("get user: %v %v", user, err)
	}
	users, err := admin.ListUsers(ctx, &dentalv1.ListUsersRequest{Query: "Dr. Sara"})
	if err != nil || len(users.GetUsers()) != 1 || !users.GetUsers()[0].GetIsDoctor() ||
		users.GetUsers()[0].GetMedicalCode() != "MC-7001" {
		t.Fatalf("list users: %v %v", users, err)
	}
	_, err = admin.SetUserDoctor(ctx, &dentalv1.SetUserDoctorRequest{Id: make([]byte, 16), IsDoctor: true})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)
}

func TestTreatmentRecorder(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)
	login, err := e.login(inst, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := e.sync(login.res.GetSessionToken())
	bob := e.patients(e.clinicToken(2, "bob"))
	aliceID := e.userID("alice")
	e.signUp("drreza")
	reza := e.userID("drreza")
	now := time.Now()

	sara := testPatient(personCode(5000), "Sara", now)
	// Recorded offline by Reza, performed by Alice.
	byReza := testTreatment(1, sara, "Filling", now.Add(-time.Hour))
	byReza.PerformedBy, byReza.RecordedBy = aliceID, reza
	// From a client older than recorded_by: the session's account recorded it.
	oldClient := testTreatment(2, sara, "Scaling", now.Add(-time.Hour))
	// Recorded by an account that no longer exists: stored without a recorder.
	unknown := testTreatment(3, sara, "Crown", now.Add(-time.Hour))
	unknown.RecordedBy = make([]byte, 16)
	res, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients:   []*dentalv1.Patient{sara},
		Treatments: []*dentalv1.Treatment{byReza, oldClient, unknown},
	})
	if err != nil || res.GetAccepted() != 4 || len(res.GetRejected()) != 0 {
		t.Fatalf("push: %v %v", res, err)
	}

	// A later change keeps who recorded it, whatever the client sends.
	edit := testTreatment(1, sara, "Filling, two surfaces", now)
	edit.PerformedBy, edit.RecordedBy = aliceID, aliceID
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Treatments: []*dentalv1.Treatment{edit}}); err != nil {
		t.Fatal(err)
	}

	wantRecorder := map[string][]byte{"Filling, two surfaces": reza, "Scaling": aliceID, "Crown": nil}
	pulled := pullAll(t, alice, 0).GetTreatments()
	if len(pulled) != len(wantRecorder) {
		t.Fatalf("pulled %d treatments", len(pulled))
	}
	for _, tr := range pulled {
		want, ok := wantRecorder[tr.GetProcedure()]
		switch {
		case !ok:
			t.Errorf("unexpected treatment %q", tr.GetProcedure())
		case !bytes.Equal(tr.GetRecordedBy(), want):
			t.Errorf("%s: recorded_by = %x, want %x", tr.GetProcedure(), tr.GetRecordedBy(), want)
		case !bytes.Equal(tr.GetRecordedInstallationId(), inst.GetInstallationId()) || tr.GetRecordedInstallationName() != "clinic-pc":
			t.Errorf("%s: recorded on %x %q", tr.GetProcedure(), tr.GetRecordedInstallationId(), tr.GetRecordedInstallationName())
		}
	}

	// Another clinic sees who performed it, but not who recorded it or where.
	history, err := bob.GetPatientHistory(ctx, &dentalv1.GetPatientHistoryRequest{Identity: sara.GetIdentity()})
	if err != nil || len(history.GetTreatments()) != 3 {
		t.Fatalf("history: %v %v", history, err)
	}
	for _, entry := range history.GetTreatments() {
		tr := entry.GetTreatment()
		if len(tr.GetRecordedBy()) != 0 || len(tr.GetRecordedInstallationId()) != 0 || tr.GetRecordedInstallationName() != "" {
			t.Errorf("%s: recorder shown to another clinic", tr.GetProcedure())
		}
		if tr.GetProcedure() == "Filling, two surfaces" && entry.GetPerformedByName() != "Dr. alice" {
			t.Errorf("performed_by_name = %q", entry.GetPerformedByName())
		}
	}
}

func TestAdminListPatientTreatments(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	alice := e.sync(e.clinicToken(1, "alice"))
	aliceID := e.userID("alice")
	e.signUp("drreza")
	reza := e.userID("drreza")
	now := time.Now()

	sara := testPatient(personCode(5000), "Sara", now)
	filling := testTreatment(1, sara, "Filling", now.Add(-time.Hour))
	filling.PerformedBy, filling.RecordedBy, filling.Notes = reza, aliceID, "Private note"
	removed := testTreatment(2, sara, "Scaling", now.Add(-2*time.Hour))
	removed.DeletedAt = timestamppb.New(now.Add(-2 * time.Hour))
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{
		Patients: []*dentalv1.Patient{sara}, Treatments: []*dentalv1.Treatment{filling, removed},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := admin.ListPatientTreatments(ctx, &dentalv1.ListPatientTreatmentsRequest{Id: sara.GetId()})
	if err != nil || len(res.GetTreatments()) != 2 || res.GetPatient().GetFirstName() != "Sara" ||
		res.GetPatient().GetTreatmentCount() != 1 {
		t.Fatalf("list: %v %v", res, err)
	}
	if views := e.count(`admin_patient_views`); views != 0 {
		t.Errorf("%d medical-alert views logged", views)
	}
	first, second := res.GetTreatments()[0], res.GetTreatments()[1]
	if first.GetTreatment().GetProcedure() != "Filling" || second.GetTreatment().GetDeletedAt() == nil {
		t.Fatalf("order or deleted: %v", res.GetTreatments())
	}
	if first.GetTreatment().GetNotes() != "" {
		t.Error("notes sent to the panel")
	}
	if first.GetPerformedByName() != "Dr. drreza" || first.GetPerformedByUsername() != "drreza" ||
		first.GetRecordedByName() != "Dr. alice" || first.GetRecordedByUsername() != "alice" ||
		first.GetClinicName() != "Clinic alice" || len(first.GetClinicId()) != 16 ||
		first.GetTreatment().GetRecordedInstallationName() != "clinic-pc" {
		t.Errorf("record: %v", first)
	}
	if second.GetPerformedByName() != "" || second.GetRecordedByUsername() != "alice" {
		t.Errorf("deleted record: %v", second)
	}
	if views := e.count(`admin_treatment_views v JOIN admins a ON a.id = v.admin_id WHERE a.username = 'root'`); views != 1 {
		t.Errorf("%d views logged", views)
	}

	_, err = admin.ListPatientTreatments(ctx, &dentalv1.ListPatientTreatmentsRequest{Id: make([]byte, 16)})
	wantCode(t, err, connect.CodeNotFound, reasonPatientNotFound)
}
