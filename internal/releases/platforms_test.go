package releases

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func platformKeys(s *Store) (keys []string) {
	for _, p := range s.Platforms() {
		keys = append(keys, p.Key)
	}
	return keys
}

// Two desktop systems, the phone app and a system without checks: each has a release of its own, also after a restart.
func TestPlatforms(t *testing.T) {
	store, publish := uploadStore(t)
	public, sign := updaterTestKey(t)
	store.updaterKey = public
	if got := platformKeys(store); !slices.Equal(got, []string{WindowsPlatform, AndroidPlatform}) {
		t.Fatalf("at first: %v", got)
	}
	linux := AppPlatform{Key: "linux-x86_64", Name: "Linux", Kind: KindDesktop, Extension: ".AppImage"}
	other := AppPlatform{Key: "tv", Name: "TV", Kind: KindOther, Extension: ".tar.gz"}
	for _, p := range []AppPlatform{linux, other} {
		if err := store.AddPlatform(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddPlatform(linux); !errors.Is(err, ErrPlatformKeyTaken) {
		t.Errorf("the same key: %v", err)
	}

	installer := []byte("an installer")
	desktop := func(key string, version Version, forced bool) App {
		return App{Platform: key, Version: version, Forced: forced, Signature: sign(installer, "version:"+version.String())}
	}
	for _, app := range []App{desktop(WindowsPlatform, Version{0, 2, 0}, false), desktop(linux.Key, Version{0, 5, 0}, true), {Platform: other.Key, Version: Version{1, 0, 0}, Forced: true}} {
		if err := publish(installer, app); err != nil {
			t.Fatalf("%s: %v", app.Platform, err)
		}
	}
	if err := publish(installer, App{Platform: linux.Key, Version: Version{0, 6, 0}}); !errors.Is(err, ErrAppInvalid) {
		t.Errorf("no signature: %v", err)
	}
	if err := publish(installer, App{Platform: "darwin-aarch64", Version: Version{0, 6, 0}}); !errors.Is(err, ErrPlatformNotFound) {
		t.Errorf("unknown platform: %v", err)
	}

	store, err := Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if got := platformKeys(store); !slices.Equal(got, []string{WindowsPlatform, AndroidPlatform, linux.Key, other.Key}) {
		t.Errorf("after a restart: %v", got)
	}
	// What is forced on Linux is not forced on Windows.
	if store.Release(WindowsPlatform).Requires(Version{0, 1, 0}) || !store.Release(linux.Key).Requires(Version{0, 4, 0}) {
		t.Error("a minimum version of another platform counts")
	}

	mux := http.NewServeMux()
	Register(mux, store, fakeSigner{})
	server := httptest.NewServer(mux)
	defer server.Close()
	ask := func(path, wantVersion string, wantRequired bool) {
		t.Helper()
		res, err := http.Get(server.URL + "/updates/" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var got phoneResponse
		if res.StatusCode == http.StatusOK {
			err = json.NewDecoder(res.Body).Decode(&got)
		}
		if err != nil || got.Version != wantVersion || got.Required != wantRequired {
			t.Errorf("%s: status %d, %+v, %v", path, res.StatusCode, got, err)
		}
	}
	ask("windows/x86_64/0.1.0", "0.2.0", false)
	ask("linux/x86_64/0.1.0", "0.5.0", false) // the updater is not told; the health check says it
	ask("phone/tv/0.1.0", "1.0.0", true)
	ask("phone/linux-x86_64/0.1.0", "", false) // no hash, so not in this way
	ask("phone/android/0.1.0", "", false)
	ask("darwin/aarch64/0.1.0", "", false)

	// A new extension counts from the next release on.
	if p, err := store.ChangePlatform(other.Key, "Television", ".zip"); err != nil || p.Name != "Television" || p.Kind != KindOther {
		t.Errorf("changed: %+v, %v", p, err)
	}
	ask("phone/tv/0.1.0", "1.0.0", true)
	if err := errors.Join(store.AddAppPart(0, installer), store.PublishApp(App{Platform: other.Key, Version: Version{1, 1, 0}})); err != nil {
		t.Fatal(err)
	}
	ask("phone/tv/0.1.0", "1.1.0", true)
	wantFiles(t, store, "app-linux-x86_64.json", "app-tv.json", "dental-desktop-0.2.0-windows-x86_64.exe", "dental-desktop-0.5.0-linux-x86_64.AppImage",
		"dental-tv-1.1.0.zip", PlatformsFileName, FileName)

	// Removed: withdrawn with its installer, and it comes back without a release.
	for _, key := range []string{linux.Key, WindowsPlatform, other.Key} {
		if err := store.RemovePlatform(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RemovePlatform(linux.Key); !errors.Is(err, ErrPlatformNotFound) {
		t.Errorf("removed twice: %v", err)
	}
	wantFiles(t, store, PlatformsFileName)
	ask("windows/x86_64/0.1.0", "", false)
	if err := store.AddPlatform(defaultPlatforms()[0]); err != nil || store.Release(WindowsPlatform) != nil || store.Release(WindowsPlatform).Requires(Version{}) {
		t.Errorf("added again: %v, %+v", err, store.Release(WindowsPlatform))
	}
	if err := store.RemovePlatform(WindowsPlatform); err != nil {
		t.Fatal(err)
	}
	if err := store.RemovePlatform(AndroidPlatform); err != nil {
		t.Fatal(err)
	}
	if store, err = Open(store.Dir()); err != nil || len(store.Platforms()) != 0 {
		t.Errorf("an empty list after a restart: %v, %v", platformKeys(store), err)
	}
}

func TestInvalidPlatforms(t *testing.T) {
	store, _ := uploadStore(t)
	for name, p := range map[string]AppPlatform{
		"no key":                    {"", "x", KindOther, ".zip"},
		"capital letter":            {"TV", "x", KindOther, ".zip"},
		"path in the key":           {"../tv", "x", KindOther, ".zip"},
		"no name":                   {"tv", "", KindOther, ".zip"},
		"space at the end":          {"tv", "x ", KindOther, ".zip"},
		"no kind":                   {"tv", "x", "", ".zip"},
		"path in the extension":     {"tv", "x", KindOther, "./zip"},
		"no dot":                    {"tv", "x", KindOther, "zip"},
		"desktop, no processor":     {"linux", "x", KindDesktop, ".AppImage"},
		"desktop, too many":         {"linux-x86-64", "x", KindDesktop, ".AppImage"},
		"desktop, the others' path": {"phone-tv", "x", KindDesktop, ".zip"},
		"APK, other extension":      {"tv", "x", KindAPK, ".exe"},
		"Android, other kind":       {AndroidPlatform, "x", KindOther, ".apk"},
	} {
		if err := store.AddPlatform(p); !errors.Is(err, ErrPlatformInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := store.ChangePlatform(AndroidPlatform, "Android", ".exe"); !errors.Is(err, ErrPlatformInvalid) {
		t.Errorf("changed extension of an APK: %v", err)
	}
	if _, err := store.ChangePlatform("tv", "TV", ".zip"); !errors.Is(err, ErrPlatformNotFound) {
		t.Errorf("change of an unknown platform: %v", err)
	}
	if got := store.Platforms(); !slices.Equal(got, defaultPlatforms()) {
		t.Errorf("after refused changes: %v", got)
	}

	for name, content := range map[string]string{
		"not JSON":  `{`,
		"key twice": `{"platforms": [{"key": "tv", "name": "a", "kind": "other", "extension": ".zip"}, {"key": "tv", "name": "b", "kind": "other", "extension": ".zip"}]}`,
		"bad key":   `{"platforms": [{"key": "../tv", "name": "a", "kind": "other", "extension": ".zip"}]}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, PlatformsFileName), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The first APK of another platform decides which app it is for.
func TestOtherAndroidApp(t *testing.T) {
	store, publish := uploadStore(t)
	if err := store.AddPlatform(AppPlatform{Key: "android-tablet", Name: "Tablet", Kind: KindAPK, Extension: ".apk"}); err != nil {
		t.Fatal(err)
	}
	app := func(id, version string, code uint32) error {
		v, err := ParseVersion(version)
		if err != nil {
			t.Fatal(err)
		}
		return publish(testAPK(t, testManifest(id, version, code, true), string(signingBlock)), App{Platform: "android-tablet", Version: v})
	}
	if err := app("ir.dental.tablet", "1.0.0", 1); err != nil {
		t.Fatal(err)
	}
	if err := app(phoneAppID, "1.1.0", 2); !errors.Is(err, ErrAppInvalid) {
		t.Errorf("another app: %v", err)
	}
	if err := app("ir.dental.tablet", "1.1.0", 1); !errors.Is(err, ErrAppNotNewer) {
		t.Errorf("the same versionCode: %v", err)
	}
	if err := app("ir.dental.tablet", "1.1.0", 2); err != nil {
		t.Error(err)
	}
	wantFiles(t, store, "app-android-tablet.json", "dental-android-tablet-1.1.0.apk", PlatformsFileName)
}

// The notes and the minimum version of a release can change, and it can be withdrawn; the platform stays.
func TestChangeAndRemoveRelease(t *testing.T) {
	store, publish := uploadStore(t)
	public, sign := updaterTestKey(t)
	store.updaterKey = public
	installer := []byte("an installer")
	version := Version{0, 3, 0}
	app := App{Platform: WindowsPlatform, Version: version, Forced: true, Notes: "Fixes", Signature: sign(installer, "version:0.3.0")}
	if err := store.ChangeRelease(WindowsPlatform, version, Version{}, ""); !errors.Is(err, ErrReleaseNotFound) {
		t.Errorf("change without a release: %v", err)
	}
	if err := publish(installer, app); err != nil {
		t.Fatal(err)
	}
	before := store.Release(WindowsPlatform)
	for _, minimum := range []Version{{0, 2, 0}, {}, version} {
		if err := store.ChangeRelease(WindowsPlatform, version, minimum, "Better"); err != nil {
			t.Fatal(err)
		}
		got := store.Release(WindowsPlatform)
		if got.MinimumVersion != minimum || got.Notes != "Better" || got.Version != version || !got.PubDate.Equal(before.PubDate) || got.Platforms[WindowsPlatform] != before.Platforms[WindowsPlatform] {
			t.Errorf("minimum %v: %+v", minimum, got)
		}
	}
	if err := store.ChangeRelease(WindowsPlatform, version, Version{0, 3, 1}, ""); !errors.Is(err, ErrMinimumInvalid) {
		t.Errorf("minimum above the version: %v", err)
	}
	if err := store.ChangeRelease(WindowsPlatform, Version{0, 2, 0}, Version{}, ""); !errors.Is(err, ErrReleaseChanged) {
		t.Errorf("change of another version: %v", err)
	}
	if err := store.RemoveRelease(WindowsPlatform, Version{0, 2, 0}); !errors.Is(err, ErrReleaseChanged) {
		t.Errorf("removal of another version: %v", err)
	}
	if err := store.RemoveRelease("tv", version); !errors.Is(err, ErrPlatformNotFound) {
		t.Errorf("removal for an unknown platform: %v", err)
	}
	if got := store.Release(WindowsPlatform); got == nil || got.Notes != "Better" || got.MinimumVersion != version {
		t.Errorf("after refused changes: %+v", got)
	}

	if err := store.RemoveRelease(WindowsPlatform, version); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, store)
	if store.Release(WindowsPlatform).Requires(Version{}) || len(store.Platforms()) != 2 {
		t.Error("still forced, or the platform is gone")
	}
	if err := store.RemoveRelease(WindowsPlatform, version); !errors.Is(err, ErrReleaseNotFound) {
		t.Errorf("removed twice: %v", err)
	}
	// An older version than the one that was withdrawn; the earlier minimum does not come back.
	if err := publish(installer, App{Platform: WindowsPlatform, Version: Version{0, 2, 0}, Signature: sign(installer, "version:0.2.0")}); err != nil {
		t.Fatal(err)
	}
	if got := store.Release(WindowsPlatform); got.Version != (Version{0, 2, 0}) || got.MinimumVersion != (Version{}) {
		t.Errorf("published again: %+v", got)
	}
}
