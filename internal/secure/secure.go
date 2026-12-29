// Package secure holds the server's cryptography: password hashing, encryption
// of stored keys, sealing keys to a client, signing offline grants and tokens.
// The desktop app implements the client side of SealedBox and the grant check;
// both must follow the scheme documented in proto/dental/v1/crypto.proto.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"

	dentalv1 "dental-server/gen/dental/v1"
)

// RandomBytes returns n bytes from the system CSPRNG.
func RandomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) // never fails (crypto/rand panics on failure)
	return b
}

// Wipe overwrites a secret in memory once it is no longer needed.
func Wipe(b []byte) {
	clear(b)
}

// ---------------------------------------------------------------------------
// Passwords: Argon2id, stored in the PHC string format.

const (
	argonMemoryKiB = 19 * 1024 // OWASP minimum recommendation for Argon2id
	argonTime      = 2
	argonThreads   = 1
	argonKeyLen    = 32
	argonSaltLen   = 16
)

var b64 = base64.RawStdEncoding

func HashPassword(password string) string {
	salt := RandomBytes(argonSaltLen)
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemoryKiB, argonTime, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(hash))
}

// dummyHash is checked when a user does not exist, so a login takes the same
// time whether or not the username is known.
var dummyHash = HashPassword("dummy password for timing")

// VerifyPassword reports whether password matches encoded. An empty encoded
// value (unknown user) is compared against a dummy hash and never matches.
func VerifyPassword(password, encoded string) bool {
	known := encoded != ""
	if !known {
		encoded = dummyHash
	}

	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var version int
	var memory, time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false
	}
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}

	got := argon2.IDKey([]byte(password), salt, time, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1 && known
}

// ---------------------------------------------------------------------------
// Keys at rest: AES-256-GCM with the server's key-encryption keys.
//
// Wrapped format:
//
//	0x01 || key id (4 bytes) || nonce (12) || AES-256-GCM(plain, aad = 0x01 || key id || aad)
//
// The key id names the key-encryption key that wrapped it (see KeyEncryptionKeyID), so
// that key can be replaced: new keys are wrapped with the current one, earlier
// ones still unwrap with a previous one until they are wrapped again (NeedsRewrap).
// Keys wrapped before the format had a header (nonce || ciphertext, aad alone) still unwrap.

const (
	wrapFormatV1  = 0x01
	keyIDLength   = 4
	wrapHeaderLen = 1 + keyIDLength
	keyIDContext  = "dental/key-encryption-key-id/v1"
)

type wrapKey struct {
	id   [keyIDLength]byte
	aead cipher.AEAD
}

type KeyWrapper struct {
	// Wraps every new key.
	current wrapKey
	// The current key first, then the previous ones: all of them unwrap.
	all []wrapKey
}

// KeyEncryptionKeyID identifies a key-encryption key without revealing it.
func KeyEncryptionKeyID(key []byte) [keyIDLength]byte {
	sum := sha256.Sum256(append([]byte(keyIDContext), key...))
	return [keyIDLength]byte(sum[:keyIDLength])
}

