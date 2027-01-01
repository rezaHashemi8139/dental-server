package config

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func key(b byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

// setBase sets a valid configuration (plain HTTP) and clears everything else Load reads.
func setBase(t *testing.T) {
	for _, name := range []string{"ADDR", "DATABASE_URL", "TLS_CERT_FILE", "TLS_KEY_FILE", "PLAIN_HTTP", "CLIENT_IP_HEADER",
		"KEY_ENCRYPTION_KEY", "PREVIOUS_KEY_ENCRYPTION_KEYS", "SIGNING_KEY", "ADMIN_TOKEN_KEY", "SESSION_TTL", "UPDATES_DIR",
		"MIGRATION_DATABASE_URL", "ALLOW_MIGRATIONS_AT_START", "AVALAI_API_KEY", "AVALAI_BASE_URL",
		"PATIENT_LOGIN_TEST_CODE", "VAPID_PRIVATE_KEY", "VAPID_SUBJECT"} {
		t.Setenv(name, "")
		t.Setenv(name+"_FILE", "")
	}
	t.Setenv("DATABASE_URL", "postgres://localhost/dental")
	t.Setenv("PLAIN_HTTP", "true")
	t.Setenv("KEY_ENCRYPTION_KEY", key(1))
	t.Setenv("SIGNING_KEY", key(2))
	t.Setenv("ADMIN_TOKEN_KEY", key(3))
}

func wantError(t *testing.T, contains string) {
	t.Helper()
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), contains) {
		t.Errorf("error = %v, want one mentioning %q", err, contains)
	}
}

func TestTLSRequired(t *testing.T) {
	setBase(t)
	cfg, err := Load()
	if err != nil || !cfg.PlainHTTP || cfg.TLS() {
		t.Fatalf("plain HTTP allowed: %+v, %v", cfg, err)
	}

	t.Setenv("PLAIN_HTTP", "")
	wantError(t, "TLS_CERT_FILE")

	t.Setenv("TLS_CERT_FILE", "cert.pem")
	t.Setenv("TLS_KEY_FILE", "key.pem")
	if cfg, err := Load(); err != nil || cfg.PlainHTTP || !cfg.TLS() {
		t.Fatalf("TLS: %+v, %v", cfg, err)
	}

	t.Setenv("PLAIN_HTTP", "true")
	wantError(t, "choose one")
	t.Setenv("PLAIN_HTTP", "yes")
	wantError(t, "PLAIN_HTTP")
}

func TestVAPID(t *testing.T) {
	setBase(t)
	if cfg, err := Load(); err != nil || cfg.VAPIDPrivateKey != nil || cfg.VAPIDSubject != "" {
		t.Fatalf("without a key: %v", err)
	}
	t.Setenv("VAPID_PRIVATE_KEY", key(4))
	wantError(t, "VAPID_SUBJECT")
	for _, subject := range []string{"mailto:push@example.com", "https://example.com"} {
		t.Setenv("VAPID_SUBJECT", subject)
		if cfg, err := Load(); err != nil || len(cfg.VAPIDPrivateKey) != 32 || cfg.VAPIDSubject != subject {
			t.Errorf("%s: %v", subject, err)
		}
	}
	for _, subject := range []string{"push@example.com", "mailto:", "mailto:push", "http://example.com", "https://"} {
		t.Setenv("VAPID_SUBJECT", subject)
		wantError(t, "VAPID_SUBJECT")
	}
	t.Setenv("VAPID_SUBJECT", "mailto:push@example.com")
	t.Setenv("VAPID_PRIVATE_KEY", "c2hvcnQ=")
	wantError(t, "VAPID_PRIVATE_KEY")
	t.Setenv("VAPID_PRIVATE_KEY", "")
	wantError(t, "VAPID_PRIVATE_KEY")
}

