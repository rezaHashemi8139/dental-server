// Package config reads server settings from environment variables.
// In development they come from the .env file next to the binary (see .env.example).
//
// Secrets (DATABASE_URL, MIGRATION_DATABASE_URL and the keys) can instead be read from a file: set NAME_FILE
// to its path (e.g. a Docker or systemd secret) instead of NAME. Environment variables
// are easier to leak (process listings, crash reports, child processes) than a file
// only the server's user can read.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"dental-server/internal/secure"
)

type Config struct {
	// Address to listen on, e.g. ":8080".
	Addr string
	// PostgreSQL connection string.
	DatabaseURL string
	// Connection string of the tables' owner, used only to apply migrations and grants at
	// start, then closed. Development only: Load refuses it without ALLOW_MIGRATIONS_AT_START.
	// Production runs `dental-server migrate` instead (see LoadMigration). Empty: none.
	MigrationDatabaseURL string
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
	// The one code that logs in to the patient portal until codes can be sent by SMS
	// (PATIENT_LOGIN_TEST_CODE). Only for development. Empty: nobody can log in there.
	PatientLoginTestCode string
	// The key that signs push messages to the browsers of patients (VAPID, P-256, 32 bytes), and
	// the mailto: or https: address the push services get to reach whoever runs the server. Not
	// set: the patient portal offers no notifications.
	VAPIDPrivateKey []byte
	VAPIDSubject    string
	// Folder with the desktop app release on offer (release.json + installer), see internal/releases.
	UpdatesDir string
	// The one key of the AI company AvalAI, for AI calls and for looking up their cost. Not
	// set: the server runs as usual, without AI.
	AvalAIKey secure.Secret
	// AvalAI's address, always avalAIBaseURL.
	AvalAIBaseURL string
}

// avalAIBaseURL is the only address the AvalAI key is ever sent to.
const avalAIBaseURL = "https://api.avalai.ir"

// minAvalAIKeyLength refuses a placeholder: the log filter replaces the key wherever it
// appears, so a word like "test" as the key would blank it out everywhere.
const minAvalAIKeyLength = 16

// loadEnvFile reads .env. A missing one is fine: in production the variables come from the environment.
func loadEnvFile() error {
	err := godotenv.Load()
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return err
	}
	// Not the error itself: it quotes the file, secrets included.
	return errors.New(".env is not valid: check the names, quotes and '=' of every line")
}

// LoadMigration returns MIGRATION_DATABASE_URL for `dental-server migrate`. It reads nothing
// else, so the release step needs none of the server's keys, and it never falls back to
// DATABASE_URL.
func LoadMigration() (string, error) {
	if err := loadEnvFile(); err != nil {
		return "", err
	}
	migrationURL, err := secret("MIGRATION_DATABASE_URL")
	if err != nil {
		return "", err
	}
	if migrationURL == "" {
		return "", errors.New("MIGRATION_DATABASE_URL is not set")
	}
	return migrationURL, nil
}

