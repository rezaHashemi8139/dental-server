package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/secure"
)

type AuthService struct {
	d *Deps
}

var _ dentalv1connect.AuthServiceHandler = (*AuthService)(nil)

func NewAuthService(d *Deps) *AuthService {
	return &AuthService{d: d}
}

const databaseKeyLength = 32

// Request fields (username format, password policy, lengths) are checked by
// ValidateInterceptor against the rules in proto/dental/v1/auth.proto.

// SignUp creates an account, or registers the one a clinic created for this
// identification code (see MemberService.CreateUser).
func (s *AuthService) SignUp(ctx context.Context, req *dentalv1.SignUpRequest) (*dentalv1.SignUpResponse, error) {
	a := account{
		Username: req.GetUsername(),
		Password: req.GetPassword(),
		FullName: req.GetFullName(),
		Identity: req.GetIdentity(),
		Phone:    req.GetPhone(),
		Email:    req.GetEmail(),
	}
	// Hashed before the transaction: it is slow on purpose.
	a.PasswordHash = secure.HashPassword(a.Password)

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// The row is locked, so two sign-ups cannot register the same account.
	var id pgtype.UUID
	var signedUp bool
	err = tx.QueryRow(ctx, `
		SELECT id, username IS NOT NULL FROM users WHERE identity = $1 FOR UPDATE`,
		a.Identity.GetNumber(),
	).Scan(&id, &signedUp)
	var user *dentalv1.User
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		user, _, err = insertUser(ctx, tx, a)
	case err != nil:
		return nil, internal(err)
	case signedUp:
		return nil, fail(connect.CodeAlreadyExists, reasonIdentityTaken)
	default:
		user, err = registerUser(ctx, tx, id, a)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SignUpResponse{User: user}, nil
}

// registerUser gives an account a clinic created, which nobody has signed up for
// yet, its username and password, and replaces its details with the ones the
// person typed.
func registerUser(ctx context.Context, tx pgx.Tx, id pgtype.UUID, a account) (*dentalv1.User, error) {
	_, err := tx.Exec(ctx, `
		UPDATE users SET username = $2, password_hash = $3, full_name = $4, phone = $5, email = $6,
		                 must_change_password = false, updated_at = now()
		WHERE id = $1`,
		id, a.Username, a.PasswordHash, a.FullName, a.Phone, a.Email)
	switch {
	case uniqueViolation(err, "users_username_key"):
		return nil, fail(connect.CodeAlreadyExists, reasonUsernameTaken)
	case err != nil:
		return nil, internal(err)
	}
	return &dentalv1.User{Id: uuidBytes(id), Username: a.Username, FullName: a.FullName}, nil
}

// account is a new user account. Its fields are already checked.
type account struct {
	// Both empty for an account a clinic creates for someone (MemberService.CreateUser):
	// it has no credentials until its person signs up (AuthService.SignUp).
	Username string
	Password string
	// The hash of Password, if the caller made it already (it is slow).
	PasswordHash string
	FullName     string
	Identity     *dentalv1.PersonIdentity
	Phone        string
	Email        string
	// Who created the account for someone else, if anyone.
	CreatedBy pgtype.UUID
	// The person is a doctor (users.is_doctor).
	IsDoctor bool
	// Gregorian "YYYY-MM-DD", or empty for none (users.birth_date).
	BirthDate string
	// Medical council code, or empty for none (users.medical_code). A doctor needs one:
	// callers check it (requireMedicalCode).
	MedicalCode string
}

