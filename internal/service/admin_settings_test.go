package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	dentalv1 "dental-server/gen/dental/v1"
)

// Offline access is 48 hours unless an administrator changes it for the whole server
// or for one installation; the session of a login never outlasts its grant.
func TestOfflineAccessSettings(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 1, 30)

	// login checks how long the offline grant lasts, and when the session ends.
	login := func(wantGrant, wantSession time.Duration) {
		t.Helper()
		res, err := e.login(inst, "alice", "Passw0rd-alice")
		if err != nil {
			t.Fatal(err)
		}
		issued := res.grant.GetIssuedAt().AsTime()
		if got := res.grant.GetExpiresAt().AsTime().Sub(issued); got != wantGrant {
			t.Errorf("grant lasts %v, want %v", got, wantGrant)
		}
		if got := res.res.GetSessionExpiresAt().AsTime().Sub(issued); got != wantSession {
			t.Errorf("session lasts %v, want %v", got, wantSession)
		}
	}
	detail := func() *dentalv1.InstallationDetail {
		t.Helper()
		clinic, err := admin.GetClinic(ctx, &dentalv1.GetClinicRequest{Id: inst.GetClinicId()})
		if err != nil {
			t.Fatal(err)
		}
		return installationIn(clinic.GetClinic(), inst.GetInstallationId())
	}

	got, err := admin.GetServerSettings(ctx, &dentalv1.GetServerSettingsRequest{})
	if err != nil || got.GetSettings().GetOfflineAccess().AsDuration() != 48*time.Hour ||
		got.GetSettings().GetSessionTtl().AsDuration() != 12*time.Hour || got.GetSettings().GetUpdatedAt() == nil {
		t.Fatalf("settings = %v, %v", got, err)
	}
	login(48*time.Hour, 12*time.Hour)

	// A server-wide change applies to the next login. Fractions of a second are dropped.
	updated, err := admin.UpdateServerSettings(ctx, &dentalv1.UpdateServerSettingsRequest{
		OfflineAccess: durationpb.New(72*time.Hour + 500*time.Millisecond), SessionTtl: durationpb.New(3 * time.Hour),
	})
	if err != nil || updated.GetSettings().GetOfflineAccess().AsDuration() != 72*time.Hour ||
		updated.GetSettings().GetSessionTtl().AsDuration() != 3*time.Hour {
		t.Fatalf("update = %v, %v", updated, err)
	}
	login(72*time.Hour, 3*time.Hour)
	if d := detail(); d.GetOfflineAccess().AsDuration() != 72*time.Hour || d.GetOfflineAccessOverride() != nil {
		t.Errorf("installation following the server = %v", d)
	}

	// Each from 1 hour to 30 days, and required.
	valid := durationpb.New(time.Hour)
	for _, d := range []*durationpb.Duration{nil, durationpb.New(59 * time.Minute), durationpb.New(30*24*time.Hour + time.Second)} {
		_, err := admin.UpdateServerSettings(ctx, &dentalv1.UpdateServerSettingsRequest{OfflineAccess: d, SessionTtl: valid})
		wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
		_, err = admin.UpdateServerSettings(ctx, &dentalv1.UpdateServerSettingsRequest{OfflineAccess: valid, SessionTtl: d})
		wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	_, err = admin.SetInstallationOfflineAccess(ctx, &dentalv1.SetInstallationOfflineAccessRequest{
		InstallationId: inst.GetInstallationId(), OfflineAccess: durationpb.New(59 * time.Minute),
	})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)

	// An installation's own value wins; a session ends with a grant shorter than its duration.
	set, err := admin.SetInstallationOfflineAccess(ctx, &dentalv1.SetInstallationOfflineAccessRequest{
		InstallationId: inst.GetInstallationId(), OfflineAccess: durationpb.New(2 * time.Hour),
	})
	if err != nil || set.GetOfflineAccess().AsDuration() != 2*time.Hour || set.GetOfflineAccessOverride().AsDuration() != 2*time.Hour {
		t.Fatalf("set = %v, %v", set, err)
	}
	login(2*time.Hour, 2*time.Hour)
	if d := detail(); d.GetOfflineAccess().AsDuration() != 2*time.Hour || d.GetOfflineAccessOverride().AsDuration() != 2*time.Hour {
		t.Errorf("installation with an override = %v", d)
	}

	// Unset follows the server-wide value again.
	set, err = admin.SetInstallationOfflineAccess(ctx, &dentalv1.SetInstallationOfflineAccessRequest{InstallationId: inst.GetInstallationId()})
	if err != nil || set.GetOfflineAccess().AsDuration() != 72*time.Hour || set.GetOfflineAccessOverride() != nil {
		t.Fatalf("clear = %v, %v", set, err)
	}
	login(72*time.Hour, 3*time.Hour)

	_, err = admin.SetInstallationOfflineAccess(ctx, &dentalv1.SetInstallationOfflineAccessRequest{InstallationId: bytes.Repeat([]byte{3}, 16)})
	wantCode(t, err, connect.CodeNotFound, reasonInstallationNotFound)
	_, err = e.admin(adminSession{}).GetServerSettings(ctx, &dentalv1.GetServerSettingsRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)
}
