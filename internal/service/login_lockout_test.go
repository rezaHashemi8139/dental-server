package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// Login on an installation locks after 10 wrong passwords in a row, for 5 minutes,
// then twice as long each time, up to 24 hours; a successful login clears it all.
func TestInstallationLoginLockout(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	// Only the installation's lockout here: the per-account limit also stops at 10.
	e.deps.Attempts = nil
	clock := time.Now().Truncate(time.Second)
	e.deps.Now = func() time.Time { return clock }
	t.Cleanup(func() { e.deps.Now = time.Now })

	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)
	other := e.register(2, "bob")
	e.subscribe("bob", 1, 2, 30)

	lockout := func(inst *dentalv1.RegisterResponse) time.Time {
		t.Helper()
		res, err := e.installation.GetLoginLockout(ctx, &dentalv1.GetLoginLockoutRequest{
			InstallationId: inst.GetInstallationId(), InstallationSecret: inst.GetInstallationSecret(),
		})
		if err != nil || !res.GetServerTime().AsTime().Equal(clock) {
			t.Fatalf("lockout = %v, %v", res, err)
		}
		if res.GetLockedUntil() == nil {
			return time.Time{}
		}
		return res.GetLockedUntil().AsTime()
	}
	// wrong makes n wrong logins in a row (any account), the last of them failing with reason.
	wrong := func(n int, lastReason string) {
		t.Helper()
		for i := 1; i <= n; i++ {
			_, err := e.rawLogin(inst, []string{"alice", "nobody"}[i%2], "Wrong-passw0rd")
			code, reason := connect.CodeUnauthenticated, reasonInvalidCredentials
			if i == n {
				reason = lastReason
				if lastReason == reasonInstallationLocked {
					code = connect.CodeResourceExhausted
				}
			}
			wantCode(t, err, code, reason)
		}
	}
	locked := func() {
		t.Helper()
		_, err := e.login(inst, "alice", "Passw0rd-alice")
		wantCode(t, err, connect.CodeResourceExhausted, reasonInstallationLocked)
	}

	if !lockout(inst).IsZero() {
		t.Fatal("locked before any wrong password")
	}

	// The 10th wrong password locks for 5 minutes; the right password does not get in.
	wrong(9, reasonInvalidCredentials)
	wrong(1, reasonInstallationLocked)
	if got := lockout(inst); !got.Equal(clock.Add(5 * time.Minute)) {
		t.Fatalf("first lock until %v", got)
	}
	locked()
	// Other installations are not affected.
	if _, err := e.login(other, "bob", "Passw0rd-bob"); err != nil {
		t.Fatal(err)
	}

	// Attempts while locked are not counted: after it, 9 more are still not enough.
	for range 5 {
		_, err := e.rawLogin(inst, "alice", "Wrong-passw0rd")
		wantCode(t, err, connect.CodeResourceExhausted, reasonInstallationLocked)
	}
	clock = clock.Add(5 * time.Minute)
	if !lockout(inst).IsZero() {
		t.Fatal("still locked after 5 minutes")
	}
	wrong(9, reasonInvalidCredentials)
	// The next lock lasts twice as long.
	wrong(1, reasonInstallationLocked)
	if got := lockout(inst); !got.Equal(clock.Add(10 * time.Minute)) {
		t.Fatalf("second lock until %v", got)
	}
	clock = clock.Add(10 * time.Minute)
	wrong(10, reasonInstallationLocked)
	if got := lockout(inst); !got.Equal(clock.Add(20 * time.Minute)) {
		t.Fatalf("third lock until %v", got)
	}

	// Up to 24 hours: 5 minutes × 2^9 would be longer.
	if _, err := e.deps.DB.Exec(ctx, `UPDATE installations SET login_locks = 9, login_locked_until = NULL WHERE id = $1`,
		inst.GetInstallationId()); err != nil {
		t.Fatal(err)
	}
	wrong(10, reasonInstallationLocked)
	if got := lockout(inst); !got.Equal(clock.Add(24 * time.Hour)) {
		t.Fatalf("long lock until %v, want 24 hours", got)
	}
	if got := loginLockLength(1 << 30); got != maxLoginLock {
		t.Errorf("lock after many locks = %v", got)
	}

	// One successful login clears everything: the next lock lasts 5 minutes again.
	clock = clock.Add(24 * time.Hour)
	wrong(9, reasonInvalidCredentials)
	if _, err := e.login(inst, "alice", "Passw0rd-alice"); err != nil {
		t.Fatal(err)
	}
	wrong(9, reasonInvalidCredentials)
	wrong(1, reasonInstallationLocked)
	if got := lockout(inst); !got.Equal(clock.Add(5 * time.Minute)) {
		t.Fatalf("lock after a successful login until %v, want 5 minutes", got)
	}

	// GetLoginLockout needs the installation's secret.
	_, err := e.installation.GetLoginLockout(ctx, &dentalv1.GetLoginLockoutRequest{
		InstallationId: inst.GetInstallationId(), InstallationSecret: bytes.Repeat([]byte{1}, 32),
	})
	wantCode(t, err, connect.CodeUnauthenticated, reasonInvalidInstallation)
	_, err = e.installation.GetLoginLockout(ctx, &dentalv1.GetLoginLockoutRequest{
		InstallationId: bytes.Repeat([]byte{3}, 16), InstallationSecret: inst.GetInstallationSecret(),
	})
	wantCode(t, err, connect.CodeUnauthenticated, reasonInvalidInstallation)
}
