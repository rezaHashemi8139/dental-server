package service

import (
	"context"
	"net/http"

	"connectrpc.com/connect"

	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/releases"
)

// AppVersionHeader carries the desktop app's version ("major.minor.patch") on every call.
const AppVersionHeader = "Dental-App-Version"

// AppPlatformHeader carries the key of the app's platform (internal/releases). Without it the
// app is the desktop app for Windows: that one was there before the header.
const AppPlatformHeader = "Dental-App-Platform"

// anyVersionProcedures answer every app version: the health check tells an outdated
// app that it must update, and the login screen still offers languages.
var anyVersionProcedures = map[string]bool{
	dentalv1connect.HealthServiceCheckProcedure:           true,
	dentalv1connect.LanguageServiceListLanguagesProcedure: true,
	dentalv1connect.LanguageServiceGetLanguageProcedure:   true,
}

// AppVersionInterceptor refuses calls from apps older than the minimum version of their
// platform's current release (a forced update, see internal/releases) with
// FAILED_PRECONDITION "update_required": an outdated app cannot log in or sync
// until it is updated. An app that does not say its version counts as the oldest.
// A nil store forces nothing.
func AppVersionInterceptor(store *releases.Store) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if anyVersionProcedures[req.Spec().Procedure] {
				return next(ctx, req)
			}
			if err := checkAppVersion(store, req.Header()); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

// appRelease is the release on offer for the app that sent header, or nil.
func appRelease(store *releases.Store, header http.Header) *releases.Release {
	platform := header.Get(AppPlatformHeader)
	if platform == "" {
		platform = releases.WindowsPlatform
	}
	return store.Release(platform)
}

func checkAppVersion(store *releases.Store, header http.Header) error {
	version, _ := releases.ParseVersion(header.Get(AppVersionHeader))
	if appRelease(store, header).Requires(version) {
		return fail(connect.CodeFailedPrecondition, reasonUpdateRequired)
	}
	return nil
}
