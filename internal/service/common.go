package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/disclosure"
	"dental-server/internal/ai/provider"
	"dental-server/internal/releases"
	"dental-server/internal/secure"
)

// Deps is what the services need from the outside world.
type Deps struct {
	DB     *pgxpool.Pool
	Keys   *secure.KeyWrapper
	Signer *secure.Signer
	// Signs and verifies the admin panel's session tokens (JWT).
	AdminTokens *secure.TokenSigner
	// How long an admin panel session lasts. Desktop app sessions last
	// server_settings.session_ttl (see sessionTTL).
	AdminSessionTTL time.Duration
	// The one code that logs in to the patient portal until codes can be sent by SMS. Only
	// for development; empty: nobody can log in there.
	PatientLoginTestCode string
	// Sends push messages to the browsers of patients; nil: the portal offers none.
	PatientPush PushSender
	// Limits password guessing; nil sets no limit.
	Attempts *Attempts
	// The AI companies with an adapter, and the kill switch for all of them (nil: always off).
	AIProviders []provider.Provider
	AIGate      *AIGate
	aiAccount   aiAccount
	// The speech model the desktop apps are offered.
	Releases *releases.Store
	// The text that a clinic's owner must accept before AI runs there. nil: none is approved, and
	// AI is on for nobody.
	AIDisclosure *disclosure.Disclosure
	// Now is the clock; tests replace it.
	Now func() time.Time
	// The computer's own clock, to compare with the database's; nil: time.Now. Not Now, because
	// tests move that one.
	SystemTime func() time.Time
}

// Error reasons. The error message is always one of these stable codes, so the
// desktop app can map it to a translated text.
const (
	reasonInvalidArgument     = "invalid_argument"
	reasonWeakPassword        = "weak_password"
	reasonInvalidInstallation = "invalid_installation"
	reasonInstallationRevoked = "installation_revoked"
	reasonInvalidCredentials  = "invalid_credentials"
	reasonInvalidLoginCode    = "invalid_login_code"
	reasonSMSUnavailable      = "sms_unavailable"
	reasonPushUnavailable     = "push_unavailable"
	reasonUserDisabled        = "user_disabled"
	reasonNotAMember          = "not_a_member"
	reasonUsernameTaken       = "username_taken"
	reasonIdentityTaken       = "identity_taken"
	reasonIdentityMismatch    = "identity_mismatch"
	reasonIdentityRequired    = "identity_required"
	reasonLicenseNumberTaken  = "license_number_taken"
	reasonUnauthenticated     = "unauthenticated"
	reasonNotAdmin            = "not_admin"
	reasonUserNotFound        = "user_not_found"
	reasonAlreadyMember       = "already_member"
	reasonCannotRemoveOwner   = "cannot_remove_owner"
	reasonOwnerAlwaysAdmin    = "owner_always_admin"
	reasonRotationMismatch    = "rotation_mismatch"
	reasonLanguageNotFound    = "language_not_found"
	reasonInternal            = "internal"
	reasonUnavailable         = "unavailable"

	reasonNoClinic               = "no_clinic"
	reasonClinicNotFound         = "clinic_not_found"
	reasonCityNotFound           = "city_not_found"
	reasonNotClinicOwner         = "not_clinic_owner"
	reasonPasswordChangeRequired = "password_change_required"
	reasonPasswordUnchanged      = "password_unchanged"
	reasonSubscriptionInactive   = "subscription_inactive"
	reasonClinicLimitExceeded    = "clinic_limit_exceeded"
	reasonDeviceLimitExceeded    = "device_limit_exceeded"
	reasonPlanNotFound           = "plan_not_found"
	reasonPlanInactive           = "plan_inactive"
	reasonSubscriptionNotFound   = "subscription_not_found"
	reasonPatientNotFound        = "patient_not_found"
	reasonAlertNotFound          = "alert_not_found"
	reasonAlertChanged           = "alert_changed"
	reasonTooManyChanges         = "too_many_changes"
	reasonUpdateRequired         = "update_required"
	reasonSubscriptionRequired   = "subscription_required"
	reasonPaymentPending         = "payment_pending"
	reasonPaymentNotFound        = "payment_not_found"
	reasonPaymentNotPending      = "payment_not_pending"
	reasonPaymentAccountNotFound = "payment_account_not_found"
	reasonInstallationNotFound   = "installation_not_found"
	reasonInstallationLocked     = "installation_locked"
	reasonRenewalQueued          = "renewal_queued"
	reasonPaymentRequired        = "payment_required"
	reasonPaymentNotRequired     = "payment_not_required"
	reasonPurchaseLimitReached   = "purchase_limit_reached"
	reasonTooManyAttempts        = "too_many_attempts"
	reasonUserNotRegistered      = "user_not_registered"
	reasonUserRegistered         = "user_registered"
	reasonMedicalCodeRequired    = "medical_code_required"
	reasonMedicalCodeTaken       = "medical_code_taken"
	reasonMedicalCodeMismatch    = "medical_code_mismatch"
	reasonEmploymentEnded        = "employment_ended"
	reasonEmploymentAlreadyEnded = "employment_already_ended"
	reasonEmploymentActive       = "employment_active"
	reasonRestartRequired        = "employment_restart_required"

	reasonTreatmentTypeNotFound    = "treatment_type_not_found"
	reasonTreatmentTypeNameTaken   = "treatment_type_name_taken"
	reasonInvalidTreatmentTypeName = "invalid_treatment_type_name"

	reasonSpeechModelUploadBroken = "speech_model_upload_broken"
	reasonSpeechModelInvalid      = "speech_model_invalid"
	reasonSpeechModelNotNewer     = "speech_model_not_newer"

	reasonAppPlatformNotFound = "app_platform_not_found"
	reasonAppPlatformKeyTaken = "app_platform_key_taken"
	reasonAppPlatformInvalid  = "app_platform_invalid"

	reasonAppReleaseNotFound       = "app_release_not_found"
	reasonAppReleaseChanged        = "app_release_changed"
	reasonAppReleaseMinimumInvalid = "app_release_minimum_invalid"
	reasonAppReleaseUploadBroken   = "app_release_upload_broken"
	reasonAppReleaseInvalid        = "app_release_invalid"
	reasonAppReleaseOtherVersion   = "app_release_other_version"
	reasonAppReleaseNotNewer       = "app_release_not_newer"

	reasonAiDisabled              = "ai_disabled"
	reasonAiUnavailable           = "ai_unavailable"
	reasonAiProviderNotConfigured = "ai_provider_not_configured"
	reasonAiModelNotFound         = "ai_model_not_found"
	reasonAiModelNotListed        = "ai_model_not_listed"
	reasonAiModelNotEligible      = "ai_model_not_eligible"
	reasonAiValueOutOfRange       = "ai_value_out_of_range"
)

