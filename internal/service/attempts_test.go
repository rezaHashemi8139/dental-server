package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/secure"
)

// Password guessing is limited per account, across every call that checks a password.
func TestPasswordAttemptsLimited(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "doctor")
	e.subscribe("doctor", 1, 1, 30)
	limit := e.deps.Attempts.PerAccount

	// A correct password clears the count.
	for range limit - 1 {
		_, err := e.rawLogin(inst, "doctor", "Wrong-passw0rd")
		wantCode(t, err, connect.CodeUnauthenticated, reasonInvalidCredentials)
	}
	if _, err := e.login(inst, "doctor", "Passw0rd-doctor"); err != nil {
		t.Fatalf("login before the limit: %v", err)
	}

	// After `limit` wrong passwords, even the right one is refused, by every call that
	// checks it, and the username's case does not help. (On one installation the
	// `limit`-th also locks Login there; the account's limit is checked first.)
	for i := range limit {
		_, err := e.rawLogin(inst, "doctor", "Wrong-passw0rd")
		if i == loginLockAfter-1 {
			wantCode(t, err, connect.CodeResourceExhausted, reasonInstallationLocked)
		} else {
			wantCode(t, err, connect.CodeUnauthenticated, reasonInvalidCredentials)
		}
	}
	_, err := e.rawLogin(inst, "DOCTOR", "Passw0rd-doctor")
	wantCode(t, err, connect.CodeResourceExhausted, reasonTooManyAttempts)
	_, err = e.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{Username: "doctor", Password: "Passw0rd-doctor"})
	wantCode(t, err, connect.CodeResourceExhausted, reasonTooManyAttempts)
	_, err = e.auth.ChangePassword(ctx, &dentalv1.ChangePasswordRequest{
		Username: "doctor", CurrentPassword: "Passw0rd-doctor", NewPassword: "Newer-passw0rd",
	})
	wantCode(t, err, connect.CodeResourceExhausted, reasonTooManyAttempts)

	// Other accounts from the same address are not blocked.
	e.signUp("nurse")
	if _, err := e.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{Username: "nurse", Password: "Passw0rd-nurse"}); err != nil {
		t.Fatalf("another account: %v", err)
	}

	// Once the window has passed, the right password works again.
	e.deps.Now = func() time.Time { return time.Now().Add(e.deps.Attempts.Window + time.Minute) }
	if _, err := e.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{Username: "doctor", Password: "Passw0rd-doctor"}); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

// Administrators are counted apart from users of the same name.
func TestAdminPasswordAttemptsLimited(t *testing.T) {
	e := newTestEnv(t)
	e.newAdmin("doctor")
	e.register(1, "doctor")

	for range e.deps.Attempts.PerAccount {
		_, _, err := e.adminLogin("doctor", "Wrong-passw0rd")
		wantCode(t, err, connect.CodeUnauthenticated, reasonInvalidCredentials)
	}
	_, _, err := e.adminLogin("doctor", "Passw0rd-doctor")
	wantCode(t, err, connect.CodeResourceExhausted, reasonTooManyAttempts)

	if _, err := e.installation.ListMyClinics(context.Background(),
		&dentalv1.ListMyClinicsRequest{Username: "doctor", Password: "Passw0rd-doctor"}); err != nil {
		t.Fatalf("the user of the same name: %v", err)
	}
}

// Wrong installation secrets count for the address; enough failures from one address
// block it for every account.
func TestAttemptsPerAddress(t *testing.T) {
	a := NewAttempts()
	a.PerAddress = 3
	now := time.Now()
	here := context.WithValue(context.Background(), clientAddressKey{}, "198.51.100.7")
	elsewhere := context.WithValue(context.Background(), clientAddressKey{}, "203.0.113.9")

	for range a.PerAddress {
		if err := a.check(here, "", now); err != nil {
			t.Fatal(err)
		}
		a.failed(here, "", now)
	}
	if err := a.check(here, userAccount("anyone"), now); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("blocked address: %v", err)
	}
	if err := a.check(elsewhere, userAccount("anyone"), now); err != nil {
		t.Errorf("another address: %v", err)
	}
	// A correct password clears the account's count, not the address's.
	a.succeeded(userAccount("anyone"))
	if err := a.check(here, "", now); err == nil {
		t.Error("success cleared the address")
	}
	if err := a.check(here, "", now.Add(a.Window)); err != nil {
		t.Errorf("after the window: %v", err)
	}

	var none *Attempts
	none.failed(here, "x", now)
	if err := none.check(here, "x", now); err != nil {
		t.Errorf("nil Attempts blocked: %v", err)
	}
}

// Stored keys move to a new key-encryption key, after which the old one can go.
func TestRewrapInstallationKeys(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "doctor")
	e.subscribe("doctor", 1, 1, 30)
	first, err := e.login(inst, "doctor", "Passw0rd-doctor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.authWith(first.res.GetSessionToken()).ConfirmKeyRotation(ctx,
		&dentalv1.ConfirmKeyRotationRequest{NewVersion: first.keys.GetCurrentVersion() + 1}); err != nil {
		t.Fatal(err)
	}
	// Now there is a current key, and the next login adds a pending next key.
	before, err := e.login(inst, "doctor", "Passw0rd-doctor")
	if err != nil {
		t.Fatal(err)
	}

	newKey := secure.RandomBytes(32)
	rotated, _ := secure.NewKeyWrapper(newKey, e.keyEncryptionKey)
	rewrapped, total, err := RewrapInstallationKeys(ctx, e.deps.DB, rotated)
	if err != nil || rewrapped != 1 || total != 1 {
		t.Fatalf("rewrap = %d of %d, %v", rewrapped, total, err)
	}
	again, _, err := RewrapInstallationKeys(ctx, e.deps.DB, rotated)
	if err != nil || again != 0 {
		t.Fatalf("second rewrap = %d, %v", again, err)
	}

	// The server works on with the new key alone, and hands out the same keys.
	e.deps.Keys, _ = secure.NewKeyWrapper(newKey)
	after, err := e.login(inst, "doctor", "Passw0rd-doctor")
	if err != nil {
		t.Fatal(err)
	}
	if after.keys.GetCurrentVersion() != before.keys.GetCurrentVersion() ||
		!bytes.Equal(after.keys.GetCurrentKey(), before.keys.GetCurrentKey()) ||
		!bytes.Equal(after.keys.GetNextKey(), before.keys.GetNextKey()) {
		t.Error("keys changed by rewrapping")
	}

	// A key that no given key-encryption key opens changes nothing.
	unrelated, _ := secure.NewKeyWrapper(secure.RandomBytes(32))
	if _, _, err := RewrapInstallationKeys(ctx, e.deps.DB, unrelated); err == nil {
		t.Error("rewrapped without the key that wrapped them")
	}
}
