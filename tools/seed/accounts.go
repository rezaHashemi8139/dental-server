package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// seedHostname names the seed's installation, so the records it sent are easy to
// recognize in the admin panel (Treatment.recorded_installation_name).
const seedHostname = "qa-seed-tool"

// errNoOwnerPassword: the accounts file has no owner yet, so the clinic is new.
var errNoOwnerPassword = errors.New("no owner password yet")

// machineInfo describes the seed as an installation. The machine id is derived
// from the license, so every run counts as the same computer.
//
// It sends one invented MAC address: the server stores the list in a NOT NULL
// column and fails with an internal error when none is sent. The first octet 02
// marks a locally administered address, which no network card is made with.
func machineInfo(license, hostname, appVersion string) *dentalv1.MachineInfo {
	sum := sha256.Sum256([]byte(idNamespace + "/machine/" + strings.ToUpper(license)))
	return &dentalv1.MachineInfo{
		MachineIdHash: sum[:],
		Hostname:      hostname,
		OsName:        "dental-server tools/seed",
		MacAddresses:  []string{fmt.Sprintf("02:00:00:%02X:%02X:%02X", sum[0], sum[1], sum[2])},
		AppVersion:    appVersion,
	}
}

// hostname is the seed installation's computer name: the dataset's for a demo
// license (SEC addendum, D-055), seedHostname otherwise. It is never read from
// this computer; the other machine fields keep the seed recognizable.
func (s *seeder) hostname() string {
	if s.ds.ComputerName != "" && isDemoLicense(s.license) {
		return s.ds.ComputerName
	}
	return seedHostname
}

// username is the account's login name: the dataset's, or "<license>.<key>".
func (s *seeder) username(key string) string {
	if name := s.ds.account(key).Username; name != "" {
		return name
	}
	return accountUsername(s.license, key)
}

func (s *seeder) ownerIdentity() *dentalv1.PersonIdentity {
	return &dentalv1.PersonIdentity{Number: nationalCode(s.license, "account/"+ownerKey)}
}

func (s *seeder) accountIdentity(key string) *dentalv1.PersonIdentity {
	return &dentalv1.PersonIdentity{Number: nationalCode(s.license, "account/"+key)}
}