// querier is what both a connection pool and a transaction offer, for helpers
// that work inside or outside a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// noDatabaseProcedures work while the database is down.
var noDatabaseProcedures = map[string]bool{
	dentalv1connect.HealthServiceCheckProcedure:           true,
	dentalv1connect.LanguageServiceListLanguagesProcedure: true,
	dentalv1connect.LanguageServiceGetLanguageProcedure:   true,
}

// ReadyInterceptor rejects calls with Unavailable while the database is not ready
// (notReady returns non-nil). HealthService.Check still answers, reporting database_ok = false,
// and so does LanguageService, which needs no database.
func ReadyInterceptor(notReady func() error) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if !noDatabaseProcedures[req.Spec().Procedure] && notReady() != nil {
				return nil, fail(connect.CodeUnavailable, reasonUnavailable)
			}
			return next(ctx, req)
		}
	}
}

func fail(code connect.Code, reason string) error {
	return connect.NewError(code, errors.New(reason))
}

// isReason reports whether err is an error made by fail with this reason.
func isReason(err error, reason string) bool {
	connectErr, ok := errors.AsType[*connect.Error](err)
	return ok && connectErr.Message() == reason
}

// internal logs the real cause and returns a generic error to the client.
func internal(err error) error {
	slog.Error("internal error", "error", err)
	return fail(connect.CodeInternal, reasonInternal)
}

func toUUID(b []byte) (pgtype.UUID, bool) {
	if len(b) != 16 {
		return pgtype.UUID{}, false
	}
	return pgtype.UUID{Bytes: [16]byte(b), Valid: true}, true
}

func uuidBytes(u pgtype.UUID) []byte {
	return u.Bytes[:]
}
