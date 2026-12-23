package secure

import (
	"bytes"
	"testing"
)

func TestTurnState(t *testing.T) {
	oldKey, newKey := RandomBytes(32), RandomBytes(32)
	before, err := NewTurnKeys(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := NewTurnKeys(newKey, oldKey)
	without, _ := NewTurnKeys(newKey)
	turn, installation, user := []byte("turn"), []byte("installation"), []byte("user")
	content := []byte("a patient's name")

	sealed := before.Seal(content, turn, installation, user)
	if bytes.Contains(sealed, content) || bytes.Equal(sealed, before.Seal(content, turn, installation, user)) {
		t.Error("not encrypted, or twice the same nonce")
	}
	for name, keys := range map[string]*TurnKeys{"same key": before, "after a rotation": after} {
		if plain, err := keys.Open(sealed, turn, installation, user); err != nil || !bytes.Equal(plain, content) {
			t.Errorf("%s: %q, %v", name, plain, err)
		}
	}
	if _, err := without.Open(sealed, turn, installation, user); err == nil {
		t.Error("opened without the previous key")
	}
	for name, args := range map[string][3][]byte{
		"another turn": {[]byte("other"), installation, user}, "another installation": {turn, []byte("other"), user},
		"another user": {turn, installation, []byte("other")}, "moved border": {[]byte("turni"), []byte("nstallation"), user},
	} {
		if _, err := before.Open(sealed, args[0], args[1], args[2]); err == nil {
			t.Errorf("opened for %s", name)
		}
	}
	for i := range sealed {
		broken := bytes.Clone(sealed)
		broken[i] ^= 1
		if _, err := before.Open(broken, turn, installation, user); err == nil {
			t.Fatalf("opened with byte %d changed", i)
		}
	}
	if _, err := before.Open(sealed[:10], turn, installation, user); err == nil {
		t.Error("opened a part")
	}
	if _, err := NewTurnKeys(oldKey[:16]); err == nil {
		t.Error("accepted a short key")
	}
}

func TestRequestMAC(t *testing.T) {
	oldKey, newKey := RandomBytes(32), RandomBytes(32)
	before, _ := NewTurnKeys(oldKey)
	after, _ := NewTurnKeys(newKey, oldKey)
	mac := before.RequestMAC([]byte("ab"), []byte("c"))
	if len(mac) != 32 || !before.IsRequest(mac, []byte("ab"), []byte("c")) || !after.IsRequest(mac, []byte("ab"), []byte("c")) {
		t.Error("the same request is not recognised")
	}
	if before.IsRequest(mac, []byte("a"), []byte("bc")) || before.IsRequest(mac, []byte("ab"), []byte("d")) || before.IsRequest(nil, []byte("ab"), []byte("c")) {
		t.Error("another request is taken for the same")
	}
}
