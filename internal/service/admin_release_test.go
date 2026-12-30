package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/releases"
)

// What an administrator sees of the apps on offer, and why an upload is refused. The checks of the
// installers themselves are tested in internal/releases.
func TestAppReleases(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"setup.exe": "installer",
		releases.FileName: `{"version": "0.3.0", "minimumVersion": "0.2.0", "notes": "Fixes", "pubDate": "2026-12-31T10:00:00Z",
			"platforms": {"windows-x86_64": {"file": "setup.exe", "signature": "x"}}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := releases.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	admin, ctx := NewAdminService(&Deps{Releases: store}), context.WithValue(context.Background(), adminSessionKey{}, AdminSession{})

	platforms := func(want int) []*dentalv1.AppPlatform {
		t.Helper()
		list, err := admin.ListAppPlatforms(ctx, &dentalv1.ListAppPlatformsRequest{})
		if err != nil || len(list.GetPlatforms()) != want {
			t.Fatalf("platforms: %v, %v", list, err)
		}
		return list.GetPlatforms()
	}
	first := platforms(2)
	if p := first[0]; p.GetKey() != releases.WindowsPlatform || p.GetKind() != dentalv1.AppPlatformKind_APP_PLATFORM_KIND_DESKTOP || p.GetFileExtension() != ".exe" {
		t.Errorf("Windows: %v", p)
	}
	if p := first[1]; p.GetKey() != releases.AndroidPlatform || p.GetKind() != dentalv1.AppPlatformKind_APP_PLATFORM_KIND_PHONE_APK || p.GetRelease() != nil {
		t.Errorf("Android: %v", p)
	}
	if r := first[0].GetRelease(); r.GetVersion() != "0.3.0" ||
		r.GetMinimumVersion() != "0.2.0" || r.GetNotes() != "Fixes" || r.GetSize() != 9 || r.GetPublishedAt().AsTime().Year() != 2026 {
		t.Errorf("release: %v", r)
	}

	publish := func(platform, version string) error {
		_, err := admin.PublishAppRelease(ctx, &dentalv1.PublishAppReleaseRequest{PlatformKey: platform, Version: version})
		return err
	}
	upload := func(offset int64) error {
		_, err := admin.UploadAppReleasePart(ctx, &dentalv1.UploadAppReleasePartRequest{Offset: offset, Data: []byte("x")})
		return err
	}
	const windows, android = releases.WindowsPlatform, releases.AndroidPlatform
	wantCode(t, publish(windows, "0.4.0"), connect.CodeAborted, reasonAppReleaseUploadBroken)
	wantCode(t, upload(5), connect.CodeAborted, reasonAppReleaseUploadBroken)
	for _, test := range []struct {
		platform string
		version  string
		code     connect.Code
		reason   string
	}{
		{windows, "0.3.0", connect.CodeFailedPrecondition, reasonAppReleaseNotNewer},
		{windows, "0.4.0", connect.CodeInvalidArgument, reasonAppReleaseInvalid},
		{android, "0.1.0", connect.CodeInvalidArgument, reasonAppReleaseInvalid},
		{"tv", "0.1.0", connect.CodeNotFound, reasonAppPlatformNotFound},
	} {
		if err := upload(0); err != nil {
			t.Fatal(err)
		}
		wantCode(t, publish(test.platform, test.version), test.code, test.reason)
	}

	// The list of the platforms.
	create := func(key, name string, kind dentalv1.AppPlatformKind) (*dentalv1.CreateAppPlatformResponse, error) {
		return admin.CreateAppPlatform(ctx, &dentalv1.CreateAppPlatformRequest{Key: key, Name: name, Kind: kind, FileExtension: ".zip"})
	}
	const other = dentalv1.AppPlatformKind_APP_PLATFORM_KIND_OTHER
	if res, err := create("tv", " TV ", other); err != nil || res.GetPlatform().GetName() != "TV" || res.GetPlatform().GetKind() != other {
		t.Errorf("created: %v, %v", res, err)
	}
	_, err = create("tv", "TV", other)
	wantCode(t, err, connect.CodeAlreadyExists, reasonAppPlatformKeyTaken)
	_, err = create("linux", "Linux", dentalv1.AppPlatformKind_APP_PLATFORM_KIND_DESKTOP)
	wantCode(t, err, connect.CodeInvalidArgument, reasonAppPlatformInvalid)
	if err := upload(0); err != nil {
		t.Fatal(err)
	}
	if err := publish("tv", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if res, err := admin.UpdateAppPlatform(ctx, &dentalv1.UpdateAppPlatformRequest{Key: "tv", Name: "Television", FileExtension: ".exe"}); err != nil ||
		res.GetPlatform().GetName() != "Television" || res.GetPlatform().GetFileExtension() != ".exe" || res.GetPlatform().GetRelease().GetVersion() != "1.0.0" {
		t.Errorf("changed: %v, %v", res, err)
	}
	platforms(3)

	// Its release.
	change := func(key, version, minimum string) error {
		res, err := admin.UpdateAppRelease(ctx, &dentalv1.UpdateAppReleaseRequest{PlatformKey: key, Version: version, Notes: "New", MinimumVersion: minimum})
		if err == nil && (res.GetRelease().GetNotes() != "New" || res.GetRelease().GetMinimumVersion() != minimum || res.GetRelease().GetSize() != 1) {
			t.Errorf("changed release: %v", res)
		}
		return err
	}
	withdraw := func(key, version string) error {
		_, err := admin.DeleteAppRelease(ctx, &dentalv1.DeleteAppReleaseRequest{PlatformKey: key, Version: version})
		return err
	}
	if err := errors.Join(change("tv", "1.0.0", "0.9.0"), change("tv", "1.0.0", "")); err != nil {
		t.Error(err)
	}
	wantCode(t, change("tv", "1.0.0", "1.0.1"), connect.CodeInvalidArgument, reasonAppReleaseMinimumInvalid)
	wantCode(t, change("tv", "0.9.0", ""), connect.CodeFailedPrecondition, reasonAppReleaseChanged)
	wantCode(t, change("radio", "1.0.0", ""), connect.CodeNotFound, reasonAppPlatformNotFound)
	wantCode(t, withdraw("tv", "0.9.0"), connect.CodeFailedPrecondition, reasonAppReleaseChanged)
	if err := withdraw("tv", "1.0.0"); err != nil {
		t.Error(err)
	}
	wantCode(t, withdraw("tv", "1.0.0"), connect.CodeNotFound, reasonAppReleaseNotFound)
	wantCode(t, change("tv", "1.0.0", ""), connect.CodeNotFound, reasonAppReleaseNotFound)
	platforms(3)

	if _, err := admin.DeleteAppPlatform(ctx, &dentalv1.DeleteAppPlatformRequest{Key: "tv"}); err != nil {
		t.Fatal(err)
	}
	platforms(2)
	_, err = admin.DeleteAppPlatform(ctx, &dentalv1.DeleteAppPlatformRequest{Key: "tv"})
	wantCode(t, err, connect.CodeNotFound, reasonAppPlatformNotFound)
	_, err = admin.UpdateAppPlatform(ctx, &dentalv1.UpdateAppPlatformRequest{Key: "tv", Name: "TV", FileExtension: ".zip"})
	wantCode(t, err, connect.CodeNotFound, reasonAppPlatformNotFound)
}
