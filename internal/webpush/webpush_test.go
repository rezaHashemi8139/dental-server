package webpush

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func decode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The example of RFC 8291, appendix A.
func TestEncryptExample(t *testing.T) {
	sender, err := ecdh.P256().NewPrivateKey(decode(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := ecdh.P256().NewPublicKey(decode(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := encryptWith(sender, decode(t, "DGv6ra1nlYgDCS1FRnbzlw"), browser, decode(t, "BTBZMqHH6r4Tts7J_aSIgg"),
		[]byte("When I grow up, I want to be a watermelon"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if s := base64.RawURLEncoding.EncodeToString(got); s != want {
		t.Errorf("encrypted = %s\nwant %s", s, want)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testSubscription(t *testing.T) Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Subscription{Endpoint: "https://fcm.googleapis.com/fcm/send/secret-id", P256DH: key.PublicKey().Bytes(), Auth: make([]byte, 16)}
}

func testClient(t *testing.T, f roundTrip) *Client {
	t.Helper()
	key := make([]byte, 32)
	key[31] = 7
	c, err := newClient(key, "mailto:test@example.com", f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSend(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var sent *http.Request
	var body []byte
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		sent = r
		body, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody}, nil
	})
	c.now = func() time.Time { return now }
	s := testSubscription(t)
	if err := c.Send(context.Background(), s, []byte("hello"), 90*time.Minute); err != nil {
		t.Fatal(err)
	}
	if sent.Method != http.MethodPost || sent.URL.String() != s.Endpoint || sent.Header.Get("TTL") != "5400" ||
		sent.Header.Get("Content-Encoding") != "aes128gcm" || strings.Contains(string(body), "hello") || len(body) != 16+4+1+65+5+1+16 {
		t.Errorf("request = %v, %d bytes", sent, len(body))
	}

	// The signature: for this push service only, and made with the public key that is sent.
	token, key, ok := strings.Cut(strings.TrimPrefix(sent.Header.Get("Authorization"), "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if !ok || key != c.PublicKey() || len(parts) != 3 {
		t.Fatalf("authorization = %q", sent.Header.Get("Authorization"))
	}
	public, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), decode(t, key))
	if err != nil {
		t.Fatal(err)
	}
	hash, signature := sha256.Sum256([]byte(parts[0]+"."+parts[1])), decode(t, parts[2])
	if !ecdsa.Verify(public, hash[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		t.Error("the signature is wrong")
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(decode(t, parts[1]), &claims); err != nil || claims.Aud != "https://fcm.googleapis.com" ||
		claims.Sub != "mailto:test@example.com" || claims.Exp != now.Add(tokenTTL).Unix() {
		t.Errorf("claims = %+v, %v", claims, err)
	}

	if err := c.Send(context.Background(), s, make([]byte, MaxPayload+1), time.Hour); err == nil {
		t.Error("a message that is too long was sent")
	}
}

func TestSendErrors(t *testing.T) {
	for code, want := range map[int]error{
		http.StatusNotFound: ErrGone, http.StatusGone: ErrGone, http.StatusTooManyRequests: ErrTemporary, http.StatusBadGateway: ErrTemporary,
		http.StatusForbidden: nil, http.StatusBadRequest: nil, http.StatusFound: nil,
	} {
		requests := 0
		c := testClient(t, func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: code, Body: http.NoBody, Header: http.Header{"Location": {"https://fcm.googleapis.com/other"}}}, nil
		})
		err := c.Send(context.Background(), testSubscription(t), nil, time.Hour)
		if err == nil || requests != 1 || want != nil && !errors.Is(err, want) ||
			want == nil && (errors.Is(err, ErrGone) || errors.Is(err, ErrTemporary)) || strings.Contains(err.Error(), "secret-id") {
			t.Errorf("%d: %v after %d requests", code, err, requests)
		}
	}
	c := testClient(t, func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
	err := c.Send(context.Background(), testSubscription(t), nil, time.Hour)
	if !errors.Is(err, ErrTemporary) || !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "secret-id") {
		t.Errorf("no connection: %v", err)
	}
}

func TestSubscriptionCheck(t *testing.T) {
	c := testClient(t, func(*http.Request) (*http.Response, error) {
		t.Error("a request was sent")
		return nil, io.EOF
	})
	for _, endpoint := range []string{
		"https://fcm.googleapis.com/fcm/send/a", "https://updates.push.services.mozilla.com/wpush/v2/a",
		"https://web.push.apple.com/a", "https://wns2-par02p.notify.windows.com/w/?token=a",
	} {
		s := testSubscription(t)
		s.Endpoint = endpoint
		if err := s.Check(); err != nil {
			t.Errorf("%s: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"", "http://fcm.googleapis.com/a", "https://localhost/a", "https://127.0.0.1/a", "https://example.com/fcm.googleapis.com",
		"https://fcm.googleapis.com.example.com/a", "https://evilfcm.googleapis.com/a", "https://evilpush.apple.com/a", "https://.push.apple.com/a",
		"https://fcm.googleapis.com:8443/a", "https://user@fcm.googleapis.com/a", "https://example.com#.push.apple.com", "//fcm.googleapis.com/a",
		"https://fcm.googleapis.com/" + strings.Repeat("a", maxEndpoint),
	} {
		s := testSubscription(t)
		s.Endpoint = endpoint
		if s.Check() == nil || c.Send(context.Background(), s, nil, time.Hour) == nil {
			t.Errorf("%s was accepted", endpoint)
		}
	}
	s := testSubscription(t)
	s.P256DH = make([]byte, 65)
	if s.Check() == nil {
		t.Error("a key that is no point was accepted")
	}
	s = testSubscription(t)
	s.Auth = s.Auth[:15]
	if s.Check() == nil {
		t.Error("a short auth secret was accepted")
	}
}

func TestNewRefusesBadKeys(t *testing.T) {
	for _, key := range [][]byte{nil, make([]byte, 32), make([]byte, 31)} {
		if _, err := New(key, "mailto:test@example.com"); err == nil {
			t.Errorf("a key of %d zeros was accepted", len(key))
		}
	}
}
