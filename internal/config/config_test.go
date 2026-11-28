package config

import (
	"bytes"
	"encoding/base64"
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
		"KEY_ENCRYPTION_KEY", "PREVIOUS_KEY_ENCRYPTION_KEYS", "SIGNING_KEY", "ADMIN_TOKEN_KEY", "SESSION_TTL", "UPDATES_DIR"} {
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
