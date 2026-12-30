package service

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/releases"
)

// The apps on offer to users (internal/releases).

// appRelease is what is on offer for a platform, or nil.
func (s *AdminService) appRelease(platform dentalv1.AppPlatform) *dentalv1.AppRelease {
	release, name := s.d.Releases.Current(), releases.WindowsPlatform
	if platform == dentalv1.AppPlatform_APP_PLATFORM_ANDROID {
		release, name = s.d.Releases.Phone(), releases.AndroidPlatform
	}
	if release == nil {
		return nil
	}
	installer, ok := release.Platforms[name]
	if !ok {
		return nil
	}
	res := &dentalv1.AppRelease{Platform: platform, Version: release.Version.String(), Notes: release.Notes, Size: installer.Size}
	if release.MinimumVersion != (releases.Version{}) {
		res.MinimumVersion = release.MinimumVersion.String()
	}
	if !release.PubDate.IsZero() {
		res.PublishedAt = timestamppb.New(release.PubDate)
	}
	return res
}

func (s *AdminService) ListAppReleases(context.Context, *dentalv1.ListAppReleasesRequest) (*dentalv1.ListAppReleasesResponse, error) {
	res := &dentalv1.ListAppReleasesResponse{}
	for _, platform := range []dentalv1.AppPlatform{dentalv1.AppPlatform_APP_PLATFORM_WINDOWS_X86_64, dentalv1.AppPlatform_APP_PLATFORM_ANDROID} {
		if release := s.appRelease(platform); release != nil {
			res.Releases = append(res.Releases, release)
		}
	}
	return res, nil
}

func (s *AdminService) UploadAppReleasePart(_ context.Context, req *dentalv1.UploadAppReleasePartRequest) (*dentalv1.UploadAppReleasePartResponse, error) {
	if err := s.d.Releases.AddAppPart(req.GetOffset(), req.GetData()); err != nil {
		return nil, appReleaseError(err)
	}
	return &dentalv1.UploadAppReleasePartResponse{}, nil
}

func (s *AdminService) PublishAppRelease(ctx context.Context, req *dentalv1.PublishAppReleaseRequest) (*dentalv1.PublishAppReleaseResponse, error) {
	version, err := releases.ParseVersion(req.GetVersion())
	if err != nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	app := releases.App{Platform: releases.WindowsPlatform, Version: version, Forced: req.GetForced(), Notes: req.GetNotes(), Signature: req.GetSignature()}
	if req.GetPlatform() == dentalv1.AppPlatform_APP_PLATFORM_ANDROID {
		app.Platform = releases.AndroidPlatform
	}
	if err := s.d.Releases.PublishApp(app); err != nil {
		slog.Warn("app not published", "platform", app.Platform, "version", version, "error", err)
		return nil, appReleaseError(err)
	}
	slog.Info("app published", "platform", app.Platform, "version", version, "forced", app.Forced, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.PublishAppReleaseResponse{Release: s.appRelease(req.GetPlatform())}, nil
}

func appReleaseError(err error) error {
	switch {
	case errors.Is(err, releases.ErrUploadPart):
		return fail(connect.CodeAborted, reasonAppReleaseUploadBroken)
	case errors.Is(err, releases.ErrAppInvalid):
		return fail(connect.CodeInvalidArgument, reasonAppReleaseInvalid)
	case errors.Is(err, releases.ErrAppOtherVersion):
		return fail(connect.CodeInvalidArgument, reasonAppReleaseOtherVersion)
	case errors.Is(err, releases.ErrAppNotNewer):
		return fail(connect.CodeFailedPrecondition, reasonAppReleaseNotNewer)
	}
	return internal(err)
}
