package secure

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
)

// redactedText stands for a Secret wherever it is printed.
const redactedText = "[redacted]"

// Secret holds a credential that must never be printed, logged or sent to a client: every
// way of turning it into text gives "[redacted]". Only Reveal returns the value. It is
// behind a function, so that even a %+v of a struct with an unexported Secret field, which
// calls no methods, shows an address and not the value. The zero Secret is empty.
type Secret struct {
	reveal func() string
}

// NewSecret wraps value. An empty value gives an empty Secret.
func NewSecret(value string) Secret {
	if value == "" {
		return Secret{}
	}
	return Secret{reveal: func() string { return value }}
}

// IsSet reports whether there is a value.
func (s Secret) IsSet() bool { return s.reveal != nil }

// Reveal returns the value; "" when there is none.
func (s Secret) Reveal() string {
	if s.reveal == nil {
		return ""
	}
	return s.reveal()
}

func (s Secret) String() string { return redactedText }

func (s Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

func (s Secret) MarshalText() ([]byte, error) { return []byte(redactedText), nil }

func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(redactedText) }

func (s Secret) LogValue() slog.Value { return slog.StringValue(redactedText) }