// NewKeyWrapper takes the current key-encryption key, which wraps new keys, and any
// previous ones, which only unwrap keys they wrapped earlier. All are 32 bytes.
func NewKeyWrapper(current []byte, previous ...[]byte) (*KeyWrapper, error) {
	w := &KeyWrapper{}
	seen := map[[keyIDLength]byte]bool{}
	for i, key := range append([][]byte{current}, previous...) {
		if len(key) != 32 {
			return nil, errors.New("key-encryption key must be 32 bytes")
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		k := wrapKey{id: KeyEncryptionKeyID(key), aead: aead}
		if seen[k.id] {
			return nil, errors.New("the same key-encryption key is given twice")
		}
		seen[k.id] = true
		if i == 0 {
			w.current = k
		}
		w.all = append(w.all, k)
	}
	return w, nil
}

func wrapHeader(id [keyIDLength]byte) []byte {
	return append([]byte{wrapFormatV1}, id[:]...)
}

// Wrap encrypts plain with the current key-encryption key, bound to aad.
func (w *KeyWrapper) Wrap(plain, aad []byte) []byte {
	header := wrapHeader(w.current.id)
	nonce := RandomBytes(w.current.aead.NonceSize())
	out := append(append([]byte{}, header...), nonce...)
	return w.current.aead.Seal(out, nonce, plain, append(append([]byte{}, header...), aad...))
}

// Unwrap decrypts data from Wrap (or the older format without a header) bound to aad.
func (w *KeyWrapper) Unwrap(data, aad []byte) ([]byte, error) {
	if k, ok := w.keyFor(data); ok {
		rest := data[wrapHeaderLen:]
		n := k.aead.NonceSize()
		if len(rest) < n {
			return nil, errors.New("wrapped key too short")
		}
		return k.aead.Open(nil, rest[:n], rest[n:], append(append([]byte{}, data[:wrapHeaderLen]...), aad...))
	}
	// The format without a header names no key: try each one.
	for _, k := range w.all {
		n := k.aead.NonceSize()
		if len(data) < n {
			return nil, errors.New("wrapped key too short")
		}
		if plain, err := k.aead.Open(nil, data[:n], data[n:], aad); err == nil {
			return plain, nil
		}
	}
	return nil, errors.New("wrapped key cannot be opened with any key-encryption key")
}

// keyFor returns the key that data names in its header, if it has one naming a known key.
func (w *KeyWrapper) keyFor(data []byte) (wrapKey, bool) {
	if len(data) < wrapHeaderLen || data[0] != wrapFormatV1 {
		return wrapKey{}, false
	}
	for _, k := range w.all {
		if [keyIDLength]byte(data[1:wrapHeaderLen]) == k.id {
			return k, true
		}
	}
	return wrapKey{}, false
}

// NeedsRewrap reports whether data was not wrapped with the current key-encryption
// key in the current format, so it should be unwrapped and wrapped again.
func (w *KeyWrapper) NeedsRewrap(data []byte) bool {
	k, ok := w.keyFor(data)
	return !ok || k.id != w.current.id
}

// ---------------------------------------------------------------------------
// SealedBox: X25519 + HKDF-SHA256 + XChaCha20-Poly1305 (see crypto.proto).

const sealedBoxInfo = "dental/sealed-box/v1"

func sealedBoxKey(shared, clientPub, serverPub []byte) ([]byte, error) {
	salt := append(append([]byte{}, clientPub...), serverPub...)
	return hkdf.Key(sha256.New, shared, salt, sealedBoxInfo, chacha20poly1305.KeySize)
}

// Seal encrypts plain so only the holder of the private key for clientPublicKey can read it.
func Seal(clientPublicKey, plain, aad []byte) (*dentalv1.SealedBox, error) {
	clientPub, err := ecdh.X25519().NewPublicKey(clientPublicKey)
	if err != nil {
		return nil, fmt.Errorf("client public key: %w", err)
	}
	serverPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := serverPriv.ECDH(clientPub)
	if err != nil {
		return nil, fmt.Errorf("key agreement: %w", err)
	}
	defer Wipe(shared)

	serverPub := serverPriv.PublicKey().Bytes()
	key, err := sealedBoxKey(shared, clientPublicKey, serverPub)
	if err != nil {
		return nil, err
	}
	defer Wipe(key)

	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := RandomBytes(aead.NonceSize())
	return &dentalv1.SealedBox{
		ServerPublicKey: serverPub,
		Nonce:           nonce,
		Ciphertext:      aead.Seal(nil, nonce, plain, aad),
	}, nil
}

// OpenSealed is the client side of Seal. The server never needs it; it exists for tests.
func OpenSealed(clientPrivate *ecdh.PrivateKey, box *dentalv1.SealedBox, aad []byte) ([]byte, error) {
	serverPub, err := ecdh.X25519().NewPublicKey(box.GetServerPublicKey())
	if err != nil {
		return nil, err
	}
	shared, err := clientPrivate.ECDH(serverPub)
	if err != nil {
		return nil, err
	}
	key, err := sealedBoxKey(shared, clientPrivate.PublicKey().Bytes(), box.GetServerPublicKey())
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, box.GetNonce(), box.GetCiphertext(), aad)
}

// sealedBoxSignatureContext separates SealedBox signatures from every other message
// the same key signs (offline grants).
const sealedBoxSignatureContext = "dental/sealed-box-signature/v1"

// sealedBoxSigningInput is what a SealedBox signature covers (see crypto.proto).
// Every part but the ciphertext has a fixed length, so the concatenation is unambiguous.
func sealedBoxSigningInput(box *dentalv1.SealedBox, clientPublicKey, aad []byte) []byte {
	var b []byte
	b = append(b, sealedBoxSignatureContext...)
	b = append(b, aad...)
	b = append(b, clientPublicKey...)
	b = append(b, box.GetServerPublicKey()...)
	b = append(b, box.GetNonce()...)
	return append(b, box.GetCiphertext()...)
}

// SignSealedBox signs a box made by Seal for clientPublicKey and aad, so the client
// can tell it comes from this server and was sealed to its own key.
func (s *Signer) SignSealedBox(box *dentalv1.SealedBox, clientPublicKey, aad []byte) {
	box.Signature = s.Sign(sealedBoxSigningInput(box, clientPublicKey, aad))
}

// VerifySealedBox is the client side of SignSealedBox. The server never needs it; it exists for tests.
func VerifySealedBox(serverKey ed25519.PublicKey, box *dentalv1.SealedBox, clientPublicKey, aad []byte) bool {
	return len(box.GetSignature()) == ed25519.SignatureSize &&
		ed25519.Verify(serverKey, sealedBoxSigningInput(box, clientPublicKey, aad), box.GetSignature())
}

// peerCertificateSignatureContext separates peer certificate signatures from every
// other message the same key signs (offline grants, sealed boxes).
const peerCertificateSignatureContext = "dental/peer-certificate/v1"

