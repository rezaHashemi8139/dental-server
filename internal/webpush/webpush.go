// Package webpush sends Web Push messages (RFC 8030) to browsers, encrypted so that the push
// service cannot read them (RFC 8291) and signed with the server's own key (VAPID, RFC 8292).
package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxPayload is the longest message: with the encryption it stays below the 4096 bytes
	// that every push service accepts.
	MaxPayload = 3900
	// maxEndpoint is the longest address of a subscription.
	maxEndpoint = 2048

	sendTimeout = 10 * time.Second
	// How long the signature of a request is valid: push services allow at most 24 hours.
	tokenTTL = 12 * time.Hour
	// The one record of the message (RFC 8188).
	recordSize = 4096
)

// What a push service can answer, for errors.Is. Anything else is a refusal for good.
var (
	// ErrGone means that the subscription does not exist any more.
	ErrGone = errors.New("the push subscription is gone")
	// ErrTemporary means that the same message may succeed later.
	ErrTemporary = errors.New("the push service cannot take the message now")
)

// Subscription is what a browser's PushSubscription holds. The endpoint is a secret: whoever
// has it and the keys can send to the browser.
type Subscription struct {
	Endpoint string
	// The browser's public key: an uncompressed point of P-256, 65 bytes.
	P256DH []byte
	// 16 bytes.
	Auth []byte
}

// serviceHosts are the push services of the browsers; one that starts with a dot stands for
// every host below it. The address of a subscription comes from a client, so nothing else is
// ever asked.
var serviceHosts = []string{
	"fcm.googleapis.com",         // Chrome, Edge on Android, Samsung Internet, Opera
	".push.services.mozilla.com", // Firefox
	".push.apple.com",            // Safari
	".notify.windows.com",        // Edge on Windows
}

// Check reports what is wrong with a subscription, without its endpoint.
func (s Subscription) Check() error {
	_, _, err := s.parse()
	return err
}

func (s Subscription) parse() (*url.URL, *ecdh.PublicKey, error) {
	u, err := url.Parse(s.Endpoint)
	if err != nil || len(s.Endpoint) > maxEndpoint || u.Scheme != "https" || u.User != nil || u.Fragment != "" || !knownHost(u.Host) {
		return nil, nil, errors.New("the endpoint is not an address of a known push service")
	}
	key, err := ecdh.P256().NewPublicKey(s.P256DH)
	if err != nil {
		return nil, nil, errors.New("the key is not a point of P-256")
	}
	if len(s.Auth) != 16 {
		return nil, nil, errors.New("the auth secret is not 16 bytes")
	}
	return u, key, nil
}

// knownHost takes the host with its port, so an address with a port is refused.
func knownHost(host string) bool {
	for _, known := range serviceHosts {
		if host == known && known[0] != '.' || known[0] == '.' && strings.HasSuffix(host, known) && len(host) > len(known) {
			return true
		}
	}
	return false
}

// Client sends messages with one VAPID key.
type Client struct {
	key     *ecdsa.PrivateKey
	public  string
	subject string
	http    *http.Client
	now     func() time.Time
}

// New returns a client for a private key of P-256 (32 bytes). subject is a mailto: or https:
// address at which the push services can reach whoever runs the server.
func New(privateKey []byte, subject string) (*Client, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return newClient(privateKey, subject, &http.Transport{
		// Not http.DefaultTransport: that one takes a proxy from the environment.
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    sendTimeout,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConns:           10,
		IdleConnTimeout:        90 * time.Second,
	})
}

func newClient(privateKey []byte, subject string, transport http.RoundTripper) (*Client, error) {
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), privateKey)
	if err != nil {
		return nil, errors.New("the VAPID private key is not a key of P-256")
	}
	public, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("VAPID public key: %w", err)
	}
	return &Client{
		key: key, public: base64.RawURLEncoding.EncodeToString(public), subject: subject, now: time.Now,
		http: &http.Client{
			Transport: transport,
			Timeout:   sendTimeout,
			// A redirect could lead anywhere: it is an answer like any other, and a refusal.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// PublicKey is the key browsers subscribe with (applicationServerKey): base64url, unpadded.
func (c *Client) PublicKey() string { return c.public }

// Send sends one message. The push service keeps it for ttl if the browser is offline. Errors
// never contain the endpoint.
func (c *Client) Send(ctx context.Context, s Subscription, message []byte, ttl time.Duration) error {
	u, browserKey, err := s.parse()
	if err != nil {
		return err
	}
	body, err := encrypt(browserKey, s.Auth, message)
	if err != nil {
		return err
	}
	authorization, err := c.authorization(u)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid endpoint")
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(int(max(ttl, 0)/time.Second)))
	req.Header.Set("Urgency", "high")

	res, err := c.http.Do(req)
	if err != nil {
		// A *url.Error quotes the address.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return fmt.Errorf("%w: %s: %w", ErrTemporary, u.Host, err)
	}
	defer res.Body.Close()
	switch code := res.StatusCode; {
	case code >= 200 && code < 300:
		return nil
	case code == http.StatusNotFound || code == http.StatusGone:
		return ErrGone
	case code == http.StatusTooManyRequests || code >= 500:
		return fmt.Errorf("%w: %s answered %d", ErrTemporary, u.Host, code)
	default:
		return fmt.Errorf("%s refused the message: %d", u.Host, code)
	}
}

// authorization signs the request for the push service at u (RFC 8292): a JWT with ES256.
func (c *Client) authorization(u *url.URL) (string, error) {
	claims, err := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host, "exp": c.now().Add(tokenTTL).Unix(), "sub": c.subject,
	})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + encode(claims)
	hash := sha256.Sum256([]byte(token))
	r, s, err := ecdsa.Sign(rand.Reader, c.key, hash[:])
	if err != nil {
		return "", fmt.Errorf("sign the push request: %w", err)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return "vapid t=" + token + "." + encode(signature) + ", k=" + c.public, nil
}

// encrypt encrypts a message for one browser with a new key and salt.
func encrypt(browser *ecdh.PublicKey, auth, message []byte) ([]byte, error) {
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	rand.Read(salt) // never fails (crypto/rand panics on failure)
	return encryptWith(sender, salt, browser, auth, message)
}

func encryptWith(sender *ecdh.PrivateKey, salt []byte, browser *ecdh.PublicKey, auth, message []byte) ([]byte, error) {
	if len(message) > MaxPayload {
		return nil, fmt.Errorf("the push message has %d bytes, more than %d", len(message), MaxPayload)
	}
	shared, err := sender.ECDH(browser)
	if err != nil {
		return nil, err
	}
	public := sender.PublicKey().Bytes()
	// RFC 8291, section 3.4.
	info := "WebPush: info\x00" + string(browser.Bytes()) + string(public)
	secret, err := hkdf.Key(sha256.New, shared, auth, info, 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// RFC 8188: salt, record size, length of the key id, key id, then the only record; 2 marks
	// it as the last one.
	out := append([]byte{}, salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(public)))
	out = append(out, public...)
	return gcm.Seal(out, nonce, append(append([]byte{}, message...), 2), nil), nil
}
