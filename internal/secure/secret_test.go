package secure

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSecretIsNeverPrinted(t *testing.T) {
	const value = "aa-canary-0123456789"
	secret := NewSecret(value)
	if !secret.IsSet() || secret.Reveal() != value {
		t.Fatal("the value is lost")
	}
	if empty := NewSecret(""); empty.IsSet() || empty.Reveal() != "" {
		t.Error("an empty secret is set")
	}

	type holder struct {
		Exported Secret
		hidden   Secret
	}
	h := holder{Exported: secret, hidden: secret}
	encoded, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{string(encoded), secret.LogValue().String()}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		texts = append(texts, fmt.Sprintf(format, secret), fmt.Sprintf(format, h), fmt.Sprintf(format, &h),
			fmt.Sprintf(format, []Secret{secret}))
	}
	for _, text := range texts {
		if strings.Contains(text, value) || strings.Contains(text, fmt.Sprintf("%x", value)) {
			t.Errorf("printed: %s", text)
		}
	}
}
