package service

import (
	"bytes"
	"context"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// An owner ends and restarts an employee's employment at several of their own
// clinics at once, all or nothing, without touching the others or another owner's.
func TestEmploymentAcrossClinics(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// Alice owns clinics A, B and C; Bob owns D.
	instA := e.register(1, "alice")
	e.subscribe("alice", 3, 2, 30)
	addClinic := func(machine byte, name string) *dentalv1.RegisterResponse {
		req := registerRequest(machine, "unused")
		req.GetClinic().Name = name
		req.Owner = &dentalv1.RegisterRequest_ExistingOwner{ExistingOwner: &dentalv1.ExistingOwner{
			Username: "alice", Password: "Passw0rd-alice",
		}}
		res, err := e.installation.Register(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Names sort the same in any collation: "Clinic alice" (A), "Clinic beta", "Clinic gamma".
	instC, instB := addClinic(3, "Clinic gamma"), addClinic(2, "Clinic beta")
	instD := e.register(4, "bob")
	e.subscribe("bob", 1, 2, 30)

	ownerOf := func(inst *dentalv1.RegisterResponse, username string) dentalv1connect.MemberServiceClient {
		login, err := e.login(inst, username, "Passw0rd-"+username)
		if err != nil {
			t.Fatal(err)
		}
		return e.members(login.res.GetSessionToken())
	}
	aliceA, aliceB, bobD := ownerOf(instA, "alice"), ownerOf(instB, "alice"), ownerOf(instD, "bob")

	// Sara works at all four.
	sara := e.signUp("sara")
	for _, owner := range []dentalv1connect.MemberServiceClient{aliceA, aliceB, ownerOf(instC, "alice"), bobD} {
		if _, err := owner.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: sara.GetId()}); err != nil {
			t.Fatal(err)
		}
	}
	tokens := map[string]string{}
	for name, inst := range map[string]*dentalv1.RegisterResponse{"A": instA, "B": instB, "C": instC, "D": instD} {
		login, err := e.login(inst, "sara", "Passw0rd-sara")
		if err != nil {
			t.Fatal(err)
		}
		tokens[name] = login.res.GetSessionToken()
	}
	works := func(clinic string) bool {
		_, err := e.members(tokens[clinic]).ListMembers(ctx, &dentalv1.ListMembersRequest{})
		return err == nil
	}
	eventCount := func(inst *dentalv1.RegisterResponse) int {
		var n int
		if err := e.deps.DB.QueryRow(ctx, `SELECT count(*) FROM employment_events WHERE clinic_id = $1 AND user_id = $2`,
			optionalUUID(inst.GetClinicId()), optionalUUID(sara.GetId())).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Only Alice's clinics, the session's first, then by name.
	listed, err := aliceB.ListEmployeeClinics(ctx, &dentalv1.ListEmployeeClinicsRequest{UserId: sara.GetId()})
	if err != nil || len(listed.GetClinics()) != 3 || !listed.GetClinics()[0].GetCurrent() ||
		!bytes.Equal(listed.GetClinics()[0].GetClinicId(), instB.GetClinicId()) ||
		!bytes.Equal(listed.GetClinics()[1].GetClinicId(), instA.GetClinicId()) ||
		!bytes.Equal(listed.GetClinics()[2].GetClinicId(), instC.GetClinicId()) {
		t.Fatalf("employee clinics = %v, %v", listed, err)
	}
	_, err = e.members(tokens["A"]).ListEmployeeClinics(ctx, &dentalv1.ListEmployeeClinicsRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	_, err = aliceA.ListEmployeeClinics(ctx, &dentalv1.ListEmployeeClinicsRequest{UserId: e.signUp("nobody").GetId()})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)

	// Another owner's clinic in the list: nothing changes.
	_, err = aliceB.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{
		UserId: sara.GetId(), ClinicIds: [][]byte{instA.GetClinicId(), instD.GetClinicId()},
	})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	if !works("A") || !works("D") || eventCount(instA) != 1 {
		t.Fatal("a refused end changed something")
	}

	// End at A and C from B's session: B and D are untouched, and B's member stays active.
	ended, err := aliceB.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{
		UserId: sara.GetId(), Reason: "Contract over", ClinicIds: [][]byte{instA.GetClinicId(), instC.GetClinicId()},
	})
	if err != nil || ended.GetMember().GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE {
		t.Fatalf("end at A and C = %v, %v", ended, err)
	}
	if works("A") || works("C") || !works("B") || !works("D") {
		t.Fatalf("sessions after ending at A and C: A=%v B=%v C=%v D=%v", works("A"), works("B"), works("C"), works("D"))
	}
	for _, inst := range []*dentalv1.RegisterResponse{instA, instC} {
		_, err = e.login(inst, "sara", "Passw0rd-sara")
		wantCode(t, err, connect.CodePermissionDenied, reasonEmploymentEnded)
		if eventCount(inst) != 2 {
			t.Fatalf("events at %x = %d", inst.GetClinicId(), eventCount(inst))
		}
	}
	if eventCount(instB) != 1 || eventCount(instD) != 1 {
		t.Fatal("events added to a clinic not named")
	}
	historyC, err := aliceA.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: sara.GetId()})
	if err != nil || historyC.GetEvents()[1].GetReason() != "Contract over" ||
		historyC.GetEvents()[1].GetActorType() != dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_CLINIC_OWNER {
		t.Fatalf("history at A = %v, %v", historyC, err)
	}

	// Already ended at C: all or nothing, so B stays active.
	_, err = aliceA.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{
		UserId: sara.GetId(), ClinicIds: [][]byte{instB.GetClinicId(), instC.GetClinicId()},
	})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonEmploymentAlreadyEnded)
	if !works("B") || eventCount(instB) != 1 {
		t.Fatal("B changed by a refused end")
	}
	// Restarting where it is still active refuses the whole list.
	_, err = aliceA.RestartEmployment(ctx, &dentalv1.RestartEmploymentRequest{
		UserId: sara.GetId(), ClinicIds: [][]byte{instA.GetClinicId(), instB.GetClinicId()},
	})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonEmploymentActive)
	if eventCount(instA) != 2 {
		t.Fatal("A changed by a refused restart")
	}

	// Restart at A and C: new periods, the old events as they were.
	before, err := aliceA.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: sara.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := aliceA.RestartEmployment(ctx, &dentalv1.RestartEmploymentRequest{
		UserId: sara.GetId(), ClinicIds: [][]byte{instA.GetClinicId(), instC.GetClinicId()},
	})
	if err != nil || restarted.GetMember().GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE {
		t.Fatalf("restart at A and C = %v, %v", restarted, err)
	}
	after, err := aliceA.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: sara.GetId()})
	if err != nil || len(after.GetEvents()) != 3 || !proto.Equal(after.GetEvents()[0], before.GetEvents()[0]) ||
		!proto.Equal(after.GetEvents()[1], before.GetEvents()[1]) || eventCount(instC) != 3 {
		t.Fatalf("history after restart = %v, %v", after, err)
	}
	for _, inst := range []*dentalv1.RegisterResponse{instA, instC} {
		if _, err := e.login(inst, "sara", "Passw0rd-sara"); err != nil {
			t.Fatalf("login after restart: %v", err)
		}
	}

	// Leaving by herself ends only the session's clinic.
	saraA, err := e.login(instA, "sara", "Passw0rd-sara")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.members(saraA.res.GetSessionToken()).EndMyEmployment(ctx, &dentalv1.EndMyEmploymentRequest{}); err != nil {
		t.Fatal(err)
	}
	if !works("B") || !works("D") || eventCount(instB) != 1 || eventCount(instC) != 3 {
		t.Fatal("leaving A changed another clinic")
	}
	listed, err = aliceB.ListEmployeeClinics(ctx, &dentalv1.ListEmployeeClinicsRequest{UserId: sara.GetId()})
	if err != nil || listed.GetClinics()[1].GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED ||
		listed.GetClinics()[0].GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE {
		t.Fatalf("employee clinics after leaving A = %v, %v", listed, err)
	}

	// The admin panel sees all four clinics, of both owners: active ones first, the
	// latest start first, then A, ended after two periods.
	admin := e.admin(e.newAdmin("root"))
	clinics, err := admin.ListUserClinics(ctx, &dentalv1.ListUserClinicsRequest{UserId: sara.GetId()})
	if err != nil || len(clinics.GetClinics()) != 4 {
		t.Fatalf("user clinics = %v, %v", clinics, err)
	}
	got := clinics.GetClinics()
	last := got[3]
	if !bytes.Equal(got[0].GetClinic().GetId(), instC.GetClinicId()) ||
		!bytes.Equal(last.GetClinic().GetId(), instA.GetClinicId()) ||
		last.GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED || last.GetEmploymentPeriodCount() != 2 ||
		last.GetEmploymentEndedAt() == nil || last.GetLastLoginAt() == nil || last.GetOwner().GetUsername() != "alice" ||
		last.GetIsOwner() || last.GetIsAdmin() {
		t.Fatalf("user clinics = %v", got)
	}
	for _, c := range got[:3] {
		if c.GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE || c.GetEmploymentEndedAt() != nil {
			t.Fatalf("active user clinic = %v", c)
		}
	}
	_, err = admin.ListUserClinics(ctx, &dentalv1.ListUserClinicsRequest{UserId: bytes.Repeat([]byte{7}, 16)})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)
	if none, err := admin.ListUserClinics(ctx, &dentalv1.ListUserClinicsRequest{UserId: e.signUp("loner").GetId()}); err != nil ||
		len(none.GetClinics()) != 0 {
		t.Fatalf("account without clinics = %v, %v", none, err)
	}
}

