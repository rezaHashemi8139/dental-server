package releases

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The SHA-256 of "app".
const appHash = "a172cedcae47474b615c54d510a5d84a8dea3032e958587430b413538be3f333"

func writePhone(t *testing.T, dir, version, minimum, hash string) {
	t.Helper()
	content, _ := json.Marshal(map[string]any{
		"version": version, "minimumVersion": minimum, "notes": "Fixes", "pubDate": "2026-12-31T10:00:00Z",
		"platforms": map[string]any{"android": map[string]any{"file": "app.apk", "sha256": hash}},
	})
	if err := os.WriteFile(filepath.Join(dir, "app.apk"), []byte("app"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PhoneFileName), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The phone app and the desktop app are offered side by side, each with its own version.
func TestPhone(t *testing.T) {
	dir := writeRelease(t, release("0.3.0", "0.3.0"))
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	Register(mux, store, fakeSigner{})
	server := httptest.NewServer(mux)
	defer server.Close()
	get := func(path string) (*http.Response, string) {
		t.Helper()
		res, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, string(body)
	}
	status := func(path string, want int) {
		t.Helper()
		if res, _ := get(path); res.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, res.StatusCode, want)
		}
	}

	status("/updates/phone/android/1.0.0", http.StatusNoContent) // no phone.json yet
	status("/updates/files/app.apk", http.StatusNotFound)

	writePhone(t, dir, "1.2.0", "1.1.0", appHash)
	for version, required := range map[string]bool{"1.0.0": true, "1.1.0": false} {
		var got phoneResponse
		res, body := get("/updates/phone/android/" + version)
		if err := json.Unmarshal([]byte(body), &got); err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d, %v", version, res.StatusCode, err)
		}
		want := phoneResponse{Version: "1.2.0", Required: required, Notes: "Fixes", PubDate: "2026-12-31T10:00:00Z",
			URL: server.URL + "/updates/files/app.apk", SHA256: appHash}
		if got != want {
			t.Errorf("%s: %+v, want %+v", version, got, want)
		}
	}
	status("/updates/phone/android/1.2.0", http.StatusNoContent)
	status("/updates/phone/ios/1.0.0", http.StatusNoContent)
	status("/updates/phone/android/1.0.0-debug", http.StatusBadRequest)

	res, body := get("/updates/files/app.apk")
	if res.StatusCode != http.StatusOK || body != "app" || res.Header.Get("Content-Type") != "application/vnd.android.package-archive" {
		t.Errorf("app: status %d, %q, %s", res.StatusCode, body, res.Header.Get("Content-Type"))
	}

	// The desktop's release and its minimum are untouched.
	status("/updates/windows/x86_64/0.2.0", http.StatusOK)
	status("/updates/files/setup.exe", http.StatusOK)
	if got := store.Release(WindowsPlatform); got.Version != (Version{0, 3, 0}) || got.MinimumVersion != (Version{0, 3, 0}) {
		t.Errorf("desktop release = %+v", got)
	}
}

// A file that is not the described one, such as half a copy, is never offered.
func TestPhoneHash(t *testing.T) {
	dir := t.TempDir()
	writePhone(t, dir, "1.2.0", "", "00")
	if _, err := Open(dir); err == nil {
		t.Error("a wrong hash was accepted at the start")
	}

	writePhone(t, dir, "1.2.0", "", appHash)
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	writePhone(t, dir, "1.3.0", "1.3.0", "00")
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(dir, PhoneFileName), future, future)
	if got := store.Release(AndroidPlatform); got == nil || got.Version != (Version{1, 2, 0}) {
		t.Errorf("after a wrong hash: %+v, want the last good release", got)
	}
}
