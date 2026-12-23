package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// ---- AI turns ----

const (
	turnStateInfo   = "dental/ai-turn-state/v1"
	turnRequestInfo = "dental/ai-request-hmac/v1"
)

type turnKey struct {
	id   [keyIDLength]byte
	aead cipher.AEAD
	mac  []byte
}

// TurnKeys protects the content of the assistant's turns while they run: what people type
// and what the AI answers. Its keys are derived from the key-encryption keys, so they are
// never in the database.
type TurnKeys struct {
	// The current key first, then the previous ones. Only the first seals.
	keys []turnKey
}

// NewTurnKeys derives the keys from the same key-encryption keys as NewKeyWrapper.
func NewTurnKeys(current []byte, previous ...[]byte) (*TurnKeys, error) {
	t := &TurnKeys{}
	for _, key := range append([][]byte{current}, previous...) {
		if len(key) != 32 {
			return nil, errors.New("key-encryption key must be 32 bytes")
		}
		sealKey, err := hkdf.Key(sha256.New, key, nil, turnStateInfo, 32)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(sealKey)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		mac, err := hkdf.Key(sha256.New, key, nil, turnRequestInfo, 32)
		if err != nil {
			return nil, err
		}
		t.keys = append(t.keys, turnKey{id: KeyEncryptionKeyID(key), aead: aead, mac: mac})
	}
	return t, nil
}

// joinFields puts the length before each field, so that no two lists look the same.
func joinFields(fields ...[]byte) []byte {
	var out []byte
	for _, f := range fields {
		out = binary.BigEndian.AppendUint32(out, uint32(len(f)))
		out = append(out, f...)
	}
	return out
}

// Seal encrypts the state of a turn. It opens only for the same turn, installation and user.
// The result starts with the id of its key.
func (t *TurnKeys) Seal(plain, turnID, installationID, userID []byte) []byte {
	k := t.keys[0]
	nonce := RandomBytes(k.aead.NonceSize())
	out := append(append([]byte{}, k.id[:]...), nonce...)
	return k.aead.Seal(out, nonce, plain, joinFields([]byte(turnStateInfo), k.id[:], turnID, installationID, userID))
}

// Open decrypts what Seal made, also with a previous key.
func (t *TurnKeys) Open(sealed, turnID, installationID, userID []byte) ([]byte, error) {
	for _, k := range t.keys {
		n := k.aead.NonceSize()
		if len(sealed) < keyIDLength+n || [keyIDLength]byte(sealed[:keyIDLength]) != k.id {
			continue
		}
		rest := sealed[keyIDLength:]
		return k.aead.Open(nil, rest[:n], rest[n:], joinFields([]byte(turnStateInfo), k.id[:], turnID, installationID, userID))
	}
	return nil, errors.New("turn state cannot be opened with any key")
}

func (k turnKey) sum(fields [][]byte) []byte {
	h := hmac.New(sha256.New, k.mac)
	h.Write(joinFields(fields...))
	return h.Sum(nil)
}

// RequestMAC is a keyed fingerprint of a request, to recognise a repeat of it. Without the
// key it says nothing about the content.
func (t *TurnKeys) RequestMAC(fields ...[]byte) []byte {
	return t.keys[0].sum(fields)
}

// IsRequest reports whether mac was made by RequestMAC from these fields, also with a previous key.
func (t *TurnKeys) IsRequest(mac []byte, fields ...[]byte) bool {
	for _, k := range t.keys {
		if hmac.Equal(mac, k.sum(fields)) {
			return true
		}
	}
	return false
}
