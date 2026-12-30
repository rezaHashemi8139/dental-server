package service

import (
	"context"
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
	admin, ctx := NewAdminService(&Deps{Releases: store}), context.Background()

	list, err := admin.ListAppReleases(ctx, &dentalv1.ListAppReleasesRequest{})
	if err != nil || len(list.GetReleases()) != 1 {
		t.Fatalf("releases: %v, %v", list, err)
	}
	if r := list.GetReleases()[0]; r.GetPlatform() != dentalv1.AppPlatform_APP_PLATFORM_WINDOWS_X86_64 || r.GetVersion() != "0.3.0" ||
		r.GetMinimumVersion() != "0.2.0" || r.GetNotes() != "Fixes" || r.GetSize() != 9 || r.GetPublishedAt().AsTime().Year() != 2026 {
		t.Errorf("release: %v", r)
	}

	publish := func(platform dentalv1.AppPlatform, version string) error {
		_, err := admin.PublishAppRelease(ctx, &dentalv1.PublishAppReleaseRequest{Platform: platform, Version: version})
		return err
	}
	upload := func(offset int64) error {
		_, err := admin.UploadAppReleasePart(ctx, &dentalv1.UploadAppReleasePartRequest{Offset: offset, Data: []byte("x")})
		return err
	}
	const windows, android = dentalv1.AppPlatform_APP_PLATFORM_WINDOWS_X86_64, dentalv1.AppPlatform_APP_PLATFORM_ANDROID
	wantCode(t, publish(windows, "0.4.0"), connect.CodeAborted, reasonAppReleaseUploadBroken)
	wantCode(t, upload(5), connect.CodeAborted, reasonAppReleaseUploadBroken)
	for _, test := range []struct {
		platform dentalv1.AppPlatform
		version  string
		code     connect.Code
		reason   string
	}{
		{windows, "0.3.0", connect.CodeFailedPrecondition, reasonAppReleaseNotNewer},
		{windows, "0.4.0", connect.CodeInvalidArgument, reasonAppReleaseInvalid},
		{android, "0.1.0", connect.CodeInvalidArgument, reasonAppReleaseInvalid},
	} {
		if err := upload(0); err != nil {
			t.Fatal(err)
		}
		wantCode(t, publish(test.platform, test.version), test.code, test.reason)
	}
}
