package secure

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
)

func TestPassword(t *testing.T) {
	hash := HashPassword("correct horse battery")
	if !VerifyPassword("correct horse battery", hash) {
		t.Error("correct password rejected")
	}
	if VerifyPassword("wrong password", hash) {
		t.Error("wrong password accepted")
	}
	if VerifyPassword("dummy password for timing", "") {
		t.Error("unknown user accepted")
	}
	if HashPassword("same") == HashPassword("same") {
		t.Error("hashes are not salted")
	}
}

func TestKeyWrapper(t *testing.T) {
	w, err := NewKeyWrapper(RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	secret := RandomBytes(32)
	wrapped := w.Wrap(secret, []byte("installation-a"))

	got, err := w.Unwrap(wrapped, []byte("installation-a"))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("unwrap = %x, %v", got, err)
	}
	if _, err := w.Unwrap(wrapped, []byte("installation-b")); err == nil {
		t.Error("key unwrapped for another installation")
	}
	if w.NeedsRewrap(wrapped) {
		t.Error("a key wrapped with the current key needs rewrapping")
	}
}

func TestKeyWrapperRotation(t *testing.T) {
	oldKey, newKey := RandomBytes(32), RandomBytes(32)
	aad := []byte("installation-a")
	secret := RandomBytes(32)

	old, _ := NewKeyWrapper(oldKey)
	wrappedOld := old.Wrap(secret, aad)
	// The format before key ids: nonce || ciphertext, aad alone.
	block, _ := aes.NewCipher(oldKey)
	gcm, _ := cipher.NewGCM(block)
	nonce := RandomBytes(gcm.NonceSize())
	legacy := gcm.Seal(nonce, nonce, secret, aad)

	rotated, err := NewKeyWrapper(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"old key": wrappedOld, "legacy format": legacy} {
		got, err := rotated.Unwrap(data, aad)
		if err != nil || !bytes.Equal(got, secret) {
			t.Errorf("%s: unwrap = %x, %v", name, got, err)
		}
		if !rotated.NeedsRewrap(data) {
			t.Errorf("%s: does not need rewrapping", name)
		}
	}
	wrappedNew := rotated.Wrap(secret, aad)
	if rotated.NeedsRewrap(wrappedNew) || bytes.Equal(wrappedNew[1:5], wrappedOld[1:5]) {
		t.Error("new keys are not wrapped with the current key")
	}

	// Once the old key is gone, what it wrapped no longer opens, and nothing else is affected.
	retired, _ := NewKeyWrapper(newKey)
	if _, err := retired.Unwrap(wrappedOld, aad); err == nil {
		t.Error("unwrapped without the key that wrapped it")
	}
	if _, err := retired.Unwrap(legacy, aad); err == nil {
		t.Error("legacy format unwrapped without its key")
	}
	if got, err := retired.Unwrap(wrappedNew, aad); err != nil || !bytes.Equal(got, secret) {
		t.Errorf("unwrap after retiring the old key = %x, %v", got, err)
	}

	// The header is authenticated too: another key id makes it fail.
	tampered := bytes.Clone(wrappedNew)
	tampered[0] = 0x02
	if _, err := rotated.Unwrap(tampered, aad); err == nil {
		t.Error("unwrapped with a changed header")
	}
	if _, err := NewKeyWrapper(newKey, newKey); err == nil {
		t.Error("the same key accepted twice")
	}
}

func TestSealedBox(t *testing.T) {
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("installation")
	box, err := Seal(client.PublicKey().Bytes(), []byte("database keys"), aad)
	if err != nil {
		t.Fatal(err)
	}

	plain, err := OpenSealed(client, box, aad)
	if err != nil || string(plain) != "database keys" {
		t.Fatalf("open = %q, %v", plain, err)
	}

	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	if _, err := OpenSealed(other, box, aad); err == nil {
		t.Error("another key opened the box")
	}
	if _, err := OpenSealed(client, box, []byte("other installation")); err == nil {
		t.Error("box opened with the wrong AAD")
	}
}

// Fixed vector shared with the desktop app's tests, so both sides provably derive the same key.
func TestSealedBoxKeyVector(t *testing.T) {
	shared := bytes.Repeat([]byte{1}, 32)
	clientPub := bytes.Repeat([]byte{2}, 32)
	serverPub := bytes.Repeat([]byte{3}, 32)
	key, err := sealedBoxKey(shared, clientPub, serverPub)
	if err != nil {
		t.Fatal(err)
	}
	const want = "77defcb63219db93339edc125d4289adb3e97e0eceb698e237e137f222e0a387"
	if got := hex.EncodeToString(key); got != want {
		t.Fatalf("sealed box key = %s, want %s", got, want)
	}
}