// The test code must never work on a server that is set up for the internet.
func TestPatientLoginTestCode(t *testing.T) {
	setBase(t)
	if cfg, err := Load(); err != nil || cfg.PatientLoginTestCode != "" {
		t.Fatalf("not set: %q, %v", cfg.PatientLoginTestCode, err)
	}
	t.Setenv("PATIENT_LOGIN_TEST_CODE", "123456")
	if cfg, err := Load(); err != nil || cfg.PatientLoginTestCode != "123456" {
		t.Fatalf("development: %q, %v", cfg.PatientLoginTestCode, err)
	}

	t.Setenv("CLIENT_IP_HEADER", "X-Real-IP")
	wantError(t, "PATIENT_LOGIN_TEST_CODE")
	t.Setenv("CLIENT_IP_HEADER", "")
	t.Setenv("PLAIN_HTTP", "")
	t.Setenv("TLS_CERT_FILE", "cert.pem")
	t.Setenv("TLS_KEY_FILE", "key.pem")
	wantError(t, "PATIENT_LOGIN_TEST_CODE")

	setBase(t)
	for _, code := range []string{"12345", "1234567", "12345a"} {
		t.Setenv("PATIENT_LOGIN_TEST_CODE", code)
		wantError(t, "6 digits")
	}
}

