// Package config reads server settings from environment variables.
// In development they come from the .env file next to the binary (see .env.example).
//
// Secrets (DATABASE_URL and the keys) can instead be read from a file: set NAME_FILE
// to its path (e.g. a Docker or systemd secret) instead of NAME. Environment variables
// are easier to leak (process listings, crash reports, child processes) than a file
// only the server's user can read.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	// Address to listen on, e.g. ":8080".
	Addr string
	// PostgreSQL connection string.
	DatabaseURL string
	// Encrypts local-database keys stored in PostgreSQL (32 bytes).
	KeyEncryptionKey []byte
	// Key-encryption keys used before KeyEncryptionKey (32 bytes each): they only unwrap
	// keys they wrapped, until `dental-server rewrap-keys` wraps those with the current one.
	PreviousKeyEncryptionKeys [][]byte
	// Ed25519 seed that signs offline grants (32 bytes).
	SigningKey []byte
	// HMAC key that signs the admin panel's session tokens (JWT, 32 bytes).
	AdminTokenKey []byte
	// How long an admin panel session lasts (SESSION_TTL). Desktop app sessions are set
	// by administrators instead (server_settings.session_ttl).
	AdminSessionTTL time.Duration
	// TLS certificate and key. Required unless PlainHTTP.
	TLSCertFile string
	TLSKeyFile  string
	// Serve plain HTTP without a certificate: only for development, or behind a reverse
	// proxy on the same host that serves HTTPS to the clients.
	PlainHTTP bool
	// Header a reverse proxy sets to the client's address (e.g. X-Real-IP), used to limit
	// password guessing per address. Empty: the address of the connection itself.
	ClientIPHeader string
	// Folder with the desktop app release on offer (release.json + installer), see internal/releases.
	UpdatesDir string
}

func Load() (Config, error) {
	// A missing .env is fine: in production the variables come from the environment.
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}

	cfg := Config{
		Addr:           getenv("ADDR", ":8080"),
		TLSCertFile:    os.Getenv("TLS_CERT_FILE"),
		TLSKeyFile:     os.Getenv("TLS_KEY_FILE"),
		ClientIPHeader: strings.TrimSpace(os.Getenv("CLIENT_IP_HEADER")),
		UpdatesDir:     getenv("UPDATES_DIR", "updates"),
	}

	var err error
	if cfg.DatabaseURL, err = secret("DATABASE_URL"); err != nil {
		return Config{}, err
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is not set")
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return Config{}, errors.New("TLS_CERT_FILE and TLS_KEY_FILE must be set together")
	}
	switch plain := strings.TrimSpace(os.Getenv("PLAIN_HTTP")); plain {
	case "", "false":
	case "true":
		cfg.PlainHTTP = true
	default:
		return Config{}, fmt.Errorf("PLAIN_HTTP must be true or false, not %q", plain)
	}
	switch {
	case cfg.PlainHTTP && cfg.TLS():
		return Config{}, errors.New("PLAIN_HTTP=true together with TLS_CERT_FILE: choose one")
	case !cfg.PlainHTTP && !cfg.TLS():
		return Config{}, errors.New("TLS_CERT_FILE and TLS_KEY_FILE are not set: the server only serves HTTPS. " +
			"Set PLAIN_HTTP=true only for development, or behind a reverse proxy that serves HTTPS")
	}

	if cfg.KeyEncryptionKey, err = base64Key("KEY_ENCRYPTION_KEY"); err != nil {
		return Config{}, err
	}
	if cfg.PreviousKeyEncryptionKeys, err = base64Keys("PREVIOUS_KEY_ENCRYPTION_KEYS"); err != nil {
		return Config{}, err
	}
	if cfg.SigningKey, err = base64Key("SIGNING_KEY"); err != nil {
		return Config{}, err
	}
	if cfg.AdminTokenKey, err = base64Key("ADMIN_TOKEN_KEY"); err != nil {
		return Config{}, err
	}
	if cfg.AdminSessionTTL, err = time.ParseDuration(getenv("SESSION_TTL", "12h")); err != nil || cfg.AdminSessionTTL <= 0 {
		return Config{}, fmt.Errorf("SESSION_TTL: invalid duration %q", os.Getenv("SESSION_TTL"))
	}
	return cfg, nil
}

// secret reads a secret from the variable name, or from the file that name_FILE
// points to (surrounding whitespace removed). Empty when neither is set.
func secret(name string) (string, error) {
	value, path := os.Getenv(name), os.Getenv(name+"_FILE")
	switch {
	case value != "" && path != "":
		return "", fmt.Errorf("%s and %s_FILE are both set: choose one", name, name)
	case path != "":
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(data)), nil
	default:
		return value, nil
	}
}

// base64Key reads a required 32-byte key given in base64 (see secret).
func base64Key(name string) ([]byte, error) {
	value, err := secret(name)
	if err != nil {
		return nil, err
	}
	if value == "" {
		return nil, fmt.Errorf("%s is not set", name)
	}
	return decodeKey(name, value)
}

// base64Keys reads optional 32-byte keys in base64, separated by commas, spaces or
// line breaks (see secret).
func base64Keys(name string) ([][]byte, error) {
	value, err := secret(name)
	if err != nil {
		return nil, err
	}
	var keys [][]byte
	for _, field := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		key, err := decodeKey(name, field)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func decodeKey(name, value string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("%s must be 32 bytes in base64", name)
	}
	return key, nil
}

// TLS reports whether the server serves HTTPS itself.
func (c Config) TLS() bool {
	return c.TLSCertFile != ""
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