// insertUser creates an account. Fails with username_taken, identity_taken or
// medical_code_taken.
func insertUser(ctx context.Context, q querier, a account) (*dentalv1.User, pgtype.UUID, error) {
	var passwordHash pgtype.Text
	if a.Password != "" {
		if a.PasswordHash == "" {
			a.PasswordHash = secure.HashPassword(a.Password)
		}
		passwordHash = pgtype.Text{String: a.PasswordHash, Valid: true}
	}
	var id pgtype.UUID
	err := q.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, full_name, identity, phone, email, created_by, is_doctor, birth_date,
		                   medical_code)
		VALUES (nullif($1, ''), $2, $3, $4, $5, $6, $7, $8, $9, nullif($10, '')) RETURNING id`,
		a.Username, passwordHash, a.FullName, a.Identity.GetNumber(), a.Phone, a.Email,
		a.CreatedBy, a.IsDoctor, a.BirthDate, a.MedicalCode,
	).Scan(&id)
	switch {
	case uniqueViolation(err, "users_username_key"):
		return nil, id, fail(connect.CodeAlreadyExists, reasonUsernameTaken)
	case uniqueViolation(err, "users_identity_key"):
		return nil, id, fail(connect.CodeAlreadyExists, reasonIdentityTaken)
	case uniqueViolation(err, "users_medical_code_key"):
		return nil, id, fail(connect.CodeAlreadyExists, reasonMedicalCodeTaken)
	case err != nil:
		return nil, id, internal(err)
	}
	return &dentalv1.User{Id: uuidBytes(id), Username: a.Username, FullName: a.FullName}, id, nil
}

func (s *AuthService) Login(ctx context.Context, req *dentalv1.LoginRequest) (*dentalv1.LoginResponse, error) {
	installationID, ok := toUUID(req.GetInstallationId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	now := s.d.Now()
	account := userAccount(req.GetUsername())
	if err := s.d.Attempts.check(ctx, account, now); err != nil {
		return nil, err
	}

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// The installation and its clinic, locked so two first logins cannot both create the keys.
	var secretHash []byte
	var clinicID, ownerID pgtype.UUID
	var offlineSeconds, sessionSeconds int64
	var revokedAt, deactivatedAt, lockedUntil pgtype.Timestamptz
	var failedLogins, loginLocks int32
	err = tx.QueryRow(ctx, `
		SELECT i.secret_hash, i.clinic_id, c.owner_id, extract(epoch FROM `+offlineAccess+`)::bigint, i.revoked_at,
		       i.deactivated_at, extract(epoch FROM `+sessionTTL+`)::bigint,
		       i.failed_logins, i.login_locks, i.login_locked_until
		FROM installations i LEFT JOIN clinics c ON c.id = i.clinic_id
		WHERE i.id = $1 FOR UPDATE OF i`, installationID,
	).Scan(&secretHash, &clinicID, &ownerID, &offlineSeconds, &revokedAt, &deactivatedAt, &sessionSeconds,
		&failedLogins, &loginLocks, &lockedUntil)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !secure.SecretMatches(req.GetInstallationSecret(), secretHash)) {
		// Counted for the address only: the password was not checked.
		s.d.Attempts.failed(ctx, "", now)
		return nil, fail(connect.CodeUnauthenticated, reasonInvalidInstallation)
	}
	if err != nil {
		return nil, internal(err)
	}
	// Deactivated by the owner (InstallationService.Deactivate) fails like revoked.
	if revokedAt.Valid || deactivatedAt.Valid {
		return nil, fail(connect.CodePermissionDenied, reasonInstallationRevoked)
	}
	if !clinicID.Valid {
		return nil, fail(connect.CodeFailedPrecondition, reasonNoClinic)
	}
	// Locked after too many wrong passwords here: not checked, not counted.
	if lockedUntil.Valid && now.Before(lockedUntil.Time) {
		return nil, fail(connect.CodeResourceExhausted, reasonInstallationLocked)
	}

	// The user. Unknown users are checked against a dummy hash so timing does not reveal them.
	var user dentalv1.User
	var userID pgtype.UUID
	var passwordHash string
	var disabledAt pgtype.Timestamptz
	var mustChangePassword bool
	err = tx.QueryRow(ctx, `
		SELECT id, username, full_name, password_hash, disabled_at, must_change_password
		FROM users WHERE lower(username) = lower($1)`, req.GetUsername(),
	).Scan(&userID, &user.Username, &user.FullName, &passwordHash, &disabledAt, &mustChangePassword)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal(err)
	}
	if !secure.VerifyPassword(req.GetPassword(), passwordHash) {
		s.d.Attempts.failed(ctx, account, now)
		return nil, wrongLoginPassword(ctx, tx, installationID, failedLogins, loginLocks, now)
	}
	s.d.Attempts.succeeded(account)
	if disabledAt.Valid {
		return nil, fail(connect.CodePermissionDenied, reasonUserDisabled)
	}
	if mustChangePassword {
		return nil, fail(connect.CodeFailedPrecondition, reasonPasswordChangeRequired)
	}
	user.Id = uuidBytes(userID)

	// Membership of the clinic (Register makes the owner a member), then the owner's subscription.
	var isAdmin, ended bool
	err = tx.QueryRow(ctx, `
		SELECT is_admin, ended_at IS NOT NULL FROM clinic_members WHERE clinic_id = $1 AND user_id = $2`, clinicID, userID,
	).Scan(&isAdmin, &ended)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodePermissionDenied, reasonNotAMember)
	}
	if err != nil {
		return nil, internal(err)
	}
	if ended {
		return nil, fail(connect.CodePermissionDenied, reasonEmploymentEnded)
	}
	sessionLength := time.Duration(sessionSeconds) * time.Second
	paid, err := checkClinicAccess(ctx, tx, ownerID, clinicID, installationID, now)
	if err != nil {
		// The owner can fix this by buying: they get a billing-only session instead.
		reason, ok := subscriptionProblem(err)
		if !ok || ownerID != userID {
			return nil, err
		}
		return s.billingOnlyLogin(ctx, tx, &user, userID, installationID, isAdmin, reason, now, sessionLength)
	}

	// Offline access never outlasts the paid time.
	grantExpires := grantExpiry(now, offlineSeconds, paid.EndsAt)

	keys, err := s.prepareKeys(ctx, tx, installationID)
	if err != nil {
		return nil, err
	}
	defer secure.Wipe(keys.CurrentKey)
	defer secure.Wipe(keys.NextKey)

	// The session never outlasts the database keys it came with: the app logs out
	// when the grant ends, so the server does too.
	token, tokenHash := secure.NewToken()
	sessionExpires := now.Add(sessionLength)
	if grantExpires.Before(sessionExpires) {
		sessionExpires = grantExpires
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, installation_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)`, tokenHash, userID, installationID, now, sessionExpires); err != nil {
		return nil, internal(err)
	}
	// The installation holds its device slot until its newest grant ends, so it is
	// never given away while this computer can still open its database offline.
	// A successful login clears the login lockout.
	if _, err := tx.Exec(ctx, `
		UPDATE installations SET last_seen_at = $2, access_expires_at = GREATEST(access_expires_at, $3), `+clearLoginLockout+`
		WHERE id = $1`, installationID, now, grantExpires); err != nil {
		return nil, internal(err)
	}

	sealedKeys, grant, err := s.sealAndSign(installationID, &user, isAdmin, keys, now, grantExpires, req.GetClientPublicKey())
	if err != nil {
		return nil, err
	}
	peerCertificate, err := s.signPeerCertificate(clinicID, installationID, &user, req.GetPeerPublicKey(), now, grantExpires)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}

	return &dentalv1.LoginResponse{
		SessionToken:       token,
		SessionExpiresAt:   timestamppb.New(sessionExpires),
		User:               &user,
		IsOwner:            ownerID == userID,
		IsAdmin:            isAdmin,
		DatabaseKeys:       sealedKeys,
		OfflineGrant:       grant,
		ServerTime:         timestamppb.New(now),
		SubscriptionEndsAt: timestamppb.New(paid.EndsAt),
		PeerCertificate:    peerCertificate,
	}, nil
}