// A member of two clinics: ending their employment at one shuts them out of that
// clinic only, keeps a history nobody can change, and only the owner restarts it.
func TestEmploymentLifecycle(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))

	instA, instB := e.register(1, "alice"), e.register(2, "bob")
	e.subscribe("alice", 1, 2, 30)
	e.subscribe("bob", 1, 2, 30)
	aliceLogin, err := e.login(instA, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	bobLogin, err := e.login(instB, "bob", "Passw0rd-bob")
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := e.members(aliceLogin.res.GetSessionToken()), e.members(bobLogin.res.GetSessionToken())

	// Sara works at both clinics; Reza is an admin of clinic A but not its owner.
	sara, reza := e.signUp("sara"), e.signUp("reza")
	for _, add := range []struct {
		clinic  dentalv1connect.MemberServiceClient
		user    *dentalv1.User
		isAdmin bool
	}{{alice, sara, false}, {bob, sara, false}, {alice, reza, true}} {
		if _, err := add.clinic.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: add.user.GetId(), IsAdmin: add.isAdmin}); err != nil {
			t.Fatal(err)
		}
	}
	saraA, err := e.login(instA, "sara", "Passw0rd-sara")
	if err != nil {
		t.Fatal(err)
	}
	saraB, err := e.login(instB, "sara", "Passw0rd-sara")
	if err != nil {
		t.Fatal(err)
	}
	rezaLogin, err := e.login(instA, "reza", "Passw0rd-reza")
	if err != nil {
		t.Fatal(err)
	}
	rezaMembers := e.members(rezaLogin.res.GetSessionToken())

	// Only the owner ends or restarts someone's employment, and never their own.
	_, err = rezaMembers.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	_, err = rezaMembers.RestartEmployment(ctx, &dentalv1.RestartEmploymentRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	_, err = alice.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{UserId: aliceLogin.res.GetUser().GetId()})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonCannotRemoveOwner)
	_, err = alice.EndMyEmployment(ctx, &dentalv1.EndMyEmploymentRequest{})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonCannotRemoveOwner)
	_, err = alice.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{UserId: bytes.Repeat([]byte{7}, 16)})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)
	_, err = alice.RestartEmployment(ctx, &dentalv1.RestartEmploymentRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonEmploymentActive)

	// Clinic A ends Sara's employment.
	ended, err := alice.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{UserId: sara.GetId(), Reason: "Moved away"})
	if err != nil || ended.GetMember().GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED ||
		ended.GetMember().GetEmploymentEndedAt() == nil {
		t.Fatalf("end employment = %v, %v", ended, err)
	}
	_, err = alice.EndEmployment(ctx, &dentalv1.EndEmploymentRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonEmploymentAlreadyEnded)

	// Clinic A is closed to her at once; clinic B is not.
	_, err = e.members(saraA.res.GetSessionToken()).ListMembers(ctx, &dentalv1.ListMembersRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	_, err = e.login(instA, "sara", "Passw0rd-sara")
	wantCode(t, err, connect.CodePermissionDenied, reasonEmploymentEnded)
	if _, err := e.members(saraB.res.GetSessionToken()).ListMembers(ctx, &dentalv1.ListMembersRequest{}); err != nil {
		t.Fatalf("clinic B session: %v", err)
	}
	if _, err := e.login(instB, "sara", "Passw0rd-sara"); err != nil {
		t.Fatalf("clinic B login: %v", err)
	}

	// Ended members are listed only when asked for; nobody else can add her back.
	countMembers := func(includeEnded bool) int {
		list, err := alice.ListMembers(ctx, &dentalv1.ListMembersRequest{IncludeEnded: includeEnded})
		if err != nil {
			t.Fatal(err)
		}
		return len(list.GetMembers())
	}
	if active, all := countMembers(false), countMembers(true); active != 2 || all != 3 {
		t.Fatalf("members: %d active, %d in all", active, all)
	}
	_, err = rezaMembers.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonRestartRequired)
	_, err = rezaMembers.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara.GetId(), IsDoctor: true})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)

	history := func() []*dentalv1.EmploymentEvent {
		res, err := rezaMembers.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: sara.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetEvents()
	}
	before := history()
	if len(before) != 2 ||
		before[0].GetType() != dentalv1.EmploymentEventType_EMPLOYMENT_EVENT_TYPE_STARTED ||
		before[0].GetActorType() != dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_CLINIC_OWNER ||
		before[0].GetPreviousStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_UNSPECIFIED ||
		before[1].GetType() != dentalv1.EmploymentEventType_EMPLOYMENT_EVENT_TYPE_ENDED ||
		before[1].GetReason() != "Moved away" || before[1].GetActor().GetUsername() != "alice" ||
		before[1].GetNewStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED {
		t.Fatalf("history = %v", before)
	}
	_, err = alice.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: bobLogin.res.GetUser().GetId()})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)

	// The owner restarts it: a new period, the old events as they were.
	restarted, err := alice.RestartEmployment(ctx, &dentalv1.RestartEmploymentRequest{UserId: sara.GetId()})
	if err != nil || restarted.GetMember().GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE ||
		restarted.GetMember().GetEmploymentEndedAt() != nil ||
		!restarted.GetMember().GetEmploymentStartedAt().AsTime().After(before[0].GetOccurredAt().AsTime()) {
		t.Fatalf("restart = %v, %v", restarted, err)
	}
	after := history()
	if len(after) != 3 || !proto.Equal(after[0], before[0]) || !proto.Equal(after[1], before[1]) ||
		after[2].GetType() != dentalv1.EmploymentEventType_EMPLOYMENT_EVENT_TYPE_STARTED ||
		after[2].GetPreviousStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED ||
		after[2].GetNewStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ACTIVE {
		t.Fatalf("history after restart = %v", after)
	}
	saraA, err = e.login(instA, "sara", "Passw0rd-sara")
	if err != nil {
		t.Fatalf("login after restart: %v", err)
	}

	// She leaves by herself: her sessions in clinic A end, clinic B stays.
	if _, err := e.members(saraA.res.GetSessionToken()).EndMyEmployment(ctx, &dentalv1.EndMyEmploymentRequest{Reason: "New job"}); err != nil {
		t.Fatal(err)
	}
	_, err = e.members(saraA.res.GetSessionToken()).ListMembers(ctx, &dentalv1.ListMembersRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	if _, err := e.members(saraB.res.GetSessionToken()).ListMembers(ctx, &dentalv1.ListMembersRequest{}); err != nil {
		t.Fatalf("clinic B session after leaving A: %v", err)
	}
	if last := history()[3]; last.GetActorType() != dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_EMPLOYEE ||
		last.GetReason() != "New job" || last.GetActor().GetUsername() != "sara" {
		t.Fatalf("self-end event = %v", last)
	}

	// The old RemoveMember ends employment too, and keeps the history.
	if _, err := alice.RemoveMember(ctx, &dentalv1.RemoveMemberRequest{UserId: reza.GetId()}); err != nil {
		t.Fatal(err)
	}
	_, err = e.login(instA, "reza", "Passw0rd-reza")
	wantCode(t, err, connect.CodePermissionDenied, reasonEmploymentEnded)
	if _, err := alice.RemoveMember(ctx, &dentalv1.RemoveMemberRequest{UserId: reza.GetId()}); err != nil {
		t.Fatalf("remove an ended member again: %v", err)
	}

	// Events cannot be changed or deleted, not even directly in the database.
	if _, err := e.deps.DB.Exec(ctx, `UPDATE employment_events SET reason = 'edited'`); err == nil {
		t.Fatal("employment events were updated")
	}
	if _, err := e.deps.DB.Exec(ctx, `DELETE FROM employment_events`); err == nil {
		t.Fatal("employment events were deleted")
	}

	// The admin panel sees ended members and their history.
	clinicA, err := admin.GetClinic(ctx, &dentalv1.GetClinicRequest{Id: instA.GetClinicId()})
	if err != nil {
		t.Fatal(err)
	}
	var saraDetail *dentalv1.ClinicMemberDetail
	for _, m := range clinicA.GetMembers() {
		if bytes.Equal(m.GetUser().GetId(), sara.GetId()) {
			saraDetail = m
		}
	}
	if saraDetail.GetEmploymentStatus() != dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED ||
		len(clinicA.GetMembers()) != 3 || clinicA.GetClinic().GetMemberCount() != 1 {
		t.Fatalf("clinic A for the admin = %v", clinicA)
	}
	adminHistory, err := admin.ListClinicEmploymentHistory(ctx, &dentalv1.ListClinicEmploymentHistoryRequest{
		ClinicId: instA.GetClinicId(), UserId: sara.GetId(),
	})
	if err != nil || len(adminHistory.GetEvents()) != 4 {
		t.Fatalf("admin history = %v, %v", adminHistory, err)
	}

	// Deleting an account takes its own events with it, and clears it as the actor
	// of others': Sara added Nima to clinic B.
	nima := e.signUp("nima")
	if _, err := e.members(saraB.res.GetSessionToken()).AddMember(ctx, &dentalv1.AddMemberRequest{UserId: nima.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.DeleteUser(ctx, &dentalv1.DeleteUserRequest{Id: sara.GetId()}); err != nil {
		t.Fatal(err)
	}
	_, err = bob.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: sara.GetId()})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)
	nimaHistory, err := bob.ListEmploymentHistory(ctx, &dentalv1.ListEmploymentHistoryRequest{UserId: nima.GetId()})
	if err != nil || len(nimaHistory.GetEvents()) != 1 || nimaHistory.GetEvents()[0].GetActor() != nil ||
		nimaHistory.GetEvents()[0].GetActorType() != dentalv1.EmploymentActor_EMPLOYMENT_ACTOR_CLINIC_MEMBER {
		t.Fatalf("history after deleting its actor = %v, %v", nimaHistory, err)
	}
	// Deleting an owner deletes their clinic with its events.
	if _, err := admin.DeleteUser(ctx, &dentalv1.DeleteUserRequest{Id: aliceLogin.res.GetUser().GetId()}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.deps.DB.QueryRow(ctx, `SELECT count(*) FROM employment_events WHERE clinic_id = $1`,
		optionalUUID(instA.GetClinicId())).Scan(&left); err != nil || left != 0 {
		t.Fatalf("events of the deleted clinic: %d, %v", left, err)
	}
}