// register registers the seed as an installation of the test clinic: with a new
// clinic and owner on the first run, and as another installation of the clinic on
// later runs (which needs the password of the first run). With existingOnly it
// never creates anything: the owner and the clinic must exist.
func (s *seeder) register(ctx context.Context, clinic *dentalv1.ClinicInfo, existingOnly bool) (*dentalv1.RegisterResponse, error) {
	owner := s.ds.account(ownerKey)
	username := s.username(ownerKey)
	password := s.creds.known(ownerKey)
	request := &dentalv1.RegisterRequest{Machine: machineInfo(s.license, s.hostname(), s.appVersion)}

	var mine *dentalv1.ListMyClinicsResponse
	err := errNoOwnerPassword
	if password != "" {
		mine, err = s.c.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{
			Username: username, Password: password,
		})
	}
	switch {
	case err == nil:
		// The owner exists: an earlier run, with this password.
		if mine.GetSubscriptionEndsAt() == nil {
			return nil, fmt.Errorf("the owner %s has no subscription in force, so nobody can log in to the clinic: "+
				"give them one in the admin panel, then run again", username)
		}
		request.Owner = &dentalv1.RegisterRequest_ExistingOwner{ExistingOwner: &dentalv1.ExistingOwner{
			Username: username, Password: password, Identity: s.ownerIdentity(),
		}}
		request.Target = &dentalv1.RegisterRequest_Clinic{Clinic: clinic}
		for _, c := range mine.GetClinics() {
			if !strings.EqualFold(c.GetLicenseNumber(), s.license) {
				continue
			}
			if reason := c.GetCannotAddReason(); reason != "" {
				return nil, fmt.Errorf("cannot add the seed to clinic %s: %s", s.license, reason)
			}
			request.Target = &dentalv1.RegisterRequest_ExistingClinic{ExistingClinic: &dentalv1.ExistingClinic{LicenseNumber: s.license}}
		}
		if existingOnly && request.GetExistingClinic() == nil {
			return nil, fmt.Errorf("the owner %s has no clinic %s: run the seed without -move-appointments first", username, s.license)
		}
		fmt.Fprintf(s.out, "The owner %s exists already; adding this run as an installation.\n", username)

	case s.creds.strict() && password != "":
		// SEC F5: an account in the accounts file must log in; never replaced.
		return nil, fmt.Errorf("the owner %s in the accounts file cannot log in: %w", username, err)

	case existingOnly && (errors.Is(err, errNoOwnerPassword) || isReason(err, connect.CodeUnauthenticated, "invalid_credentials")):
		return nil, fmt.Errorf("the owner %s is not in the accounts file: run the seed without -move-appointments first", username)

	case errors.Is(err, errNoOwnerPassword) || isReason(err, connect.CodeUnauthenticated, "invalid_credentials"):
		// No such account yet (or an earlier run's password was not given: Register says so).
		if password, err = s.creds.issue(ownerKey); err != nil {
			return nil, err
		}
		request.Owner = &dentalv1.RegisterRequest_NewOwner{NewOwner: &dentalv1.NewOwner{
			Username: username, Password: password, FullName: owner.FullName,
			Phone: owner.Phone, Identity: s.ownerIdentity(), Email: owner.Email,
		}}
		request.Target = &dentalv1.RegisterRequest_Clinic{Clinic: clinic}

	default:
		return nil, fmt.Errorf("list the owner's clinics: %w", err)
	}

	res, err := s.c.installation.Register(ctx, request)
	if err != nil {
		if request.GetNewOwner() != nil {
			if discardErr := s.creds.withdraw(ownerKey); discardErr != nil {
				fmt.Fprintf(s.out, "Could not remove the unused password file %s: %v\n", s.creds.file(), discardErr)
			}
		}
		taken := isReason(err, connect.CodeAlreadyExists, "username_taken") || isReason(err, connect.CodeAlreadyExists, "identity_taken")
		if taken && s.creds.strict() {
			// SEC N-3: never take over or sign up an existing account.
			return nil, fmt.Errorf("the username %s or the owner's identity code belongs to an existing account: "+
				"stopped, nothing was taken over (%w)", username, err)
		}
		if taken {
			return nil, fmt.Errorf("the owner account %s exists already, but not with this password: run again with "+
				"-password-file set to the file the first run wrote", username)
		}
		if isReason(err, connect.CodeAlreadyExists, "license_number_taken") {
			return nil, fmt.Errorf("another owner's clinic has the license number %s: choose another -clinic-license", s.license)
		}
		return nil, fmt.Errorf("register: %w", err)
	}
	if request.GetNewOwner() != nil {
		fmt.Fprintf(s.out, "Registered the clinic %s with its owner %s.\n", s.license, username)
		if res.GetFreeSubscription() == nil {
			fmt.Fprintln(s.out, "No free plan was started for the owner: logging in will need a subscription.")
		}
	}
	return res, nil
}

// login logs the owner in on the seed's installation. The database keys it returns
// are not used: the seed has no local database.
func (s *seeder) login(ctx context.Context, installation *dentalv1.RegisterResponse) (*dentalv1.LoginResponse, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("make a login key: %w", err)
	}
	username := s.username(ownerKey)
	res, err := s.c.auth.Login(ctx, &dentalv1.LoginRequest{
		InstallationId:     installation.GetInstallationId(),
		InstallationSecret: installation.GetInstallationSecret(),
		Username:           username,
		Password:           s.creds.known(ownerKey),
		ClientPublicKey:    key.PublicKey().Bytes(),
	})
	if err != nil {
		return nil, fmt.Errorf("log in as %s: %w", username, err)
	}
	if res.GetBillingOnly() {
		return nil, fmt.Errorf("the owner %s has no subscription covering the clinic (%s): give them one in the admin "+
			"panel, then run again with -password-file. The installation this run registered (%s) stays until its "+
			"access expires or an administrator revokes it", username, res.GetBillingReason(), s.hostname())
	}
	s.c.headers.setToken(res.GetSessionToken())
	return res, nil
}