// The login lockout of an installation (see AuthService in proto/dental/v1/auth.proto):
// on the loginLockAfter-th wrong password in a row, Login is locked for
// firstLoginLock, doubled for each earlier lock since the last successful login, up
// to maxLoginLock.
const (
	loginLockAfter = 10
	firstLoginLock = 5 * time.Minute
	maxLoginLock   = 24 * time.Hour
)

// clearLoginLockout is the SET clause that clears an installation's lockout, after a
// successful login.
const clearLoginLockout = `failed_logins = 0, login_locks = 0, login_locked_until = NULL`

// loginLockLength is how long a lock lasts after `earlier` locks since the last successful login.
func loginLockLength(earlier int32) time.Duration {
	length := firstLoginLock
	for i := int32(0); i < earlier && length < maxLoginLock; i++ {
		length *= 2
	}
	return min(length, maxLoginLock)
}

// wrongLoginPassword counts a wrong password on the installation (failedLogins and
// loginLocks as read, locked, in tx) and locks Login there on the loginLockAfter-th.
// It commits tx, so the count stays although the login fails, and returns the error
// for the caller: "installation_locked" if this one started a lock, otherwise
// "invalid_credentials".
func wrongLoginPassword(ctx context.Context, tx pgx.Tx, installationID pgtype.UUID, failedLogins, loginLocks int32,
	now time.Time) error {
	reason, code := reasonInvalidCredentials, connect.CodeUnauthenticated
	var err error
	if failedLogins+1 >= loginLockAfter {
		_, err = tx.Exec(ctx, `
			UPDATE installations SET failed_logins = 0, login_locks = login_locks + 1, login_locked_until = $2
			WHERE id = $1`, installationID, now.Add(loginLockLength(loginLocks)))
		reason, code = reasonInstallationLocked, connect.CodeResourceExhausted
	} else {
		_, err = tx.Exec(ctx, `UPDATE installations SET failed_logins = failed_logins + 1 WHERE id = $1`, installationID)
	}
	if err != nil {
		return internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return internal(err)
	}
	return fail(code, reason)
}

