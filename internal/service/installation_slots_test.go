package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

func (e *testEnv) installationWith(token string) dentalv1connect.InstallationServiceClient {
	return dentalv1connect.NewInstallationServiceClient(e.server.Client(), e.server.URL, connect.WithGRPC(),
		connect.WithInterceptors(bearer(token)))
}

// addComputerRequest adds the computer `machine` to the clinic "LIC-<clinicMachine>"
// of `owner` (see registerRequest).
func addComputerRequest(machine, clinicMachine byte, owner string) *dentalv1.RegisterRequest {
	req := registerRequest(machine, owner)
	req.Target = &dentalv1.RegisterRequest_ExistingClinic{ExistingClinic: &dentalv1.ExistingClinic{
		LicenseNumber: registerRequest(clinicMachine, owner).GetClinic().GetLicenseNumber(),
	}}
	req.Owner = &dentalv1.RegisterRequest_ExistingOwner{ExistingOwner: &dentalv1.ExistingOwner{
		Username: owner, Password: "Passw0rd-" + owner,
	}}
	return req
}

func (e *testEnv) accessExpiresAt(installationID []byte) time.Time {
	e.t.Helper()
	var at time.Time
	if err := e.deps.DB.QueryRow(context.Background(),
		`SELECT access_expires_at FROM installations WHERE id = $1`, installationID).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at
}

func (e *testEnv) expireAccess(installationID []byte) {
	e.t.Helper()
	if _, err := e.deps.DB.Exec(context.Background(),
		`UPDATE installations SET access_expires_at = now() - interval '1 second' WHERE id = $1`, installationID); err != nil {
		e.t.Fatal(err)
	}
}

func installationIn(clinic *dentalv1.ClinicDetail, id []byte) *dentalv1.InstallationDetail {
	for _, i := range clinic.GetInstallations() {
		if bytes.Equal(i.GetId(), id) {
			return i
		}
	}
	return nil
}

func TestDeviceSlots(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))

	// A plan with one device per clinic. Registering gives access for offline_access
	// (48 hours); a login extends it to the end of its offline grant.
	first := e.register(1, "alice")
	e.subscribe("alice", 1, 1, 30)
	if at := e.accessExpiresAt(first.GetInstallationId()); time.Until(at) < 47*time.Hour {
		t.Fatalf("access after registering ends %v", at)
	}
	login, err := e.login(first, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	if at, grant := e.accessExpiresAt(first.GetInstallationId()), login.grant.GetExpiresAt().AsTime(); at.Before(grant.Add(-time.Second)) {
		t.Fatalf("access ends %v, before the grant %v", at, grant)
	}

	// No free slot: another computer cannot register, and ListMyClinics says so.
	_, err = e.installation.Register(ctx, addComputerRequest(2, 1, "alice"))
	wantCode(t, err, connect.CodePermissionDenied, reasonDeviceLimitExceeded)
	slot := func() (uint32, string) {
		t.Helper()
		res, err := e.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{Username: "alice", Password: "Passw0rd-alice"})
		if err != nil || len(res.GetClinics()) != 1 {
			t.Fatalf("clinics = %v, %v", res, err)
		}
		return res.GetClinics()[0].GetInstallationCount(), res.GetClinics()[0].GetCannotAddReason()
	}
	if count, reason := slot(); count != 1 || reason != reasonDeviceLimitExceeded {
		t.Fatalf("with the slot taken: %d, %q", count, reason)
	}

	// Once the first computer's access expired, its slot is free for another one.
	e.expireAccess(first.GetInstallationId())
	if count, reason := slot(); count != 0 || reason != "" {
		t.Fatalf("with the slot free: %d, %q", count, reason)
	}
	second, err := e.installation.Register(ctx, addComputerRequest(2, 1, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	secondLogin, err := e.login(second, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}

	// The first computer coming back does not push the second one out: its owner only
	// gets a billing-only session.
	res, err := e.rawLogin(first, "alice", "Passw0rd-alice")
	if err != nil || !res.GetBillingOnly() || res.GetBillingReason() != reasonDeviceLimitExceeded {
		t.Fatalf("expired computer coming back = %v, %v", res, err)
	}
	if _, err := e.login(second, "alice", "Passw0rd-alice"); err != nil {
		t.Fatalf("the active computer was pushed out: %v", err)
	}
	clinic, err := admin.GetClinic(ctx, &dentalv1.GetClinicRequest{Id: first.GetClinicId()})
	if err != nil {
		t.Fatal(err)
	}
	if i := installationIn(clinic.GetClinic(), first.GetInstallationId()); i.GetActive() || !i.GetOverDeviceLimit() || i.GetAccessExpiresAt() == nil {
		t.Fatalf("expired computer = %v", i)
	}
	if i := installationIn(clinic.GetClinic(), second.GetInstallationId()); !i.GetActive() || i.GetOverDeviceLimit() {
		t.Fatalf("active computer = %v", i)
	}
	if got := clinic.GetClinic().GetInstallations()[0].GetId(); !bytes.Equal(got, second.GetInstallationId()) {
		t.Fatal("active installations are not listed first")
	}

	// The owner deactivates the second computer: its sessions end and it is treated as revoked.
	token := secondLogin.res.GetSessionToken()
	if _, err := e.installationWith(token).Deactivate(ctx, &dentalv1.DeactivateRequest{}); err != nil {
		t.Fatal(err)
	}
	_, err = e.sync(token).Pull(ctx, &dentalv1.PullRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	_, err = e.rawLogin(second, "alice", "Passw0rd-alice")
	wantCode(t, err, connect.CodePermissionDenied, reasonInstallationRevoked)
	clinic, err = admin.GetClinic(ctx, &dentalv1.GetClinicRequest{Id: first.GetClinicId()})
	if err != nil {
		t.Fatal(err)
	}
	if i := installationIn(clinic.GetClinic(), second.GetInstallationId()); i.GetActive() || i.GetDeactivatedAt() == nil ||
		i.GetRevokedAt() != nil || i.GetOverDeviceLimit() {
		t.Fatalf("deactivated computer = %v", i)
	}

	// The slot is free again: the first computer gets back in, and its access is extended.
	firstLogin, err := e.login(first, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	if at := e.accessExpiresAt(first.GetInstallationId()); !at.After(time.Now()) {
		t.Fatalf("access after coming back ends %v", at)
	}

	// Only the owner can deactivate.
	staff := e.signUp("staff")
	if _, err := e.members(firstLogin.res.GetSessionToken()).AddMember(ctx, &dentalv1.AddMemberRequest{UserId: staff.GetId()}); err != nil {
		t.Fatal(err)
	}
	staffLogin, err := e.login(first, "staff", "Passw0rd-staff")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.installationWith(staffLogin.res.GetSessionToken()).Deactivate(ctx, &dentalv1.DeactivateRequest{})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
}

// After a smaller plan, the oldest active installations keep their slots.
func TestDeviceSlotsAfterDowngrade(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	first := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)
	second, err := e.installation.Register(ctx, addComputerRequest(2, 1, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deps.DB.Exec(ctx, `UPDATE subscriptions SET max_devices_per_clinic = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.login(first, "alice", "Passw0rd-alice"); err != nil {
		t.Fatal(err)
	}
	res, err := e.rawLogin(second, "alice", "Passw0rd-alice")
	if err != nil || !res.GetBillingOnly() || res.GetBillingReason() != reasonDeviceLimitExceeded {
		t.Fatalf("newer computer after the downgrade = %v, %v", res, err)
	}
}
