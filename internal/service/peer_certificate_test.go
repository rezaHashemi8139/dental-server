package service

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/secure"
)

// openPeerCertificate checks the server's signature and returns the certificate.
func (e *testEnv) openPeerCertificate(signed *dentalv1.SignedPeerCertificate) *dentalv1.PeerCertificate {
	e.t.Helper()
	if !secure.VerifyPeerCertificate(e.signerPublic, signed) {
		e.t.Fatal("peer certificate signature invalid")
	}
	// Signed with its own context: the signature is not one of the bare certificate.
	if ed25519.Verify(e.signerPublic, signed.GetCertificate(), signed.GetSignature()) {
		e.t.Fatal("peer certificate signed without its context")
	}
	certificate := &dentalv1.PeerCertificate{}
	if err := proto.Unmarshal(signed.GetCertificate(), certificate); err != nil {
		e.t.Fatal(err)
	}
	return certificate
}

// A login with a peer key gets a certificate binding it to the user, the
// installation and the clinic, expiring with the grant; RenewAccess certifies it again.
func TestPeerCertificate(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "alice")
	e.subscribe("alice", 1, 2, 30)
	peerKey, _ := ecdh.X25519().GenerateKey(rand.Reader)
	clientKey, _ := ecdh.X25519().GenerateKey(rand.Reader)

	res, err := e.auth.Login(ctx, &dentalv1.LoginRequest{
		InstallationId: inst.GetInstallationId(), InstallationSecret: inst.GetInstallationSecret(),
		Username: "alice", Password: "Passw0rd-alice", ClientPublicKey: clientKey.PublicKey().Bytes(),
		PeerPublicKey: peerKey.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	grant := &dentalv1.OfflineGrant{}
	if err := proto.Unmarshal(res.GetOfflineGrant().GetGrant(), grant); err != nil {
		t.Fatal(err)
	}
	certificate := e.openPeerCertificate(res.GetPeerCertificate())
	if !bytes.Equal(certificate.GetClinicId(), inst.GetClinicId()) ||
		!bytes.Equal(certificate.GetInstallationId(), inst.GetInstallationId()) ||
		!bytes.Equal(certificate.GetUserId(), res.GetUser().GetId()) ||
		certificate.GetFullName() != res.GetUser().GetFullName() ||
		!bytes.Equal(certificate.GetPublicKey(), peerKey.PublicKey().Bytes()) ||
		!certificate.GetIssuedAt().AsTime().Equal(grant.GetIssuedAt().AsTime()) ||
		!certificate.GetExpiresAt().AsTime().Equal(grant.GetExpiresAt().AsTime()) {
		t.Fatalf("certificate = %v, grant %v", certificate, grant)
	}

	// Renewed later: certified again, until the new grant ends.
	later := time.Now().Add(time.Hour)
	e.deps.Now = func() time.Time { return later }
	t.Cleanup(func() { e.deps.Now = time.Now })
	renewed, err := e.authWith(res.GetSessionToken()).RenewAccess(ctx, &dentalv1.RenewAccessRequest{
		PeerPublicKey: peerKey.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	renewedGrant := &dentalv1.OfflineGrant{}
	if err := proto.Unmarshal(renewed.GetOfflineGrant().GetGrant(), renewedGrant); err != nil {
		t.Fatal(err)
	}
	certificate = e.openPeerCertificate(renewed.GetPeerCertificate())
	if !bytes.Equal(certificate.GetClinicId(), inst.GetClinicId()) ||
		!bytes.Equal(certificate.GetPublicKey(), peerKey.PublicKey().Bytes()) ||
		!certificate.GetExpiresAt().AsTime().Equal(renewedGrant.GetExpiresAt().AsTime()) {
		t.Fatalf("renewed certificate = %v, grant %v", certificate, renewedGrant)
	}

	// Without a key, none.
	renewed, err = e.authWith(res.GetSessionToken()).RenewAccess(ctx, &dentalv1.RenewAccessRequest{})
	if err != nil || renewed.GetPeerCertificate() != nil {
		t.Fatalf("renewed without key = %v, %v", renewed.GetPeerCertificate(), err)
	}
	login, err := e.login(inst, "alice", "Passw0rd-alice")
	if err != nil || login.res.GetPeerCertificate() != nil {
		t.Fatalf("login without key = %v, %v", login, err)
	}

	// A key of the wrong length is refused.
	_, err = e.auth.Login(ctx, &dentalv1.LoginRequest{
		InstallationId: inst.GetInstallationId(), InstallationSecret: inst.GetInstallationSecret(),
		Username: "alice", Password: "Passw0rd-alice", ClientPublicKey: clientKey.PublicKey().Bytes(),
		PeerPublicKey: []byte{1, 2, 3},
	})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("short peer key: %v", err)
	}
}