// subscriptionProblem reports whether err is a checkClinicAccess failure that a
// purchase fixes, and its reason.
func subscriptionProblem(err error) (string, bool) {
	connectErr, ok := errors.AsType[*connect.Error](err)
	if !ok || connectErr.Code() != connect.CodePermissionDenied {
		return "", false
	}
	switch reason := connectErr.Message(); reason {
	case reasonSubscriptionInactive, reasonClinicLimitExceeded, reasonDeviceLimitExceeded:
		return reason, true
	default:
		return "", false
	}
}

// billingOnlyLogin ends a login whose owner's subscription does not cover the clinic
// and installation: a session for BillingService only, without the database keys
// or an offline grant, so the clinic's data stays closed until they buy.
func (s *AuthService) billingOnlyLogin(ctx context.Context, tx pgx.Tx, user *dentalv1.User, userID, installationID pgtype.UUID,
	isAdmin bool, reason string, now time.Time, sessionLength time.Duration) (*dentalv1.LoginResponse, error) {
	token, tokenHash := secure.NewToken()
	sessionExpires := now.Add(sessionLength)
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, installation_id, created_at, expires_at, billing_only)
		VALUES ($1, $2, $3, $4, $5, true)`, tokenHash, userID, installationID, now, sessionExpires); err != nil {
		return nil, internal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE installations SET last_seen_at = $2, `+clearLoginLockout+` WHERE id = $1`,
		installationID, now); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.LoginResponse{
		SessionToken:     token,
		SessionExpiresAt: timestamppb.New(sessionExpires),
		User:             user,
		IsOwner:          true,
		IsAdmin:          isAdmin,
		ServerTime:       timestamppb.New(now),
		BillingOnly:      true,
		BillingReason:    reason,
	}, nil
}

