package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/releases"
)

// The systems there is an app for, and the apps on offer to users (internal/releases).

var appPlatformKinds = map[releases.Kind]dentalv1.AppPlatformKind{
	releases.KindDesktop: dentalv1.AppPlatformKind_APP_PLATFORM_KIND_DESKTOP,
	releases.KindAPK:     dentalv1.AppPlatformKind_APP_PLATFORM_KIND_PHONE_APK,
	releases.KindOther:   dentalv1.AppPlatformKind_APP_PLATFORM_KIND_OTHER,
}

// appRelease is what is on offer for a platform, or nil.
func (s *AdminService) appRelease(key string) *dentalv1.AppRelease {
	release := s.d.Releases.Release(key)
	if release == nil {
		return nil
	}
	installer, ok := release.Platforms[key]
	if !ok {
		return nil
	}
	res := &dentalv1.AppRelease{Version: release.Version.String(), Notes: release.Notes, Size: installer.Size}
	if release.MinimumVersion != (releases.Version{}) {
		res.MinimumVersion = release.MinimumVersion.String()
	}
	if !release.PubDate.IsZero() {
		res.PublishedAt = timestamppb.New(release.PubDate)
	}
	return res
}

func (s *AdminService) appPlatform(p releases.AppPlatform) *dentalv1.AppPlatform {
	return &dentalv1.AppPlatform{Key: p.Key, Name: p.Name, Kind: appPlatformKinds[p.Kind], FileExtension: p.Extension, Release: s.appRelease(p.Key)}
}

func (s *AdminService) ListAppPlatforms(context.Context, *dentalv1.ListAppPlatformsRequest) (*dentalv1.ListAppPlatformsResponse, error) {
	res := &dentalv1.ListAppPlatformsResponse{}
	for _, p := range s.d.Releases.Platforms() {
		res.Platforms = append(res.Platforms, s.appPlatform(p))
	}
	return res, nil
}

func (s *AdminService) CreateAppPlatform(ctx context.Context, req *dentalv1.CreateAppPlatformRequest) (*dentalv1.CreateAppPlatformResponse, error) {
	p := releases.AppPlatform{Key: req.GetKey(), Name: strings.TrimSpace(req.GetName()), Extension: req.GetFileExtension()}
	for kind, value := range appPlatformKinds {
		if value == req.GetKind() {
			p.Kind = kind
		}
	}
	if err := s.d.Releases.AddPlatform(p); err != nil {
		return nil, appReleaseError(err)
	}
	slog.Info("app platform added", "platform", p.Key, "kind", p.Kind, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.CreateAppPlatformResponse{Platform: s.appPlatform(p)}, nil
}

func (s *AdminService) UpdateAppPlatform(ctx context.Context, req *dentalv1.UpdateAppPlatformRequest) (*dentalv1.UpdateAppPlatformResponse, error) {
	p, err := s.d.Releases.ChangePlatform(req.GetKey(), strings.TrimSpace(req.GetName()), req.GetFileExtension())
	if err != nil {
		return nil, appReleaseError(err)
	}
	slog.Info("app platform changed", "platform", p.Key, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.UpdateAppPlatformResponse{Platform: s.appPlatform(p)}, nil
}

func (s *AdminService) DeleteAppPlatform(ctx context.Context, req *dentalv1.DeleteAppPlatformRequest) (*dentalv1.DeleteAppPlatformResponse, error) {
	if err := s.d.Releases.RemovePlatform(req.GetKey()); err != nil {
		return nil, appReleaseError(err)
	}
	slog.Info("app platform removed", "platform", req.GetKey(), "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.DeleteAppPlatformResponse{}, nil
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
	app := releases.App{Platform: req.GetPlatformKey(), Version: version, Forced: req.GetForced(), Notes: req.GetNotes(), Signature: req.GetSignature()}
	if err := s.d.Releases.PublishApp(app); err != nil {
		slog.Warn("app not published", "platform", app.Platform, "version", version, "error", err)
		return nil, appReleaseError(err)
	}
	slog.Info("app published", "platform", app.Platform, "version", version, "forced", app.Forced, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.PublishAppReleaseResponse{Release: s.appRelease(app.Platform)}, nil
}

func (s *AdminService) UpdateAppRelease(ctx context.Context, req *dentalv1.UpdateAppReleaseRequest) (*dentalv1.UpdateAppReleaseResponse, error) {
	version, err := releases.ParseVersion(req.GetVersion())
	if err != nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var minimum releases.Version
	if req.GetMinimumVersion() != "" {
		if minimum, err = releases.ParseVersion(req.GetMinimumVersion()); err != nil {
			return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
		}
	}
	if err := s.d.Releases.ChangeRelease(req.GetPlatformKey(), version, minimum, req.GetNotes()); err != nil {
		return nil, appReleaseError(err)
	}
	slog.Info("app release changed", "platform", req.GetPlatformKey(), "version", version, "minimumVersion", minimum, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.UpdateAppReleaseResponse{Release: s.appRelease(req.GetPlatformKey())}, nil
}

func (s *AdminService) DeleteAppRelease(ctx context.Context, req *dentalv1.DeleteAppReleaseRequest) (*dentalv1.DeleteAppReleaseResponse, error) {
	version, err := releases.ParseVersion(req.GetVersion())
	if err != nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	if err := s.d.Releases.RemoveRelease(req.GetPlatformKey(), version); err != nil {
		return nil, appReleaseError(err)
	}
	slog.Info("app release withdrawn", "platform", req.GetPlatformKey(), "version", version, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.DeleteAppReleaseResponse{}, nil
}

func appReleaseError(err error) error {
	switch {
	case errors.Is(err, releases.ErrPlatformNotFound):
		return fail(connect.CodeNotFound, reasonAppPlatformNotFound)
	case errors.Is(err, releases.ErrPlatformKeyTaken):
		return fail(connect.CodeAlreadyExists, reasonAppPlatformKeyTaken)
	case errors.Is(err, releases.ErrPlatformInvalid):
		return fail(connect.CodeInvalidArgument, reasonAppPlatformInvalid)
	case errors.Is(err, releases.ErrReleaseNotFound):
		return fail(connect.CodeNotFound, reasonAppReleaseNotFound)
	case errors.Is(err, releases.ErrReleaseChanged):
		return fail(connect.CodeFailedPrecondition, reasonAppReleaseChanged)
	case errors.Is(err, releases.ErrMinimumInvalid):
		return fail(connect.CodeInvalidArgument, reasonAppReleaseMinimumInvalid)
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
