package service

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	dentalv1 "dental-server/gen/dental/v1"
)

// An online session renews its offline grant without the password, until SESSION_TTL
// from its login; the subscription's limits are checked as in Login.
func TestRenewAccess(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	if _, err := admin.UpdateServerSettings(ctx, &dentalv1.UpdateServerSettingsRequest{
		OfflineAccess: durationpb.New(2 * time.Hour), SessionTtl: durationpb.New(5 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// Whole seconds, so times read back from PostgreSQL (microseconds) compare exactly.
	start := time.Now().Truncate(time.Second)
	e.deps.Now = func() time.Time { return start }
	t.Cleanup(func() { e.deps.Now = time.Now })
	// Bob registers before any plan is on sale, so he gets no free one: a billing-only session.
	bob := e.register(3, "bob")
	billingOnly, err := e.rawLogin(bob, "bob", "Passw0rd-bob")
	if err != nil || !billingOnly.GetBillingOnly() {
		t.Fatalf("billing-only login = %v, %v", billingOnly, err)
	}
	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)

	login, err := e.login(inst, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	loggedIn := login.grant.GetIssuedAt().AsTime()
	token := login.res.GetSessionToken()
	if got := login.res.GetSessionExpiresAt().AsTime(); !got.Equal(loggedIn.Add(2 * time.Hour)) {
		t.Fatalf("session expires %v, want with the grant", got)
	}

	// renewAt renews `elapsed` after the login and checks the signed grant.
	renewAt := func(elapsed time.Duration) (*dentalv1.RenewAccessResponse, *dentalv1.OfflineGrant, error) {
		t.Helper()
		e.deps.Now = func() time.Time { return loggedIn.Add(elapsed) }
		res, err := e.authWith(token).RenewAccess(ctx, &dentalv1.RenewAccessRequest{})
		if err != nil {
			return nil, nil, err
		}
		signed := res.GetOfflineGrant()
		if !ed25519.Verify(e.signerPublic, signed.GetGrant(), signed.GetSignature()) {
			t.Fatal("renewed grant signature invalid")
		}
		grant := &dentalv1.OfflineGrant{}
		if err := proto.Unmarshal(signed.GetGrant(), grant); err != nil {
			t.Fatal(err)
		}
		return res, grant, nil
	}

	// Before the grant ends: a new one, from now, and the same token lasts with it.
	res, grant, err := renewAt(90 * time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := loggedIn.Add(90 * time.Minute)
	if !grant.GetIssuedAt().AsTime().Equal(now) || !grant.GetExpiresAt().AsTime().Equal(now.Add(2*time.Hour)) ||
		grant.GetUsername() != "alice" || !grant.GetIsAdmin() ||
		string(grant.GetInstallationId()) != string(inst.GetInstallationId()) ||
		!res.GetSessionExpiresAt().AsTime().Equal(now.Add(2*time.Hour)) || !res.GetServerTime().AsTime().Equal(now) ||
		res.GetSubscriptionEndsAt() == nil {
		t.Fatalf("renewed = %v, grant %v", res, grant)
	}
	if at := e.accessExpiresAt(inst.GetInstallationId()); at.Before(now.Add(2 * time.Hour)) {
		t.Errorf("access ends %v, before the renewed grant", at)
	}

	// The session is not extended past SESSION_TTL from its login; the grant still is.
	res, grant, err = renewAt(3*time.Hour + 20*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetSessionExpiresAt().AsTime().Equal(loggedIn.Add(5*time.Hour)) ||
		!grant.GetExpiresAt().AsTime().Equal(loggedIn.Add(5*time.Hour+20*time.Minute)) {
		t.Fatalf("near SESSION_TTL: session %v, grant %v", res.GetSessionExpiresAt().AsTime(), grant.GetExpiresAt().AsTime())
	}
	_, _, err = renewAt(5*time.Hour + time.Second)
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)

	// A session duration shortened by an administrator counts from the login of
	// sessions already open: one now past it cannot renew.
	e.deps.Now = func() time.Time { return start }
	login, err = e.login(inst, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	loggedIn, token = login.grant.GetIssuedAt().AsTime(), login.res.GetSessionToken()
	if _, err := admin.UpdateServerSettings(ctx, &dentalv1.UpdateServerSettingsRequest{
		OfflineAccess: durationpb.New(2 * time.Hour), SessionTtl: durationpb.New(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err = renewAt(90 * time.Minute)
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
	e.deps.Now = time.Now

	// Limits as in Login: a second computer beyond a smaller device limit cannot renew.
	second, err := e.installation.Register(ctx, addComputerRequest(2, 1, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	secondLogin, err := e.login(second, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deps.DB.Exec(ctx, `UPDATE subscriptions SET max_devices_per_clinic = 1`); err != nil {
		t.Fatal(err)
	}
	_, err = e.authWith(secondLogin.res.GetSessionToken()).RenewAccess(ctx, &dentalv1.RenewAccessRequest{})
	wantCode(t, err, connect.CodePermissionDenied, reasonDeviceLimitExceeded)

	// A billing-only session has no grant to renew.
	_, err = e.authWith(billingOnly.GetSessionToken()).RenewAccess(ctx, &dentalv1.RenewAccessRequest{})
	wantCode(t, err, connect.CodePermissionDenied, reasonSubscriptionRequired)
}
