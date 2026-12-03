package service

import (
	"bytes"
	"context"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// A clinic member creates an account without credentials; its person claims it at
// sign-up with the claim code and keeps what the clinic set on it.
func TestAccountClaim(t *testing.T) {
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

	// A staff member who is not an admin.
	staffAccount, err := alice.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(800)), FullName: "Staff", Phone: "09120000000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "staff", Password: "Passw0rd-staff", FullName: "Staff", Phone: "09120000000",
		Identity: personIdentity(personCode(800)), ClaimCode: staffAccount.GetClaimCode(),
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
	})
	if err != nil || !created.GetCreated() || created.GetUser().GetUsername() != "" || created.GetClaimCode() == "" {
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
	// cannot give it a password.
	if unclaimed, err := admin.GetUser(ctx, &dentalv1.GetUserRequest{Identity: personIdentity(personCode(801))}); err != nil ||
		unclaimed.GetUser().GetUsername() != "" {
		t.Fatalf("unclaimed account: %v %v", unclaimed, err)
	}
	_, err = admin.ResetUserPassword(ctx, &dentalv1.ResetUserPasswordRequest{Id: reza, TemporaryPassword: "Temp-passw0rd"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonUserNotRegistered)

	// Claimed at sign-up: same account, the typed details, the clinic's flags kept.
	claimed, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: "drreza", Password: "Passw0rd-drreza", FullName: "Dr. Reza Ahmadi", Phone: "09122222222",
		Email: "reza@example.com", Identity: personIdentity(personCode(801)), ClaimCode: created.GetClaimCode(),
	})
	if err != nil || !bytes.Equal(claimed.GetUser().GetId(), reza) || claimed.GetUser().GetUsername() != "drreza" {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if _, err := e.login(inst, "drreza", "Passw0rd-drreza"); err != nil {
		t.Fatalf("login after claiming: %v", err)
	}
	user, err := admin.GetUser(ctx, &dentalv1.GetUserRequest{Identity: personIdentity(personCode(801))})
	if err != nil || user.GetUser().GetFullName() != "Dr. Reza Ahmadi" || user.GetPhone() != "09122222222" ||
		user.GetEmail() != "reza@example.com" || !user.GetIsDoctor() {
		t.Fatalf("claimed account: %v %v", user, err)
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

	// A taken username fails, and leaves the account unclaimed.
	other, err := staff.CreateUser(ctx, &dentalv1.CreateUserRequest{
		Identity: personIdentity(personCode(802)), FullName: "Other", Phone: "09123333333",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimOther := func(username, code string) error {
		_, err := e.auth.SignUp(ctx, &dentalv1.SignUpRequest{
			Username: username, Password: "Passw0rd-other", FullName: "Other", Phone: "09123333333",
			Identity: personIdentity(personCode(802)), ClaimCode: code,
		})
		return err
	}
	wantCode(t, claimOther("drreza", other.GetClaimCode()), connect.CodeAlreadyExists, reasonUsernameTaken)

	// Wrong claim codes are counted per identification code.
	for range e.deps.Attempts.PerAccount {
		wantCode(t, claimOther("other", "WRONG-CODE"), connect.CodePermissionDenied, reasonInvalidClaimCode)
	}
	wantCode(t, claimOther("other", other.GetClaimCode()), connect.CodeResourceExhausted, reasonTooManyAttempts)
}