func TestSignedSealedBox(t *testing.T) {
	signer, err := NewSigner(RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	client, _ := ecdh.X25519().GenerateKey(rand.Reader)
	clientPub := client.PublicKey().Bytes()
	aad := bytes.Repeat([]byte{9}, 16)
	box, err := Seal(clientPub, []byte("database keys"), aad)
	if err != nil {
		t.Fatal(err)
	}
	signer.SignSealedBox(box, clientPub, aad)
	if !VerifySealedBox(signer.PublicKey(), box, clientPub, aad) {
		t.Fatal("signature does not verify")
	}

	// Someone in the middle who swapped the client's key for their own cannot pass
	// the box off as sealed to the client.
	attacker, _ := ecdh.X25519().GenerateKey(rand.Reader)
	if VerifySealedBox(signer.PublicKey(), box, attacker.PublicKey().Bytes(), aad) {
		t.Error("signature verifies for another client key")
	}
	if VerifySealedBox(signer.PublicKey(), box, clientPub, bytes.Repeat([]byte{8}, 16)) {
		t.Error("signature verifies for another installation")
	}
	other, _ := NewSigner(RandomBytes(32))
	if VerifySealedBox(other.PublicKey(), box, clientPub, aad) {
		t.Error("signature verifies with another server key")
	}
	for name, tamper := range map[string]func(b *dentalv1.SealedBox){
		"server key": func(b *dentalv1.SealedBox) { b.ServerPublicKey[0] ^= 1 },
		"nonce":      func(b *dentalv1.SealedBox) { b.Nonce[0] ^= 1 },
		"ciphertext": func(b *dentalv1.SealedBox) { b.Ciphertext[0] ^= 1 },
		"signature":  func(b *dentalv1.SealedBox) { b.Signature[0] ^= 1 },
		"unsigned":   func(b *dentalv1.SealedBox) { b.Signature = nil },
	} {
		changed := proto.Clone(box).(*dentalv1.SealedBox)
		tamper(changed)
		if VerifySealedBox(signer.PublicKey(), changed, clientPub, aad) {
			t.Errorf("signature verifies with a changed %s", name)
		}
	}
}

// Fixed vector shared with the desktop app's tests, so both sides provably sign and
// verify the same bytes.
func TestSealedBoxSignatureVector(t *testing.T) {
	signer, err := NewSigner(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	box := &dentalv1.SealedBox{
		ServerPublicKey: bytes.Repeat([]byte{3}, 32),
		Nonce:           bytes.Repeat([]byte{5}, 24),
		Ciphertext:      []byte("ciphertext"),
	}
	signer.SignSealedBox(box, bytes.Repeat([]byte{2}, 32), bytes.Repeat([]byte{6}, 16))
	const want = "56b91b7af6f68c1870b484be387855ca01d6fb5dc957b3dd80e1cdd6d7e0390ba8cb8a3b40110bd4ffda78ebb1992378411a372db43ae5f38fe3c86168fb2f01"
	if got := hex.EncodeToString(box.GetSignature()); got != want {
		t.Fatalf("sealed box signature = %s, want %s", got, want)
	}
}

func TestSigner(t *testing.T) {
	s, err := NewSigner(RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	sig := s.Sign([]byte("grant"))
	if !ed25519.Verify(s.PublicKey(), []byte("grant"), sig) {
		t.Error("signature does not verify")
	}
	if ed25519.Verify(s.PublicKey(), []byte("changed"), sig) {
		t.Error("signature verifies for another message")
	}
}

func TestTokens(t *testing.T) {
	token, hash := NewToken()
	if !bytes.Equal(HashToken(token), hash) {
		t.Error("token hash mismatch")
	}
	secret := RandomBytes(32)
	if !SecretMatches(secret, HashSecret(secret)) || SecretMatches(RandomBytes(32), HashSecret(secret)) {
		t.Error("secret comparison wrong")
	}
}

func TestTokenSigner(t *testing.T) {
	signer, err := NewTokenSigner(RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	claims := TokenClaims{Subject: "admin", SessionID: "session", Audience: "panel", IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix()}
	token, err := signer.Sign(claims)
	if err != nil {
		t.Fatal(err)
	}

	got, err := signer.Verify(token, "panel", now)
	if err != nil || got != claims {
		t.Fatalf("verify = %+v, %v", got, err)
	}

	header, rest, _ := strings.Cut(token, ".")
	payload, signature, _ := strings.Cut(rest, ".")
	forged, _ := json.Marshal(TokenClaims{Subject: "other", SessionID: "session", Audience: "panel", ExpiresAt: now.Add(time.Hour).Unix()})
	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	other, _ := NewTokenSigner(RandomBytes(32))
	otherToken, _ := other.Sign(claims)

	for name, tc := range map[string]struct {
		token, audience string
		at              time.Time
	}{
		"expired":        {token, "panel", now.Add(time.Hour)},
		"other audience": {token, "app", now},
		"other key":      {otherToken, "panel", now},
		"changed claims": {header + "." + base64.RawURLEncoding.EncodeToString(forged) + "." + signature, "panel", now},
		"alg none":       {none + "." + payload + ".", "panel", now},
		"no signature":   {header + "." + payload, "panel", now},
		"bad signature":  {header + "." + payload + ".!!", "panel", now},
		"empty":          {"", "panel", now},
		"too many parts": {token + ".x", "panel", now},
	} {
		if _, err := signer.Verify(tc.token, tc.audience, tc.at); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", name, err)
		}
	}
}