// deactivate frees the seed installation's device slot and ends its session.
func (s *seeder) deactivate(ctx context.Context) error {
	_, err := s.c.installation.Deactivate(ctx, &dentalv1.DeactivateRequest{})
	s.c.headers.setToken("")
	return err
}

// ensureAccounts makes every account of the dataset exist, with the clinic's
// members added and the sign-up accounts registered with the test password.
func (s *seeder) ensureAccounts(ctx context.Context, ownerID []byte) error {
	s.people[ownerKey] = ownerID
	listed, err := s.c.member.ListMembers(ctx, &dentalv1.ListMembersRequest{IncludeEnded: true})
	if err != nil {
		return fmt.Errorf("list members: %w", err)
	}
	members := map[string]*dentalv1.Member{}
	for _, m := range listed.GetMembers() {
		members[hex.EncodeToString(m.GetUser().GetId())] = m
	}

	for _, a := range s.ds.Accounts {
		if a.Key == ownerKey {
			if err := s.ensureOwnerDetails(ctx, a, members[hex.EncodeToString(ownerID)]); err != nil {
				return err
			}
			continue
		}
		user, isDoctor, err := s.ensureAccount(ctx, a, members)
		if err != nil {
			return err
		}
		id := user.GetId()
		s.people[a.Key] = id
		if a.Member {
			if err := s.ensureMember(ctx, a, id, members[hex.EncodeToString(id)]); err != nil {
				return err
			}
			if a.IsDoctor && !isDoctor {
				if err := s.setDoctor(ctx, a.Key, id); err != nil {
					return err
				}
			}
		}
		if a.SignUp {
			if err := s.ensureSignedUp(ctx, a, user); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *seeder) ensureOwnerDetails(ctx context.Context, a accountData, member *dentalv1.Member) error {
	if member == nil {
		return errors.New("the owner is not listed among the clinic's members")
	}
	id := member.GetUser().GetId()
	if a.IsDoctor && !member.GetIsDoctor() {
		if err := s.setDoctor(ctx, a.Key, id); err != nil {
			return err
		}
	}
	if date := birthDate(a, s.now); date != "" && member.GetBirthDate() == "" {
		if _, err := s.c.member.SetMemberBirthDate(ctx, &dentalv1.SetMemberBirthDateRequest{
			UserId: id, BirthDate: date,
		}); err != nil {
			return fmt.Errorf("set the owner's birth date: %w", err)
		}
	}
	return nil
}

// ensureAccount finds the account with the person's identification code, or
// creates it as a clinic does (no username or password yet). In strict mode an
// existing account is used only when it is already a member of this clinic (an
// earlier run's): anything else stops the run (SEC N-3).
func (s *seeder) ensureAccount(ctx context.Context, a accountData, members map[string]*dentalv1.Member) (*dentalv1.User, bool, error) {
	identity := s.accountIdentity(a.Key)
	found, err := s.c.member.FindUser(ctx, &dentalv1.FindUserRequest{Identity: identity})
	if err == nil {
		if s.creds.strict() && members[hex.EncodeToString(found.GetUser().GetId())] == nil {
			return nil, false, fmt.Errorf("the identity code of %s belongs to an account outside clinic %s: "+
				"stopped, nothing was taken over", a.Key, s.license)
		}
		return found.GetUser(), found.GetIsDoctor(), nil
	}
	if !isReason(err, connect.CodeNotFound, "user_not_found") {
		return nil, false, fmt.Errorf("find the account %s: %w", a.Key, err)
	}

	request := &dentalv1.CreateUserRequest{
		Identity:  identity,
		FullName:  a.FullName,
		Phone:     a.Phone,
		Email:     a.Email,
		IsDoctor:  a.IsDoctor,
		BirthDate: birthDate(a, s.now),
	}
	if a.IsDoctor {
		request.MedicalCode = medicalCode(s.license, a.Key)
	}
	created, err := s.c.member.CreateUser(ctx, request)
	if err != nil {
		return nil, false, fmt.Errorf("create the account %s: %w", a.Key, err)
	}
	if s.creds.strict() && !created.GetCreated() {
		return nil, false, fmt.Errorf("the identity code of %s belongs to an existing account: stopped, nothing was taken over", a.Key)
	}
	s.summary.accountsCreated++
	return created.GetUser(), created.GetIsDoctor(), nil
}

func (s *seeder) ensureMember(ctx context.Context, a accountData, id []byte, member *dentalv1.Member) error {
	if member == nil {
		if _, err := s.c.member.AddMember(ctx, &dentalv1.AddMemberRequest{
			UserId: id, IsAdmin: a.IsAdmin,
		}); err != nil {
			return fmt.Errorf("add %s to the clinic: %w", a.Key, err)
		}
		s.summary.membersAdded++
		return nil
	}
	if member.GetEmploymentStatus() == dentalv1.EmploymentStatus_EMPLOYMENT_STATUS_ENDED {
		fmt.Fprintf(s.out, "Note: the employment of %s at the clinic has ended; it is left as it is.\n", a.Key)
	}
	return nil
}

func (s *seeder) setDoctor(ctx context.Context, key string, id []byte) error {
	if _, err := s.c.member.SetMemberDoctor(ctx, &dentalv1.SetMemberDoctorRequest{
		UserId: id, IsDoctor: true, MedicalCode: medicalCode(s.license, key),
	}); err != nil {
		return fmt.Errorf("mark %s as a doctor: %w", key, err)
	}
	return nil
}

// ensureSignedUp gives the account its username and the test password, as its
// person would by signing up; the account keeps its memberships and doctor flag.
//
// In strict mode (demo) a username conflict stops the run, the password issued
// for it is withdrawn from the accounts file, and an account that signed up
// before must log in with its password from the file (SEC N-3, F5).
func (s *seeder) ensureSignedUp(ctx context.Context, a accountData, user *dentalv1.User) error {
	username := s.username(a.Key)
	if user.GetUsername() != "" {
		if !strings.EqualFold(user.GetUsername(), username) {
			if s.creds.strict() {
				return fmt.Errorf("the account %s signed up as %q, not %q: stopped", a.Key, user.GetUsername(), username)
			}
			fmt.Fprintf(s.out, "Note: the account %s signed up as %q, not %q; it is left as it is.\n", a.Key, user.GetUsername(), username)
			return nil
		}
		if s.creds.strict() {
			return s.checkLogin(ctx, a.Key, username)
		}
		return nil
	}
	password := s.creds.known(a.Key)
	if password == "" || !s.creds.strict() {
		var err error
		if password, err = s.creds.issue(a.Key); err != nil {
			return err
		}
	}
	_, err := s.c.auth.SignUp(ctx, &dentalv1.SignUpRequest{
		Username: username,
		Password: password,
		FullName: a.FullName,
		Identity: s.accountIdentity(a.Key),
		Phone:    a.Phone,
		Email:    a.Email,
	})
	if err != nil && s.creds.strict() {
		if withdrawErr := s.creds.withdraw(a.Key); withdrawErr != nil {
			err = errors.Join(err, fmt.Errorf("remove %s from the accounts file: %w", username, withdrawErr))
		}
		if isReason(err, connect.CodeAlreadyExists, "username_taken") {
			return fmt.Errorf("the username %s belongs to another account: stopped, nothing was taken over (%w)", username, err)
		}
		return fmt.Errorf("sign up %s: %w", username, err)
	}
	if isReason(err, connect.CodeAlreadyExists, "username_taken") {
		fmt.Fprintf(s.out, "Note: the username %s belongs to another account; %s cannot log in.\n", username, a.Key)
		return nil
	}
	if err != nil {
		return fmt.Errorf("sign up %s: %w", username, err)
	}
	s.summary.accountsSignedUp++
	return nil
}

// checkLogin proves that a signed-up account logs in with its password from the
// accounts file, without a session (as the desktop's first start does).
func (s *seeder) checkLogin(ctx context.Context, key, username string) error {
	password := s.creds.known(key)
	if password == "" {
		return fmt.Errorf("the account %s (%s) has signed up, but it is not in the accounts file: stopped", key, username)
	}
	if _, err := s.c.installation.ListMyClinics(ctx, &dentalv1.ListMyClinicsRequest{Username: username, Password: password}); err != nil {
		return fmt.Errorf("the account %s in the accounts file cannot log in: %w", username, err)
	}
	return nil
}
