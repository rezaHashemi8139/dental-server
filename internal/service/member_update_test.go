package service

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

func TestUpdateUnregisteredMember(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "owner")
	e.subscribe("owner", 1, 2, 30)
	ownerLogin, err := e.login(inst, "owner", "Passw0rd-owner")
	if err != nil {
		t.Fatal(err)
	}
	owner := e.members(ownerLogin.res.GetSessionToken())
	ownerID := ownerLogin.res.GetUser().GetId()

	// An admin who does not own the clinic.
	staff := e.signUp("staff")
	if _, err := owner.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: staff.GetId(), IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	staffLogin, err := e.login(inst, "staff", "Passw0rd-staff")
	if err != nil {
		t.Fatal(err)
	}
	staffMembers := e.members(staffLogin.res.GetSessionToken())

	created, err := owner.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(902)), FullName: "Sara", Phone: "09121234567",
	})
	if err != nil {
		t.Fatal(err)
	}
	sara := created.GetUser().GetId()
	if _, err := owner.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: sara}); err != nil {
		t.Fatal(err)
	}

	// Any member reads and changes every detail, the identification code included.
	profile, err := staffMembers.GetMemberProfile(ctx, &dentalv1.GetMemberProfileRequest{UserId: sara})
	if err != nil || profile.GetProfile().GetIdentity().GetNumber() != personCode(902) ||
		profile.GetProfile().GetPhone() != "09121234567" || profile.GetIsDoctor() {
		t.Fatalf("profile: %v %v", profile, err)
	}
	update := &dentalv1.UpdateMemberRequest{
		UserId: sara, Identity: personIdentity(personCode(903)), FullName: "Sara Ahmadi",
		Email: "sara@example.com", BirthDate: "1990-05-17", IsDoctor: true, MedicalCode: "MC-903",
	}
	updated, err := staffMembers.UpdateMember(ctx, update)
	if err != nil || updated.GetMember().GetUser().GetFullName() != "Sara Ahmadi" ||
		updated.GetMember().GetBirthDate() != "1990-05-17" || !updated.GetMember().GetIsDoctor() {
		t.Fatalf("update: %v %v", updated, err)
	}
	profile, err = owner.GetMemberProfile(ctx, &dentalv1.GetMemberProfileRequest{UserId: sara})
	if err != nil || profile.GetProfile().GetIdentity().GetNumber() != personCode(903) ||
		profile.GetProfile().GetPhone() != "" || profile.GetProfile().GetEmail() != "sara@example.com" || !profile.GetIsDoctor() {
		t.Fatalf("profile after update: %v %v", profile, err)
	}

	// Another account's code is refused.
	if _, err := owner.CreateUser(ctx, &dentalv1.CreateUserRequest{Identity: personIdentity(personCode(904)), FullName: "Reza"}); err != nil {
		t.Fatal(err)
	}
	update.Identity = personIdentity(personCode(904))
	_, err = staffMembers.UpdateMember(ctx, update)
	wantCode(t, err, connect.CodeAlreadyExists, reasonIdentityTaken)
	update.Identity = personIdentity(personCode(903))

	// A registered member's details are their own; only the owner sets their doctor flag.
	_, err = staffMembers.GetMemberProfile(ctx, &dentalv1.GetMemberProfileRequest{UserId: ownerID})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserRegistered)
	_, err = owner.UpdateMember(ctx, &dentalv1.UpdateMemberRequest{
		UserId: staff.GetId(), Identity: personIdentity(personCode(905)), FullName: "Staff",
	})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserRegistered)
	_, err = staffMembers.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: ownerID, IsDoctor: true})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	if _, err := staffMembers.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{UserId: sara, IsDoctor: false}); err != nil {
		t.Fatalf("admin sets an unregistered member's doctor flag: %v", err)
	}
	doctor, err := owner.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{
		UserId: staff.GetId(), IsDoctor: true, MedicalCode: "MC-905",
	})
	if err != nil || !doctor.GetMember().GetIsDoctor() {
		t.Fatalf("owner sets a registered member's doctor flag: %v %v", doctor, err)
	}

	// Only members of this clinic.
	outsider := e.signUp("outsider")
	_, err = owner.GetMemberProfile(ctx, &dentalv1.GetMemberProfileRequest{UserId: outsider.GetId()})
	wantCode(t, err, connect.CodeNotFound, reasonUserNotFound)

	// Once the person signs up with the new code, nobody else changes their details.
	if _, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "sara", Password: "Passw0rd-sara", FullName: "Sara Ahmadi", Phone: "09122222222",
		Identity: personIdentity(personCode(903)),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = owner.UpdateMember(ctx, update)
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserRegistered)
}
