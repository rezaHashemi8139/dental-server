package logging

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"dental-server/internal/secure"
)

const redacted = "[redacted]"

// tokenPattern matches any AvalAI key, also one that is not ours.
var tokenPattern = regexp.MustCompile(`aa-[A-Za-z0-9_-]{8,}`)

// protected replaces the value given to Protect; nil before that.
var protected atomic.Pointer[strings.Replacer]

// Protect makes Redact replace the secret wherever it appears, also in the usual ways of
// writing it differently (quoted, bytes, hex, base64, URL). A second call replaces the first.
func Protect(secret secure.Secret) {
	if !secret.IsSet() {
		protected.Store(nil)
		return
	}
	var pairs []string
	for _, form := range forms(secret.Reveal()) {
		pairs = append(pairs, form, redacted)
	}
	protected.Store(strings.NewReplacer(pairs...))
}

// Redact returns text without the protected secret and without anything that looks like an AvalAI key.
func Redact(text string) string {
	if replacer := protected.Load(); replacer != nil {
		text = replacer.Replace(text)
	}
	return tokenPattern.ReplaceAllString(text, redacted)
}

func forms(value string) []string {
	quoted := strconv.Quote(value)
	hexText := hex.EncodeToString([]byte(value))
	list := []string{
		value,
		quoted[1 : len(quoted)-1],
		url.QueryEscape(value),
		url.PathEscape(value),
		hexText,
		strings.ToUpper(hexText),
		// A byte slice printed with %v and with %#v.
		strings.Trim(fmt.Sprint([]byte(value)), "[]"),
		strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%#v", []byte(value)), "[]byte{"), "}"),
	}
	// Base64 of a longer text that contains the value: its characters depend on how many
	// bytes come before it, and the first and last ones also on its neighbours.
	for before := range 3 {
		padded := append(make([]byte, before), value...)
		for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			text := encoding.EncodeToString(padded)
			first, last := (before*8+5)/6, len(padded)*8/6
			list = append(list, text[first:last])
		}
	}
	return list
}