// SignPeerCertificate signs a serialized PeerCertificate (see crypto.proto).
func (s *Signer) SignPeerCertificate(certificate []byte) []byte {
	return s.Sign(append([]byte(peerCertificateSignatureContext), certificate...))
}

// VerifyPeerCertificate is the client side of SignPeerCertificate. The server never needs it; it exists for tests.
func VerifyPeerCertificate(serverKey ed25519.PublicKey, signed *dentalv1.SignedPeerCertificate) bool {
	return len(signed.GetSignature()) == ed25519.SignatureSize &&
		ed25519.Verify(serverKey, append([]byte(peerCertificateSignatureContext), signed.GetCertificate()...), signed.GetSignature())
}

// speechModelSignatureContext separates speech model signatures from every other message the same key signs.
const speechModelSignatureContext = "dental/speech-model/v1"

// SignSpeechModel signs the description of the speech model on offer (see internal/releases), which holds the
// hashes of its files.
func (s *Signer) SignSpeechModel(description []byte) []byte {
	return s.Sign(append([]byte(speechModelSignatureContext), description...))
}

// ---------------------------------------------------------------------------
// Offline grants: Ed25519.

type Signer struct {
	key ed25519.PrivateKey
}

// NewSigner takes a 32-byte Ed25519 seed.
func NewSigner(seed []byte) (*Signer, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("signing key must be a 32-byte Ed25519 seed")
	}
	return &Signer{key: ed25519.NewKeyFromSeed(seed)}, nil
}

func (s *Signer) Sign(message []byte) []byte {
	return ed25519.Sign(s.key, message)
}

func (s *Signer) PublicKey() ed25519.PublicKey {
	return s.key.Public().(ed25519.PublicKey)
}

// ---------------------------------------------------------------------------
// Tokens and secrets: random values the server only stores as SHA-256 hashes.

// NewToken returns a random session token and the hash to store.
func NewToken() (token string, hash []byte) {
	token = base64.RawURLEncoding.EncodeToString(RandomBytes(32))
	return token, HashToken(token)
}

func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func HashSecret(secret []byte) []byte {
	sum := sha256.Sum256(secret)
	return sum[:]
}

// SecretMatches compares a secret with its stored hash in constant time.
func SecretMatches(secret, storedHash []byte) bool {
	return subtle.ConstantTimeCompare(HashSecret(secret), storedHash) == 1
}

// ---------------------------------------------------------------------------
// Admin tokens: JSON Web Tokens (RFC 7519) signed with HMAC-SHA256 (HS256).

// ErrInvalidToken is returned for a token that is malformed, not signed with
// this key, meant for another audience or expired.
var ErrInvalidToken = errors.New("invalid token")

// TokenClaims are the claims of a token issued by TokenSigner.
type TokenClaims struct {
	// Who the token is for, e.g. an administrator's id.
	Subject string `json:"sub"`
	// The server-side session the token belongs to, checked on every use so the
	// token stops working as soon as that session is revoked.
	SessionID string `json:"sid"`
	Audience  string `json:"aud"`
	// Seconds since the Unix epoch.
	IssuedAt  int64 `json:"iat"`
	ExpiresAt int64 `json:"exp"`
}

// TokenSigner issues and verifies HS256 JSON Web Tokens.
type TokenSigner struct {
	key []byte
}

// tokenHeader is the only header TokenSigner writes or accepts, so a token can
// never choose its own algorithm (e.g. "none").
var tokenHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

// NewTokenSigner takes a 32-byte HMAC key.
func NewTokenSigner(key []byte) (*TokenSigner, error) {
	if len(key) != 32 {
		return nil, errors.New("token key must be 32 bytes")
	}
	return &TokenSigner{key: key}, nil
}

func (s *TokenSigner) mac(signingInput string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(signingInput))
	return m.Sum(nil)
}

// Sign returns the token for claims.
func (s *TokenSigner) Sign(claims TokenClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := tokenHeader + "." + base64.RawURLEncoding.EncodeToString(payload)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(s.mac(signingInput)), nil
}

// Verify checks the token's signature, audience and expiry at now, and returns its claims.
func (s *TokenSigner) Verify(token, audience string, now time.Time) (TokenClaims, error) {
	header, rest, ok1 := strings.Cut(token, ".")
	payload, signature, ok2 := strings.Cut(rest, ".")
	if !ok1 || !ok2 || header != tokenHeader {
		return TokenClaims{}, ErrInvalidToken
	}
	got, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(got, s.mac(header+"."+payload)) {
		return TokenClaims{}, ErrInvalidToken
	}

	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return TokenClaims{}, ErrInvalidToken
	}
	var claims TokenClaims
	if err := json.Unmarshal(data, &claims); err != nil {
		return TokenClaims{}, ErrInvalidToken
	}
	if claims.Audience != audience || now.Unix() >= claims.ExpiresAt {
		return TokenClaims{}, ErrInvalidToken
	}
	return claims, nil
}