func (s *AuthService) ChangePassword(ctx context.Context, req *dentalv1.ChangePasswordRequest) (*dentalv1.ChangePasswordResponse, error) {
	now := s.d.Now()
	account := userAccount(req.GetUsername())
	if err := s.d.Attempts.check(ctx, account, now); err != nil {
		return nil, err
	}
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// Unknown users are checked against a dummy hash so timing does not reveal them (as in Login).
	var userID pgtype.UUID
	var passwordHash string
	var disabledAt pgtype.Timestamptz
	err = tx.QueryRow(ctx, `
		SELECT id, password_hash, disabled_at FROM users WHERE lower(username) = lower($1) FOR UPDATE`,
		req.GetUsername(),
	).Scan(&userID, &passwordHash, &disabledAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal(err)
	}
	if !secure.VerifyPassword(req.GetCurrentPassword(), passwordHash) {
		s.d.Attempts.failed(ctx, account, now)
		return nil, fail(connect.CodeUnauthenticated, reasonInvalidCredentials)
	}
	s.d.Attempts.succeeded(account)
	if disabledAt.Valid {
		return nil, fail(connect.CodePermissionDenied, reasonUserDisabled)
	}
	if req.GetNewPassword() == req.GetCurrentPassword() {
		return nil, fail(connect.CodeInvalidArgument, reasonPasswordUnchanged)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE users SET password_hash = $2, must_change_password = false, updated_at = now() WHERE id = $1`,
		userID, secure.HashPassword(req.GetNewPassword())); err != nil {
		return nil, internal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, userID, now); err != nil {
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ChangePasswordResponse{}, nil
}

// prepareKeys returns the installation's current key and a pending next key,
// creating them on first use. A pending next key is reused until confirmed, so a
// retried login after a lost confirmation gets the same pair.
func (s *AuthService) prepareKeys(ctx context.Context, tx pgx.Tx, installationID pgtype.UUID) (*dentalv1.DatabaseKeys, error) {
	aad := uuidBytes(installationID)

	var version int32
	var current, next []byte
	err := tx.QueryRow(ctx, `
		SELECT key_version, current_key, next_key FROM installation_keys
		WHERE installation_id = $1 FOR UPDATE`, installationID,
	).Scan(&version, &current, &next)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		version = 0
		if _, err := tx.Exec(ctx, `INSERT INTO installation_keys (installation_id) VALUES ($1)`, installationID); err != nil {
			return nil, internal(err)
		}
	case err != nil:
		return nil, internal(err)
	}

	if next == nil {
		nextPlain := secure.RandomBytes(databaseKeyLength)
		next = s.d.Keys.Wrap(nextPlain, aad)
		secure.Wipe(nextPlain)
		if _, err := tx.Exec(ctx, `
			UPDATE installation_keys SET next_key = $2, updated_at = now() WHERE installation_id = $1`,
			installationID, next); err != nil {
			return nil, internal(err)
		}
	}

	keys := &dentalv1.DatabaseKeys{CurrentVersion: uint32(version)}
	if current != nil {
		if keys.CurrentKey, err = s.d.Keys.Unwrap(current, aad); err != nil {
			return nil, internal(err)
		}
	}
	if keys.NextKey, err = s.d.Keys.Unwrap(next, aad); err != nil {
		return nil, internal(err)
	}
	return keys, nil
}

func (s *AuthService) sealAndSign(
	installationID pgtype.UUID, user *dentalv1.User, isAdmin bool, keys *dentalv1.DatabaseKeys,
	now, grantExpires time.Time, clientPublicKey []byte,
) (*dentalv1.SealedBox, *dentalv1.SignedOfflineGrant, error) {
	plainKeys, err := proto.Marshal(keys)
	if err != nil {
		return nil, nil, internal(err)
	}
	defer secure.Wipe(plainKeys)

	sealed, err := secure.Seal(clientPublicKey, plainKeys, uuidBytes(installationID))
	if err != nil {
		return nil, nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	// Signed, so nobody in the middle can swap the client's key for their own (see crypto.proto).
	s.d.Signer.SignSealedBox(sealed, clientPublicKey, uuidBytes(installationID))

	grant, err := s.signGrant(installationID, user, isAdmin, now, grantExpires)
	if err != nil {
		return nil, nil, err
	}
	return sealed, grant, nil
}

// grantExpiry is when an offline grant given at now ends: offlineSeconds later
// (see offlineAccess), but never after the paid time.
func grantExpiry(now time.Time, offlineSeconds int64, paidEnds time.Time) time.Time {
	expires := now.Add(time.Duration(offlineSeconds) * time.Second)
	if paidEnds.Before(expires) {
		return paidEnds
	}
	return expires
}

func (s *AuthService) signGrant(
	installationID pgtype.UUID, user *dentalv1.User, isAdmin bool, now, grantExpires time.Time,
) (*dentalv1.SignedOfflineGrant, error) {
	grantBytes, err := proto.Marshal(&dentalv1.OfflineGrant{
		InstallationId: uuidBytes(installationID),
		UserId:         user.GetId(),
		Username:       user.GetUsername(),
		FullName:       user.GetFullName(),
		IsAdmin:        isAdmin,
		IssuedAt:       timestamppb.New(now),
		ExpiresAt:      timestamppb.New(grantExpires),
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SignedOfflineGrant{Grant: grantBytes, Signature: s.d.Signer.Sign(grantBytes)}, nil
}

// signPeerCertificate certifies peerPublicKey as the user's on this installation, until
// the grant issued with it expires. Nil when the app sent no key.
func (s *AuthService) signPeerCertificate(
	clinicID, installationID pgtype.UUID, user *dentalv1.User, peerPublicKey []byte, now, grantExpires time.Time,
) (*dentalv1.SignedPeerCertificate, error) {
	if len(peerPublicKey) == 0 {
		return nil, nil
	}
	certificate, err := proto.Marshal(&dentalv1.PeerCertificate{
		ClinicId:       uuidBytes(clinicID),
		InstallationId: uuidBytes(installationID),
		UserId:         user.GetId(),
		FullName:       user.GetFullName(),
		Username:       user.GetUsername(),
		PublicKey:      peerPublicKey,
		IssuedAt:       timestamppb.New(now),
		ExpiresAt:      timestamppb.New(grantExpires),
	})
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.SignedPeerCertificate{Certificate: certificate, Signature: s.d.Signer.SignPeerCertificate(certificate)}, nil
}

// RenewAccess gives an online session a new offline grant without the password.
// SessionInterceptor already checked the session, user, installation, membership and
// that a subscription is in force; the subscription's limits are checked here as in Login.
func (s *AuthService) RenewAccess(ctx context.Context, req *dentalv1.RenewAccessRequest) (*dentalv1.RenewAccessResponse, error) {
	session := sessionFrom(ctx)
	now := s.d.Now()

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	var ownerID pgtype.UUID
	var offlineSeconds, sessionSeconds int64
	var sessionCreated time.Time
	user := &dentalv1.User{Id: uuidBytes(session.UserID)}
	err = tx.QueryRow(ctx, `
		SELECT c.owner_id, extract(epoch FROM `+offlineAccess+`)::bigint, extract(epoch FROM `+sessionTTL+`)::bigint,
		       se.created_at, u.username, u.full_name
		FROM sessions se
		JOIN installations i ON i.id = se.installation_id
		JOIN clinics c ON c.id = i.clinic_id
		JOIN users u ON u.id = se.user_id
		WHERE se.id = $1`, session.ID,
	).Scan(&ownerID, &offlineSeconds, &sessionSeconds, &sessionCreated, &user.Username, &user.FullName)
	if err != nil {
		return nil, internal(err)
	}
	// Never past the session duration from the login. One shortened by an
	// administrator may already have ended: like an expired token.
	sessionExpires := sessionCreated.Add(time.Duration(sessionSeconds) * time.Second)
	if !sessionExpires.After(now) {
		return nil, fail(connect.CodeUnauthenticated, reasonUnauthenticated)
	}
	paid, err := checkClinicAccess(ctx, tx, ownerID, session.ClinicID, session.InstallationID, now)
	if err != nil {
		return nil, err
	}

	// Nor past the new grant.
	grantExpires := grantExpiry(now, offlineSeconds, paid.EndsAt)
	if grantExpires.Before(sessionExpires) {
		sessionExpires = grantExpires
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET expires_at = $2 WHERE id = $1`, session.ID, sessionExpires); err != nil {
		return nil, internal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE installations SET last_seen_at = $2, access_expires_at = GREATEST(access_expires_at, $3)
		WHERE id = $1`, session.InstallationID, now, grantExpires); err != nil {
		return nil, internal(err)
	}

	grant, err := s.signGrant(session.InstallationID, user, session.IsAdmin, now, grantExpires)
	if err != nil {
		return nil, err
	}
	peerCertificate, err := s.signPeerCertificate(session.ClinicID, session.InstallationID, user, req.GetPeerPublicKey(), now, grantExpires)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.RenewAccessResponse{
		OfflineGrant:       grant,
		SessionExpiresAt:   timestamppb.New(sessionExpires),
		ServerTime:         timestamppb.New(now),
		SubscriptionEndsAt: timestamppb.New(paid.EndsAt),
		PeerCertificate:    peerCertificate,
	}, nil
}

func (s *AuthService) ConfirmKeyRotation(ctx context.Context, req *dentalv1.ConfirmKeyRotationRequest) (*dentalv1.ConfirmKeyRotationResponse, error) {
	session := sessionFrom(ctx)

	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	var version int32
	var hasNext bool
	err = tx.QueryRow(ctx, `
		SELECT key_version, next_key IS NOT NULL FROM installation_keys
		WHERE installation_id = $1 FOR UPDATE`, session.InstallationID,
	).Scan(&version, &hasNext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeFailedPrecondition, reasonRotationMismatch)
	}
	if err != nil {
		return nil, internal(err)
	}

	switch {
	case req.GetNewVersion() == uint32(version):
		// Already confirmed (a retry after a lost response): nothing to do.
	case req.GetNewVersion() == uint32(version)+1 && hasNext:
		if _, err := tx.Exec(ctx, `
			UPDATE installation_keys
			SET current_key = next_key, next_key = NULL, key_version = key_version + 1, updated_at = now()
			WHERE installation_id = $1`, session.InstallationID); err != nil {
			return nil, internal(err)
		}
		version++
	default:
		return nil, fail(connect.CodeFailedPrecondition, reasonRotationMismatch)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ConfirmKeyRotationResponse{CurrentVersion: uint32(version)}, nil
}

func (s *AuthService) Logout(ctx context.Context, _ *dentalv1.LogoutRequest) (*dentalv1.LogoutResponse, error) {
	session := sessionFrom(ctx)
	if _, err := s.d.DB.Exec(ctx, `UPDATE sessions SET revoked_at = $2 WHERE id = $1`, session.ID, s.d.Now()); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.LogoutResponse{}, nil
}

func (s *AuthService) GetProfile(ctx context.Context, _ *dentalv1.GetProfileRequest) (*dentalv1.GetProfileResponse, error) {
	profile, err := loadProfile(ctx, s.d.DB, sessionFrom(ctx).UserID)
	if err != nil {
		return nil, err
	}
	return &dentalv1.GetProfileResponse{Profile: profile}, nil
}

// UpdateProfile changes the full name, phone, email, birth date and doctor flag; the
// username and identification code stay as they are (offline logins and patients are
// matched by them). A request without a birth date or doctor flag (from an older app)
// keeps the one on file.
func (s *AuthService) UpdateProfile(ctx context.Context, req *dentalv1.UpdateProfileRequest) (*dentalv1.UpdateProfileResponse, error) {
	userID := sessionFrom(ctx).UserID
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)

	// nil (not sent) keeps the birth date on file.
	if _, err := tx.Exec(ctx, `
		UPDATE users SET full_name = $2, phone = $3, email = $4, birth_date = coalesce($5, birth_date), updated_at = now()
		WHERE id = $1`,
		userID, req.GetFullName(), req.GetPhone(), req.GetEmail(), req.BirthDate); err != nil {
		return nil, internal(err)
	}
	profile, err := loadProfile(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	if req.IsDoctor != nil {
		profile.MedicalCode, err = setDoctor(ctx, tx, userID, req.GetIsDoctor(), req.GetMedicalCode(), profile.GetMedicalCode())
		if err != nil {
			return nil, err
		}
		profile.IsDoctor = req.GetIsDoctor()
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.UpdateProfileResponse{Profile: profile}, nil
}

// loadProfile reads an account's details: the user's own, or an unregistered
// member's (no username yet).
func loadProfile(ctx context.Context, q querier, userID pgtype.UUID) (*dentalv1.Profile, error) {
	user := &dentalv1.User{Id: uuidBytes(userID)}
	var identity, phone, email, birthDate, medicalCode string
	var isDoctor bool
	err := q.QueryRow(ctx, `
		SELECT coalesce(username, ''), full_name, coalesce(identity, ''), phone, email, birth_date, is_doctor,
		       coalesce(medical_code, '')
		FROM users WHERE id = $1`, userID,
	).Scan(&user.Username, &user.FullName, &identity, &phone, &email, &birthDate, &isDoctor, &medicalCode)
	if errors.Is(err, pgx.ErrNoRows) {
		// The session interceptor checked the user a moment ago.
		return nil, fail(connect.CodeUnauthenticated, reasonUnauthenticated)
	}
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.Profile{
		User:        user,
		Identity:    &dentalv1.PersonIdentity{Number: identity},
		Phone:       phone,
		Email:       email,
		BirthDate:   birthDate,
		IsDoctor:    isDoctor,
		MedicalCode: medicalCode,
	}, nil
}