func Load() (Config, error) {
	if err := loadEnvFile(); err != nil {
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
	if cfg.MigrationDatabaseURL, err = migrationAtStart(); err != nil {
		return Config{}, err
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return Config{}, errors.New("TLS_CERT_FILE and TLS_KEY_FILE must be set together")
	}
	if cfg.PlainHTTP, err = boolean("PLAIN_HTTP"); err != nil {
		return Config{}, err
	}
	switch {
	case cfg.PlainHTTP && cfg.TLS():
		return Config{}, errors.New("PLAIN_HTTP=true together with TLS_CERT_FILE: choose one")
	case !cfg.PlainHTTP && !cfg.TLS():
		return Config{}, errors.New("TLS_CERT_FILE and TLS_KEY_FILE are not set: the server only serves HTTPS. " +
			"Set PLAIN_HTTP=true only for development, or behind a reverse proxy that serves HTTPS")
	}

	if cfg.PatientLoginTestCode, err = patientLoginTestCode(cfg); err != nil {
		return Config{}, err
	}
	if cfg.VAPIDPrivateKey, cfg.VAPIDSubject, err = vapid(); err != nil {
		return Config{}, err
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
	if cfg.AvalAIKey, err = avalAIKey(); err != nil {
		return Config{}, err
	}
	if cfg.AvalAIBaseURL, err = checkAvalAIBaseURL(getenv("AVALAI_BASE_URL", avalAIBaseURL)); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// migrationAtStart returns the owner's connection for migrations at start. The running server
// would hold the owner's password for good, so this needs a second, explicit setting.
func migrationAtStart() (string, error) {
	allowed, err := boolean("ALLOW_MIGRATIONS_AT_START")
	if err != nil {
		return "", err
	}
	migrationURL, err := secret("MIGRATION_DATABASE_URL")
	if err != nil {
		return "", err
	}
	if migrationURL != "" && !allowed {
		return "", errors.New("MIGRATION_DATABASE_URL is set: the running server must not hold the database owner's password. " +
			"Run `dental-server migrate` with it and leave it unset here. Only for development: ALLOW_MIGRATIONS_AT_START=true")
	}
	return migrationURL, nil
}

// patientLoginTestCode reads PATIENT_LOGIN_TEST_CODE: with it, everyone who knows the code
// can log in as every patient. So it is refused together with any setting that a server on
// the internet needs: its own certificate, or the client's address from a reverse proxy.
func patientLoginTestCode(cfg Config) (string, error) {
	code := strings.TrimSpace(os.Getenv("PATIENT_LOGIN_TEST_CODE"))
	if code == "" {
		return "", nil
	}
	if len(code) != 6 || strings.ContainsFunc(code, func(r rune) bool { return r < '0' || r > '9' }) {
		return "", errors.New("PATIENT_LOGIN_TEST_CODE must be 6 digits")
	}
	if cfg.TLS() || cfg.ClientIPHeader != "" {
		return "", errors.New("PATIENT_LOGIN_TEST_CODE lets anyone log in as any patient: only for development, " +
			"never together with TLS_CERT_FILE or CLIENT_IP_HEADER")
	}
	return code, nil
}

// vapid reads VAPID_PRIVATE_KEY (see secret) and VAPID_SUBJECT: both or none.
func vapid() ([]byte, string, error) {
	value, err := secret("VAPID_PRIVATE_KEY")
	if err != nil {
		return nil, "", err
	}
	subject := strings.TrimSpace(os.Getenv("VAPID_SUBJECT"))
	if value == "" && subject == "" {
		return nil, "", nil
	}
	if value == "" || subject == "" {
		return nil, "", errors.New("VAPID_PRIVATE_KEY and VAPID_SUBJECT must be set together")
	}
	u, err := url.Parse(subject)
	if err != nil || !(u.Scheme == "mailto" && strings.Contains(u.Opaque, "@") || u.Scheme == "https" && u.Host != "") {
		return nil, "", errors.New("VAPID_SUBJECT must be a contact: mailto:<email address> or https://<website>")
	}
	key, err := decodeKey("VAPID_PRIVATE_KEY", value)
	return key, subject, err
}

// avalAIKey reads AVALAI_API_KEY (see secret). Its errors never contain the value.
func avalAIKey() (secure.Secret, error) {
	value, err := secret("AVALAI_API_KEY")
	if err != nil {
		return secure.Secret{}, err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return secure.Secret{}, nil
	}
	if len(value) < minAvalAIKeyLength {
		return secure.Secret{}, errors.New("AVALAI_API_KEY is too short to be a key; leave it empty to run without AI")
	}
	// It goes into a header: one word of printable ASCII.
	if strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return secure.Secret{}, errors.New("AVALAI_API_KEY contains a space or another character that no key has")
	}
	return secure.NewSecret(value), nil
}

// checkAvalAIBaseURL accepts only avalAIBaseURL (a final slash is fine), so that no setting
// can send the key to another host.
func checkAvalAIBaseURL(value string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(value), "/"))
	if err != nil || !strings.EqualFold(u.Scheme+"://"+u.Host, avalAIBaseURL) || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("AVALAI_BASE_URL must be " + avalAIBaseURL)
	}
	return avalAIBaseURL, nil
}

// fields splits a list at commas, spaces and line breaks.
func fields(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
}

// boolean reads a setting that is true or false (the default).
func boolean(name string) (bool, error) {
	switch value := strings.TrimSpace(os.Getenv(name)); value {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be true or false, not %q", name, value)
	}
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
	for _, field := range fields(value) {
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
