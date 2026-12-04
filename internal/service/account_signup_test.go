package service

import (
	"bytes"
	"context"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// A clinic member creates an account without credentials, as if its person had not
// signed up; its person signs up with the same identification code and keeps what
// the clinic set on it.
func TestAccountSignUpAfterClinic(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)
	owner, err := e.login(inst, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := e.members(owner.res.GetSessionToken())

	// A staff member who is not an admin; added without a phone number.
	staffAccount, err := alice.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(800)), FullName: "Staff",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "staff", Password: "Passw0rd-staff", FullName: "Staff", Phone: "09120000000",
		Identity: personIdentity(personCode(800)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: staffAccount.GetUser().GetId()}); err != nil {
		t.Fatal(err)
	}
	staffLogin, err := e.login(inst, "staff", "Passw0rd-staff")
	if err != nil {
		t.Fatal(err)
	}
	staff := e.members(staffLogin.res.GetSessionToken())

	// Any member may create an account and add it, but not as an admin.
	created, err := staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(801)), FullName: "Dr. Reza", Phone: "09121111111", IsDoctor: true,
		MedicalCode: "MC-801",
	})
	if err != nil || !created.GetCreated() || created.GetUser().GetUsername() != "" {
		t.Fatalf("create: %v %v", created, err)
	}
	reza := created.GetUser().GetId()
	if found, err := staff.FindUser(ctx, &dentalv1.FindUserRequest{Identity: personIdentity(personCode(801))}); err != nil ||
		found.GetUser().GetUsername() != "" {
		t.Fatalf("find: %v %v", found, err)
	}
	_, err = staff.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: reza, IsAdmin: true})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotAdmin)
	if _, err := staff.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: reza}); err != nil {
		t.Fatal(err)
	}
	_, err = staff.SetMemberAdmin(ctx, &dentalv1.SetMemberAdminRequest{UserId: reza, IsAdmin: true})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotAdmin)
	if _, err := alice.SetMemberBirthDate(ctx, &dentalv1.SetMemberBirthDateRequest{UserId: reza, BirthDate: "1985-04-02"}); err != nil {
		t.Fatal(err)
	}

	// Without a username there is nothing to log in with, and an administrator
	// can neither give it a password nor delete it.
	if unregistered, err := admin.GetUser(ctx, &dentalv1.GetUserRequest{Identity: personIdentity(personCode(801))}); err != nil ||
		unregistered.GetUser().GetUsername() != "" {
		t.Fatalf("unregistered account: %v %v", unregistered, err)
	}
	_, err = admin.ResetUserPassword(ctx, &dentalv1.ResetUserPasswordRequest{Id: reza, TemporaryPassword: "Temp-passw0rd"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserNotRegistered)
	_, err = admin.DeleteUser(ctx, &dentalv1.DeleteUserRequest{Id: reza})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserNotRegistered)

	// Registered at sign-up: same account, the typed details, the clinic's flags kept.
	registered, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "drreza", Password: "Passw0rd-drreza", FullName: "Dr. Reza Ahmadi", Phone: "09122222222",
		Email: "reza@example.com", Identity: personIdentity(personCode(801)),
	})
	if err != nil || !bytes.Equal(registered.GetUser().GetId(), reza) || registered.GetUser().GetUsername() != "drreza" {
		t.Fatalf("sign up: %v %v", registered, err)
	}
	if _, err := e.login(inst, "drreza", "Passw0rd-drreza"); err != nil {
		t.Fatalf("login after signing up: %v", err)
	}
	user, err := admin.GetUser(ctx, &dentalv1.GetUserRequest{Identity: personIdentity(personCode(801))})
	if err != nil || user.GetUser().GetFullName() != "Dr. Reza Ahmadi" || user.GetPhone() != "09122222222" ||
		user.GetEmail() != "reza@example.com" || !user.GetIsDoctor() {
		t.Fatalf("registered account: %v %v", user, err)
	}
	list, err := alice.ListMembers(ctx, &dentalv1.ListMembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var kept bool
	for _, m := range list.GetMembers() {
		if bytes.Equal(m.GetUser().GetId(), reza) {
			kept = m.GetBirthDate() == "1985-04-02" && m.GetIsDoctor() && !m.GetIsAdmin() && m.GetUser().GetUsername() == "drreza"
		}
	}
	if !kept {
		t.Fatalf("membership or flags lost: %v", list.GetMembers())
	}

	// Signed up once: the identity is taken.
	_, err = e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "drreza2", Password: "Passw0rd-drreza", FullName: "Dr. Reza Ahmadi", Phone: "09122222222",
		Identity: personIdentity(personCode(801)),
	})
	wantCode(t, err, connect.CodeAlreadyExists, reasonIdentityTaken)

	// A taken username fails, and leaves the account unregistered.
	other, err := staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(802)), FullName: "Other",
	})
	if err != nil {
		t.Fatal(err)
	}
	signUpOther := func(username string) (*dentalv1.SignUpResponse, error) {
		return e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
			Username: username, Password: "Passw0rd-other", FullName: "Other", Phone: "09123333333",
			Identity: personIdentity(personCode(802)),
		})
	}
	_, err = signUpOther("drreza")
	wantCode(t, err, connect.CodeAlreadyExists, reasonUsernameTaken)
	if res, err := signUpOther("other"); err != nil || !bytes.Equal(res.GetUser().GetId(), other.GetUser().GetId()) {
		t.Fatalf("sign up after a taken username: %v %v", res, err)
	}

	// A wrong phone number or birth date is still refused.
	_, err = staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(803)), FullName: "Bad phone", Phone: "12",
	})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	_, err = staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(803)), FullName: "Bad date", BirthDate: "02/04/1985",
	})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)

	// Any member may give a new account its birth date; an existing one keeps its own.
	hygienist, err := staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(804)), FullName: "Hygienist", BirthDate: "1990-01-15",
	})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := alice.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(804)), FullName: "Hygienist", BirthDate: "2000-12-31",
	}); err != nil || again.GetCreated() {
		t.Fatalf("create again: %v %v", again, err)
	}
	if _, err := staff.AddMember(ctx, &dentalv1.AddMemberRequest{UserId: hygienist.GetUser().GetId()}); err != nil {
		t.Fatal(err)
	}
	list, err = alice.ListMembers(ctx, &dentalv1.ListMembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var birthDate string
	for _, m := range list.GetMembers() {
		if bytes.Equal(m.GetUser().GetId(), hygienist.GetUser().GetId()) {
			birthDate = m.GetBirthDate()
		}
	}
	if birthDate != "1990-01-15" {
		t.Fatalf("birth date = %q", birthDate)
	}
}