func TestSecretsFromFiles(t *testing.T) {
	setBase(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Setenv("KEY_ENCRYPTION_KEY", "")
	t.Setenv("KEY_ENCRYPTION_KEY_FILE", write("kek", key(7)+"\n"))
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_URL_FILE", write("db", "postgres://secret@localhost/dental\n"))
	t.Setenv("PREVIOUS_KEY_ENCRYPTION_KEYS_FILE", write("previous", key(8)+"\n"+key(9)+"\n"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cfg.KeyEncryptionKey, bytes.Repeat([]byte{7}, 32)) || cfg.DatabaseURL != "postgres://secret@localhost/dental" ||
		len(cfg.PreviousKeyEncryptionKeys) != 2 || !bytes.Equal(cfg.PreviousKeyEncryptionKeys[1], bytes.Repeat([]byte{9}, 32)) {
		t.Errorf("config = %+v", cfg)
	}

	t.Setenv("KEY_ENCRYPTION_KEY", key(7))
	wantError(t, "both set")
	t.Setenv("KEY_ENCRYPTION_KEY", "")
	t.Setenv("KEY_ENCRYPTION_KEY_FILE", filepath.Join(dir, "missing"))
	wantError(t, "KEY_ENCRYPTION_KEY_FILE")
	t.Setenv("KEY_ENCRYPTION_KEY_FILE", write("short", "c2hvcnQ="))
	wantError(t, "32 bytes")
}

func TestPreviousKeysInVariable(t *testing.T) {
	setBase(t)
	t.Setenv("PREVIOUS_KEY_ENCRYPTION_KEYS", key(8)+", "+key(9))
	cfg, err := Load()
	if err != nil || len(cfg.PreviousKeyEncryptionKeys) != 2 {
		t.Fatalf("previous keys = %d, %v", len(cfg.PreviousKeyEncryptionKeys), err)
	}
	t.Setenv("PREVIOUS_KEY_ENCRYPTION_KEYS", key(8)+",nope")
	wantError(t, "PREVIOUS_KEY_ENCRYPTION_KEYS")
}

// The parser's own error quotes the rest of the file.
func TestBrokenEnvFileIsNotQuoted(t *testing.T) {
	setBase(t)
	t.Chdir(t.TempDir())
	const canary = "canary-0123456789"
	if err := os.WriteFile(".env", []byte("GOOD=1\nbroken line\nAVALAI_API_KEY="+canary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, load := range []func() error{
		func() error { _, err := Load(); return err },
		func() error { _, err := LoadMigration(); return err },
	} {
		if err := load(); err == nil || !strings.Contains(err.Error(), ".env") || strings.Contains(err.Error(), canary) {
			t.Errorf("error = %v, want one that names .env and quotes nothing", err)
		}
	}
}

// Without any AI or migration setting the server starts as before, with AI off.
func TestNoAISettings(t *testing.T) {
	setBase(t)
	cfg, err := Load()
	if err != nil || cfg.AvalAIKey.IsSet() || cfg.MigrationDatabaseURL != "" || cfg.AvalAIBaseURL != "https://api.avalai.ir" {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
}

func TestAvalAIKey(t *testing.T) {
	const canary = "aa-canary-0123456789"
	setBase(t)
	t.Setenv("AVALAI_API_KEY", canary+" ")
	cfg, err := Load()
	if err != nil || cfg.AvalAIKey.Reveal() != canary {
		t.Fatalf("key from the variable: %v", err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg), canary) {
		t.Error("printing the configuration shows the key")
	}

	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(canary+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AVALAI_API_KEY_FILE", path)
	wantError(t, "both set")
	t.Setenv("AVALAI_API_KEY", "")
	if cfg, err := Load(); err != nil || cfg.AvalAIKey.Reveal() != canary {
		t.Fatalf("key from the file: %v", err)
	}
	// An empty file is "not configured", as an empty variable is.
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(); err != nil || cfg.AvalAIKey.IsSet() {
		t.Fatalf("empty file: %v", err)
	}
	t.Setenv("AVALAI_API_KEY_FILE", "")

	for _, bad := range []string{"short-key", "aa-canary 0123456789", "aa-canary\n0123456789", "aa-canary-0123456789\u00e9"} {
		t.Setenv("AVALAI_API_KEY", bad)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "AVALAI_API_KEY") || strings.Contains(err.Error(), bad) {
			t.Errorf("%q: error = %v, want one that names the variable and not the value", bad, err)
		}
	}
}

func TestAvalAIBaseURL(t *testing.T) {
	setBase(t)
	for _, ok := range []string{"https://api.avalai.ir", "https://api.avalai.ir/", "HTTPS://API.AVALAI.IR"} {
		t.Setenv("AVALAI_BASE_URL", ok)
		if cfg, err := Load(); err != nil || cfg.AvalAIBaseURL != "https://api.avalai.ir" {
			t.Errorf("%s: %q, %v", ok, cfg.AvalAIBaseURL, err)
		}
	}
	for _, bad := range []string{"http://api.avalai.ir", "https://avalai.ir", "https://api.avalai.ir.example.com", "https://api.avalai.ir:8443",
		"https://user@api.avalai.ir", "https://api.avalai.ir/v1", "https://api.avalai.ir?x=1", "https://api.avalai.ir#x",
		"https://127.0.0.1", "http://127.0.0.1:8080", "api.avalai.ir", "https://api.avalai.ir@example.com", "://"} {
		t.Setenv("AVALAI_BASE_URL", bad)
		wantError(t, "AVALAI_BASE_URL")
	}
}

// The owner's connection stops the start, unless the development setting is on.
func TestMigrationURLNeedsDevelopmentSetting(t *testing.T) {
	setBase(t)
	const owner = "postgres://owner:canary@localhost/dental"
	t.Setenv("MIGRATION_DATABASE_URL", owner)
	wantError(t, "dental-server migrate")
	t.Setenv("ALLOW_MIGRATIONS_AT_START", "false")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "canary") {
		t.Errorf("error = %v, want one without the connection string", err)
	}
	t.Setenv("ALLOW_MIGRATIONS_AT_START", "yes")
	wantError(t, "ALLOW_MIGRATIONS_AT_START")
	t.Setenv("ALLOW_MIGRATIONS_AT_START", "true")
	if cfg, err := Load(); err != nil || cfg.MigrationDatabaseURL != owner {
		t.Errorf("development: %v", err)
	}

	// The same through a file.
	t.Setenv("ALLOW_MIGRATIONS_AT_START", "")
	t.Setenv("MIGRATION_DATABASE_URL", "")
	path := filepath.Join(t.TempDir(), "owner")
	if err := os.WriteFile(path, []byte(owner), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MIGRATION_DATABASE_URL_FILE", path)
	wantError(t, "dental-server migrate")
}

// `dental-server migrate` needs its own connection string and nothing else.
func TestLoadMigration(t *testing.T) {
	setBase(t)
	for _, name := range []string{"PLAIN_HTTP", "KEY_ENCRYPTION_KEY", "SIGNING_KEY", "ADMIN_TOKEN_KEY"} {
		t.Setenv(name, "")
	}
	if got, err := LoadMigration(); err == nil {
		t.Errorf("without MIGRATION_DATABASE_URL: %q, want an error and no fallback to DATABASE_URL", got)
	}
	t.Setenv("DATABASE_URL", "")
	t.Setenv("MIGRATION_DATABASE_URL", "postgres://owner@localhost/dental")
	if got, err := LoadMigration(); err != nil || got != "postgres://owner@localhost/dental" {
		t.Errorf("LoadMigration = %q, %v", got, err)
	}
}
